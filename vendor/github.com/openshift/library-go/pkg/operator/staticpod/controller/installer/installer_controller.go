package installer

import (
	"context"
	_ "embed"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/davecgh/go-spew/spew"
	"github.com/pkg/errors"

	operatorv1 "github.com/openshift/api/operator/v1"
	applyoperatorv1 "github.com/openshift/client-go/operator/applyconfigurations/operator/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/condition"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/loglevel"
	"github.com/openshift/library-go/pkg/operator/management"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/resource/resourceread"
	"github.com/openshift/library-go/pkg/operator/staticpod/controller/revision"
	"github.com/openshift/library-go/pkg/operator/staticpod/startupmonitor/annotations"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/informers"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
)

const (
	hostResourceDirDir = "/etc/kubernetes/static-pod-resources"
	hostPodManifestDir = "/etc/kubernetes/manifests"

	revisionLabel = "revision"

	nodeStatusOperandFailedReason         = "OperandFailed"
	nodeStatusInstalledFailedReason       = "InstallerFailed"
	nodeStatusOperandFailedFallbackReason = "OperandFailedFallback"
	nodeStatusOperandMissingReason        = "OperandMissing"

	installerRetryCheckInterval   = 15 * time.Second
	installerStaticPodWaitTimeout = 5 * time.Minute
)

//go:embed manifests/installer-pod.yaml
var podTemplate []byte

type OperatorClient interface {
	GetStaticPodOperatorState() (spec *operatorv1.StaticPodOperatorSpec, status *operatorv1.StaticPodOperatorStatus, resourceVersion string, err error)
	GetStaticPodOperatorStateWithQuorum(ctx context.Context) (spec *operatorv1.StaticPodOperatorSpec, status *operatorv1.StaticPodOperatorStatus, resourceVersion string, err error)
	ApplyStaticPodOperatorStatus(ctx context.Context, fieldManager string, applyConfiguration *applyoperatorv1.StaticPodOperatorStatusApplyConfiguration) (err error)
}

var _ OperatorClient = v1helpers.StaticPodOperatorClient(nil)

// InstallerController is a controller that watches the currentRevision and targetRevision fields for each node and spawn
// installer pods to update the static pods on the master nodes.
type InstallerController struct {
	controllerInstanceName, targetNamespace, staticPodName string
	// configMaps is the list of configmaps that are directly copied.A different actor/controller modifies these.
	// the first element should be the configmap that contains the static pod manifest
	configMaps []revision.RevisionResource
	// secrets is a list of secrets that are directly copied for the current values.  A different actor/controller modifies these.
	secrets []revision.RevisionResource
	// minReadySeconds is the time to wait between the completion of an operand becoming ready (all containers ready)
	// and starting the rollout onto the next node.  This avoids a problem with an external load balancer that looks like
	//  1. for some reason we have two instances, maybe a liveness check blipped on one node. it doesn't matter why
	//  2. we bring down an instance on m0 to start a new revision
	//  3. at this point we have one instance running on m1
	//  4. m0 starts up and goes ready, but the LB ready check just timed out and is waiting for X seconds
	//  5. we bring down an instance on m1 to start the new revision.
	//  6. the LB thinks all backends are down and routes randomly
	//  7. no profit.
	// setting this field to 30s can prevent the kube-apiserver from triggering the above flow on AWS.
	minReadyDuration time.Duration
	// command is the string to use for the installer pod command
	command []string

	// these are copied separately at the beginning to a fixed location
	certConfigMaps []UnrevisionedResource
	certSecrets    []UnrevisionedResource
	certDir        string

	operatorClient OperatorClient

	configMapsGetter corev1client.ConfigMapsGetter
	secretsGetter    corev1client.SecretsGetter
	podsGetter       corev1client.PodsGetter
	nodeLister       corev1listers.NodeLister
	eventRecorder    events.Recorder
	now              func() time.Time // for test plumbing

	// installerPodImageFn returns the image name for the installer pod
	installerPodImageFn func() string
	// ownerRefsFn sets the ownerrefs on the pruner pod
	ownerRefsFn                    func(ctx context.Context, revision int32) ([]metav1.OwnerReference, error)
	ensureRequiredResourcesExistFn func(ctx context.Context, revisionNumber int32) error
	manageInstallationPodsFn       func(ctx context.Context, operatorSpec *operatorv1.StaticPodOperatorSpec, originalOperatorStatus *operatorv1.StaticPodOperatorStatus) (bool, time.Duration, *operatorv1.NodeStatus, func(), error)

	installerPodMutationFns []InstallerPodMutationFunc

	startupMonitorEnabled func() (bool, error)

	factory          *factory.Factory
	clock            clock.Clock
	installerBackOff func(count int) time.Duration
	fallbackBackOff  func(count int) time.Duration

	// track StaticPodOperatorStatus apply requests to perform live read during
	// the next controller sync
	podOperatorStatusApplied bool
	// resource version of the last StaticPodOperatorStatus applied
	lastPodOperatorAppliedRV uint64
}

// InstallerPodMutationFunc is a function that has a chance at changing the installer pod before it is created
type InstallerPodMutationFunc func(pod *corev1.Pod, nodeName string, operatorSpec *operatorv1.StaticPodOperatorSpec, revision int32) error

func (c *InstallerController) WithInstallerPodMutationFn(installerPodMutationFn InstallerPodMutationFunc) *InstallerController {
	c.installerPodMutationFns = append(c.installerPodMutationFns, installerPodMutationFn)
	return c
}

func (c *InstallerController) WithMinReadyDuration(minReadyDuration time.Duration) *InstallerController {
	c.minReadyDuration = minReadyDuration
	return c
}

func (c *InstallerController) WithCerts(certDir string, certConfigMaps, certSecrets []UnrevisionedResource) *InstallerController {
	c.certDir = certDir
	c.certConfigMaps = certConfigMaps
	c.certSecrets = certSecrets
	return c
}

// WithStartupMonitorSupport sets the predicate startupMonitorEnabled called on every sync
// to know whether startup monitor is deployed together with the operand static pod manifest,
// and the state machine can expect that the startup-monitor acknowledges a ready operand.
func (c *InstallerController) WithStartupMonitorSupport(startupMonitorEnabled func() (bool, error)) *InstallerController {
	c.startupMonitorEnabled = startupMonitorEnabled
	return c
}

// staticPodState is the status of a static pod that has been installed to a node.
type staticPodState int

const (
	// staticPodStatePending means that the installed static pod is not up yet.
	staticPodStatePending = staticPodState(iota)
	// staticPodStateReady means that the installed static pod is ready.
	staticPodStateReady
	// staticPodStateFailed means that the static pod installation of a node has failed.
	staticPodStateFailed
	// staticPodStateFallback means the the static pod installation of a node has failed
	// and the startup-monitor switched back to a previous last-good-known revision.
	//
	// Note: we don't distinguish between ready or not for the fallback.
	staticPodStateFallback
)

var _ factory.Controller = &InstallerController{}

type UnrevisionedResource struct {
	Name     string
	Optional bool
}

// NewInstallerController creates a new installer controller.
func NewInstallerController(
	instanceName, targetNamespace, staticPodName string,
	configMaps []revision.RevisionResource,
	secrets []revision.RevisionResource,
	command []string,
	kubeInformersForTargetNamespace informers.SharedInformerFactory,
	kubeInformersClusterScoped informers.SharedInformerFactory,
	operatorClient v1helpers.StaticPodOperatorClient,
	configMapsGetter corev1client.ConfigMapsGetter,
	secretsGetter corev1client.SecretsGetter,
	podsGetter corev1client.PodsGetter,
	eventRecorder events.Recorder,
) *InstallerController {
	c := &InstallerController{
		controllerInstanceName: factory.ControllerInstanceName(instanceName, "Installer"),
		targetNamespace:        targetNamespace,
		staticPodName:          staticPodName,
		configMaps:             configMaps,
		secrets:                secrets,
		command:                command,

		operatorClient:   operatorClient,
		configMapsGetter: configMapsGetter,
		secretsGetter:    secretsGetter,
		podsGetter:       podsGetter,
		nodeLister:       kubeInformersClusterScoped.Core().V1().Nodes().Lister(),
		eventRecorder:    eventRecorder.WithComponentSuffix("installer-controller"),
		now:              time.Now,
		startupMonitorEnabled: func() (bool, error) {
			return false, nil
		},

		installerPodImageFn: getInstallerPodImageFromEnv,
		clock:               clock.RealClock{},
		installerBackOff:    backOffDuration(10*time.Second, 1.5, 10*time.Minute),
		fallbackBackOff:     backOffDuration(10*time.Minute, 2, 2*time.Hour), // 10min, 20min, 40min, 1h20, 2h
	}

	c.ownerRefsFn = c.setOwnerRefs
	c.ensureRequiredResourcesExistFn = c.ensureRequiredResourcesExist
	c.manageInstallationPodsFn = c.manageInstallationPods
	c.factory = factory.New().
		WithInformers(
			operatorClient.Informer(),
			// informers are needed here because their Getter are cached lister based
			kubeInformersForTargetNamespace.Core().V1().Pods().Informer(),
			kubeInformersForTargetNamespace.Core().V1().ConfigMaps().Informer(),
			kubeInformersForTargetNamespace.Core().V1().Secrets().Informer(),
		).
		WithBareInformers(
			// Don't need to sync on node changes, just wait for informer cache sync
			kubeInformersClusterScoped.Core().V1().Nodes().Informer(),
		)

	return c
}

func (c *InstallerController) Run(ctx context.Context, workers int) {
	c.factory.
		WithSync(c.Sync).
		ToController(
			c.Name(),
			c.eventRecorder,
		).Run(ctx, workers)
}

func (c InstallerController) Name() string {
	return "Installer"
}

// ControllerInstanceName specifies the controller instance.
// Useful when the same controller is used multiple times.
func (c InstallerController) ControllerInstanceName() string {
	return c.controllerInstanceName
}

// getStaticPodState returns
// - the state of the static pod,
// - its revision (in case of the fallback static pod the revision of the non-fallback one),
// - a human readible reason for the static pod state
// - a list of error strings to be stored in the nodeStatus.lastFailedRevisionsErrors
// - a timestamp of the pod state event
func (c *InstallerController) getStaticPodState(ctx context.Context, nodeName string) (staticPodState, string, string, []string, time.Time, error) {
	pod, err := c.podsGetter.Pods(c.targetNamespace).Get(ctx, mirrorPodNameForNode(c.staticPodName, nodeName), metav1.GetOptions{})
	if err != nil {
		return staticPodStatePending, "", "", nil, time.Time{}, err
	}

	revision := pod.Labels[revisionLabel]

	// one state for the fallback case. We don't distinguish between fallback failing, running or ready.
	if fallbackForRevision, ok := pod.Annotations[annotations.FallbackForRevision]; ok {
		reason := "Unknown"
		message := "unknown"
		if s, ok := pod.Annotations[annotations.FallbackReason]; ok {
			reason = s
		}
		if s, ok := pod.Annotations[annotations.FallbackMessage]; ok {
			message = s
		}

		// Return fallbackForRevision intentionally. The revision of the fallback pod does not matter. We are technically
		// in the rollout of fallbackForRevision, not of revision (the fallback operand pod).
		//
		// Return creationTimestamp intentionally. This timestamp must be constant. It is written to the static operator nodeStatus and
		// every time it changes, the fail counter will increase. We define fallback pod creation date as the fallback time. Not 100%
		// precise, but good enough and best we can get.
		return staticPodStateFallback,
			fallbackForRevision,
			fmt.Sprintf("static pod for %s did not launch and last-known-good revision %s has been started", fallbackForRevision, revision),
			[]string{fmt.Sprintf("fallback to last-known-good revision %s took place after: %s (%s)", revision, message, reason)},
			pod.CreationTimestamp.Time,
			nil
	}

	switch pod.Status.Phase {
	case corev1.PodRunning, corev1.PodSucceeded:
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodReady {
				if c.Status == corev1.ConditionTrue {
					return staticPodStateReady, revision, "static pod is ready", nil, c.LastTransitionTime.Time, nil
				}
				return staticPodStatePending, revision, "static pod is not ready", nil, c.LastTransitionTime.Time, nil
			}
		}
		ts := pod.CreationTimestamp.Time
		if pod.Status.StartTime != nil {
			ts = pod.Status.StartTime.Time
		}
		return staticPodStatePending, revision, "static pod is not ready", nil, ts, nil
	case corev1.PodFailed:
		// we need a definitive timestamp here that does not change again. Because PodFail is a terminal state, we can assume
		// the containers don't change anymore. So we use the latest container termination state.
		ts := pod.CreationTimestamp.Time
		for _, c := range pod.Status.InitContainerStatuses {
			if c.LastTerminationState.Terminated != nil {
				if finishedAt := c.LastTerminationState.Terminated.FinishedAt.Time; ts.Before(finishedAt) {
					ts = finishedAt
				}
			}
		}
		for _, c := range pod.Status.ContainerStatuses {
			if c.LastTerminationState.Terminated != nil {
				if finishedAt := c.LastTerminationState.Terminated.FinishedAt.Time; ts.Before(finishedAt) {
					ts = finishedAt
				}
			}
		}
		return staticPodStateFailed, revision, "static pod has failed", []string{pod.Status.Message}, ts, nil
	}

	return staticPodStatePending, revision, fmt.Sprintf("static pod has unknown phase: %v", pod.Status.Phase), nil, time.Now(), nil
}

type staticPodStateFunc func(ctx context.Context, nodeName string) (state staticPodState, revision, reason string, errors []string, ts time.Time, err error)

// nodeToStartRevisionWith returns a node index i and guarantees for every node < i that it is
// - not updating
// - ready
// - at the revision claimed in CurrentRevision.
func nodeToStartRevisionWith(ctx context.Context, getStaticPodStateFn staticPodStateFunc, nodes []operatorv1.NodeStatus) (int, string, error) {
	if len(nodes) == 0 {
		return 0, "", fmt.Errorf("nodes array cannot be empty")
	}

	// find upgrading node as this will be the first to start new revision (to minimize number of down nodes)
	for i := range nodes {
		if nodes[i].TargetRevision != 0 {
			reason := fmt.Sprintf("node %s is progressing towards %d", nodes[i].NodeName, nodes[i].TargetRevision)
			return i, reason, nil
		}
	}
	var mostCurrent int32
	for i := range nodes {
		if nodes[i].CurrentRevision > mostCurrent {
			mostCurrent = nodes[i].CurrentRevision
		}
	}
	for i := range nodes {
		if nodes[i].LastFailedRevision > mostCurrent {
			reason := fmt.Sprintf("node %s is progressing with failed revisions", nodes[i].NodeName)
			return i, reason, nil
		}
	}

	// otherwise try to find a node that is not ready. Take the oldest one.
	oldestNotReadyRevisionNode := -1
	oldestNotReadyRevision := math.MaxInt32
	for i := range nodes {
		currNodeState := &nodes[i]
		state, runningRevision, _, _, _, err := getStaticPodStateFn(ctx, currNodeState.NodeName)
		if err != nil && apierrors.IsNotFound(err) {
			return i, fmt.Sprintf("node %s static pod not found", currNodeState.NodeName), nil
		}
		if err != nil {
			return 0, "", err
		}
		revisionNum, err := strconv.Atoi(runningRevision)
		if err != nil {
			reason := fmt.Sprintf("node %s has an invalid current revision %q", currNodeState.NodeName, runningRevision)
			return i, reason, nil
		}
		if state != staticPodStateReady && revisionNum < oldestNotReadyRevision {
			oldestNotReadyRevisionNode = i
			oldestNotReadyRevision = revisionNum
		}
	}
	if oldestNotReadyRevisionNode >= 0 {
		reason := fmt.Sprintf("node %s with revision %d is the oldest not ready", nodes[oldestNotReadyRevisionNode].NodeName, oldestNotReadyRevision)
		return oldestNotReadyRevisionNode, reason, nil
	}

	// find a node that has the wrong revision. Take the oldest one.
	oldestPodRevisionNode := -1
	oldestPodRevision := math.MaxInt32
	for i := range nodes {
		currNodeState := &nodes[i]
		_, runningRevision, _, _, _, err := getStaticPodStateFn(ctx, currNodeState.NodeName)
		if err != nil && apierrors.IsNotFound(err) {
			return i, fmt.Sprintf("node %s static pod not found", currNodeState.NodeName), nil
		}
		if err != nil {
			return 0, "", err
		}
		revisionNum, err := strconv.Atoi(runningRevision)
		if err != nil {
			reason := fmt.Sprintf("node %s has an invalid current revision %q", currNodeState.NodeName, runningRevision)
			return i, reason, nil
		}
		if revisionNum != int(currNodeState.CurrentRevision) && revisionNum < oldestPodRevision {
			oldestPodRevisionNode = i
			oldestPodRevision = revisionNum
		}
	}
	if oldestPodRevisionNode >= 0 {
		reason := fmt.Sprintf("node %s with revision %d is the oldest not matching its expected revision %d", nodes[oldestPodRevisionNode].NodeName, oldestPodRevisionNode, nodes[oldestPodRevisionNode].CurrentRevision)
		return oldestPodRevisionNode, reason, nil
	}

	// last but not least, choose the one with the older current revision. This will imply that failed installer pods will be retried.
	oldestCurrentRevisionNode := -1
	oldestCurrentRevision := int32(math.MaxInt32)
	for i := range nodes {
		currNodeState := &nodes[i]
		if currNodeState.CurrentRevision < oldestCurrentRevision {
			oldestCurrentRevisionNode = i
			oldestCurrentRevision = currNodeState.CurrentRevision
		}
	}
	if oldestCurrentRevisionNode >= 0 {
		reason := fmt.Sprintf("node %s with revision %d is the oldest", nodes[oldestCurrentRevisionNode].NodeName, oldestCurrentRevision)
		return oldestCurrentRevisionNode, reason, nil
	}

	reason := fmt.Sprintf("node %s of revision %d is no worse than any other node, but comes first", nodes[0].NodeName, oldestCurrentRevision)
	return 0, reason, nil
}

// timeToWaitBeforeInstallingNextPod determines the amount of time to delay before creating the next installer pod.
// We delay to avoid issues where the the LB doesn't observe readyz for ready pods as quickly as kubelet does.
// See godoc on minReadyDuration.
func (c *InstallerController) timeToWaitBeforeInstallingNextPod(ctx context.Context, nodeStatuses []operatorv1.NodeStatus) time.Duration {
	if c.minReadyDuration == 0 {
		return 0
	}
	// long enough that we would notice if something went really wrong.  Short enough that a customer cluster will still function
	minDurationPodHasBeenReady := 600 * time.Second
	for _, nodeStatus := range nodeStatuses {
		pod, err := c.podsGetter.Pods(c.targetNamespace).Get(ctx, mirrorPodNameForNode(c.staticPodName, nodeStatus.NodeName), metav1.GetOptions{})
		if err != nil {
			// if we have an issue getting the static pod, just don't bother delaying for minReadySeconds at all
			continue
		}
		for _, podCondition := range pod.Status.Conditions {
			if podCondition.Type != corev1.PodReady {
				continue
			}
			if podCondition.Status != corev1.ConditionTrue {
				continue
			}
			durationPodHasBeenReady := c.clock.Now().Sub(podCondition.LastTransitionTime.Time)
			if durationPodHasBeenReady < minDurationPodHasBeenReady {
				minDurationPodHasBeenReady = durationPodHasBeenReady
			}
		}
	}
	// if we've been ready longer than the minimum, don't wait
	if minDurationPodHasBeenReady > c.minReadyDuration {
		return 0
	}

	// otherwise wait the balance
	return c.minReadyDuration - minDurationPodHasBeenReady
}

// manageInstallationPods takes care of creating content for the static pods to install.
// returns whether or not requeue and if an error happened when updating status.  Normally it updates status itself.
func (c *InstallerController) manageInstallationPods(ctx context.Context, operatorSpec *operatorv1.StaticPodOperatorSpec, originalOperatorStatus *operatorv1.StaticPodOperatorStatus) (bool, time.Duration, *operatorv1.NodeStatus, func(), error) {
	operatorStatus := originalOperatorStatus.DeepCopy()

	if len(operatorStatus.NodeStatuses) == 0 {
		return false, 0, nil, nil, nil
	}

	// start with node which is in worst state (instead of terminating healthy pods first)
	startNode, nodeChoiceReason, err := nodeToStartRevisionWith(ctx, c.getStaticPodState, operatorStatus.NodeStatuses)
	if err != nil {
		return true, 0, nil, nil, err
	}

	// determine the amount of time to delay before creating the next installer pod.  We delay to avoid an LB outage (see godoc on minReadySeconds)
	requeueAfter := c.timeToWaitBeforeInstallingNextPod(ctx, operatorStatus.NodeStatuses)
	if requeueAfter > 0 {
		return true, requeueAfter, nil, nil, nil
	}

	deferredRetry := false
	deferredRequeueAfter := time.Duration(0)
	deferRetry := func(after time.Duration) {
		deferredRetry = true
		if after <= 0 {
			after = installerRetryCheckInterval
		}
		if deferredRequeueAfter == 0 || after < deferredRequeueAfter {
			deferredRequeueAfter = after
		}
	}
	for l := 0; l < len(operatorStatus.NodeStatuses); l++ {
		i := (startNode + l) % len(operatorStatus.NodeStatuses)

		var currNodeState *operatorv1.NodeStatus
		var prevNodeState *operatorv1.NodeStatus
		currNodeState = &operatorStatus.NodeStatuses[i]
		if l > 0 {
			prev := (startNode + l - 1) % len(operatorStatus.NodeStatuses)
			prevNodeState = &operatorStatus.NodeStatuses[prev]
			nodeChoiceReason = fmt.Sprintf("node %s is the next node in the line", currNodeState.NodeName)
		}

		// if we are in a transition, check to see whether our installer pod completed
		if currNodeState.TargetRevision > currNodeState.CurrentRevision {
			if operatorStatus.LatestAvailableRevision > currNodeState.TargetRevision {
				// no backoff if new revision is pending
			} else {
				if currNodeState.LastFailedRevision == currNodeState.TargetRevision && currNodeState.LastFailedTime != nil && !currNodeState.LastFailedTime.IsZero() {
					var delay time.Duration
					if currNodeState.LastFailedReason == nodeStatusOperandFailedFallbackReason {
						delay = c.fallbackBackOff(currNodeState.LastFallbackCount)
					} else {
						delay = c.installerBackOff(currNodeState.LastFailedCount)
					}
					earliestRetry := currNodeState.LastFailedTime.Add(delay)
					if !c.now().After(earliestRetry) {
						klog.V(4).Infof("Backing off node %s installer retry %d until %v", currNodeState.NodeName, currNodeState.LastFailedCount+1, earliestRetry)
						if isOperandMissingRepairRetry(currNodeState) {
							deferRetry(earliestRetry.Sub(c.now()))
							continue
						}
						return true, earliestRetry.Sub(c.now()), nil, nil, nil
					}
				}

				if isOperandMissingRepairRetry(currNodeState) {
					_, installerPodGetErr := c.podsGetter.Pods(c.targetNamespace).Get(ctx, getInstallerPodName(currNodeState), metav1.GetOptions{})
					if apierrors.IsNotFound(installerPodGetErr) {
						eligible, nodeReady, reason, eligibilityErr := c.nodeEligibleForInstaller(currNodeState.NodeName)
						if eligibilityErr != nil {
							klog.Warningf("Unable to check whether node %s is eligible for an operand repair installer; will retry in %s: %v", currNodeState.NodeName, installerRetryCheckInterval, eligibilityErr)
							deferRetry(installerRetryCheckInterval)
							continue
						}
						if !eligible {
							if !nodeReady {
								klog.Infof("Deferring operand repair installer for node %s because %s; will recheck in %s", currNodeState.NodeName, reason, installerRetryCheckInterval)
								deferRetry(installerRetryCheckInterval)
								continue
							}
							state, revision, _, _, _, staticPodErr := c.getStaticPodState(ctx, currNodeState.NodeName)
							if staticPodErr != nil && !apierrors.IsNotFound(staticPodErr) {
								klog.Warningf("Unable to check whether the operand for node %s is already ready; will retry in %s: %v", currNodeState.NodeName, installerRetryCheckInterval, staticPodErr)
								deferRetry(installerRetryCheckInterval)
								continue
							}
							if staticPodErr == nil && state == staticPodStateReady && revision == strconv.Itoa(int(currNodeState.TargetRevision)) {
								startupMonitor, err := c.startupMonitorEnabled()
								if err != nil {
									return true, 0, nil, nil, err
								}
								if startupMonitor {
									klog.Infof("Static pod for node %s is ready at revision %d; waiting for startup-monitor to update node status", currNodeState.NodeName, currNodeState.TargetRevision)
									deferRetry(installerRetryCheckInterval)
									continue
								}

								newNodeState := currNodeState.DeepCopy()
								newNodeState.CurrentRevision = currNodeState.TargetRevision
								newNodeState.TargetRevision = 0
								repairCompleteReason := "static pod is ready"
								klog.Infof("%q moving to %v because %s", currNodeState.NodeName, spew.Sdump(*newNodeState), repairCompleteReason)
								nodeCurrentRevisionChangedFn := func() {
									c.eventRecorder.Eventf("NodeCurrentRevisionChanged", "Updated node %q from revision %d to %d because %s", currNodeState.NodeName,
										currNodeState.CurrentRevision, newNodeState.CurrentRevision, repairCompleteReason)
								}
								return false, 0, newNodeState, nodeCurrentRevisionChangedFn, nil
							}
							klog.Infof("Deferring operand repair installer for node %s because %s; will recheck in %s", currNodeState.NodeName, reason, installerRetryCheckInterval)
							deferRetry(installerRetryCheckInterval)
							continue
						}
					} else if installerPodGetErr != nil {
						klog.Warningf("Unable to check whether repair installer pod for node %s exists; will retry in %s: %v", currNodeState.NodeName, installerRetryCheckInterval, installerPodGetErr)
						deferRetry(installerRetryCheckInterval)
						continue
					}
				}

				if err := c.ensureInstallerPod(ctx, operatorSpec, currNodeState); err != nil {
					c.eventRecorder.Warningf("InstallerPodFailed", "Failed to create installer pod for revision %d count %d on node %q: %v",
						currNodeState.TargetRevision, currNodeState.LastFailedCount, currNodeState.NodeName, err)
					// if a newer revision is pending, continue, so we retry later with the latest available revision
					if !(operatorStatus.LatestAvailableRevision > currNodeState.TargetRevision) {
						return true, 0, nil, nil, err
					}
				}
			}

			newCurrNodeState, _, reason, requeueAfter, err := c.newNodeStateForInstallInProgress(ctx, currNodeState, operatorStatus.LatestAvailableRevision)
			if err != nil {
				return true, 0, nil, nil, err
			}
			if requeueAfter > 0 {
				if isOperandMissingRepairRetry(currNodeState) {
					deferRetry(requeueAfter)
					continue
				}
				return true, requeueAfter, nil, nil, nil
			}
			if isOperandMissingRepairRetry(currNodeState) && equality.Semantic.DeepEqual(newCurrNodeState, currNodeState) {
				// A repair installer that has not finished yet must not prevent reconciliation
				// of other nodes. Recheck this transition after the normal retry interval.
				deferRetry(installerRetryCheckInterval)
				continue
			}
			if (newCurrNodeState.LastFailedReason == nodeStatusInstalledFailedReason || isOperandMissingRepairRetry(newCurrNodeState)) &&
				newCurrNodeState.LastFailedCount != currNodeState.LastFailedCount {
				klog.Infof("Will retry %q for revision %d for the %s time because %s", currNodeState.NodeName, currNodeState.TargetRevision, nthTimeOr1st(newCurrNodeState.LastFailedCount), reason)
			}
			if newCurrNodeState.LastFailedReason == nodeStatusOperandFailedFallbackReason && newCurrNodeState.LastFallbackCount != currNodeState.LastFallbackCount {
				klog.Infof("Will fallback %q for revision %d to last-known-good revision for the %s time because %s", currNodeState.NodeName, currNodeState.TargetRevision, nthTimeOr1st(newCurrNodeState.LastFallbackCount), reason)
			}

			// if we make a change to this status, we want to write it out to the API before we commence work on the next node.
			// it's an extra write/read, but it makes the state debuggable from outside this process
			if !equality.Semantic.DeepEqual(newCurrNodeState, currNodeState) {
				klog.Infof("%q moving to %v because %s", currNodeState.NodeName, spew.Sdump(*newCurrNodeState), reason)
				nodeCurrentRevisionChangedFn := func() {
					if currNodeState.CurrentRevision != newCurrNodeState.CurrentRevision {
						c.eventRecorder.Eventf("NodeCurrentRevisionChanged", "Updated node %q from revision %d to %d because %s", currNodeState.NodeName,
							currNodeState.CurrentRevision, newCurrNodeState.CurrentRevision, reason)
					}
				}
				return false, 0, newCurrNodeState, nodeCurrentRevisionChangedFn, nil
			}

			klog.V(2).Infof("%q is in transition to %d, but has not made progress because %s", currNodeState.NodeName, currNodeState.TargetRevision, reasonWithBlame(reason))
			if deferredRetry {
				return true, deferredRequeueAfter, nil, nil, nil
			}
			return false, 0, nil, nil, nil
		}

		// here we are not in transition, i.e. there is no install pod running

		revisionToStart := c.getRevisionToStart(currNodeState, prevNodeState, operatorStatus)
		if revisionToStart == 0 {
			// the recorded state says this node is done, but the operand may be gone. If so, fall back into the
			// regular installer retry machinery for the current revision so the manifest is re-copied to the node
			// and kubelet can recreate the static pod. Without this, the nodeStatuses stay stale and the operator
			// stays degraded forever with nothing attempting a repair (OCPBUGS-59837).
			operandMissing, reason, err := c.operandMissingOnNode(ctx, currNodeState, operatorStatus.LatestAvailableRevision)
			if err != nil {
				klog.Warningf("Unable to determine whether the operand is missing on node %s; will retry in %s: %v", currNodeState.NodeName, installerRetryCheckInterval, err)
				return true, installerRetryCheckInterval, nil, nil, nil
			}
			if !operandMissing {
				klog.V(4).Infof("%s, but node %s does not need update", nodeChoiceReason, currNodeState.NodeName)
				continue
			}

			eligible, _, eligibilityReason, err := c.nodeEligibleForInstaller(currNodeState.NodeName)
			if err != nil {
				klog.Warningf("Unable to check whether node %s is eligible for an operand repair installer; will retry in %s: %v", currNodeState.NodeName, installerRetryCheckInterval, err)
				deferRetry(installerRetryCheckInterval)
				continue
			}
			if !eligible {
				klog.Infof("Deferring operand repair for node %s because %s; will recheck in %s", currNodeState.NodeName, eligibilityReason, installerRetryCheckInterval)
				deferRetry(installerRetryCheckInterval)
				continue
			}

			klog.Infof("Node %q is at revision %d but its operand is missing (%s), re-asserting the current revision", currNodeState.NodeName, currNodeState.CurrentRevision, reason)
			c.eventRecorder.Warningf("OperandMissing", "Static pod for revision %d is missing on node %q: %s. Re-asserting the revision.", currNodeState.CurrentRevision, currNodeState.NodeName, reason)

			newCurrNodeState := currNodeState.DeepCopy()
			now := metav1.NewTime(c.now())
			newCurrNodeState.LastFailedRevision = currNodeState.CurrentRevision
			newCurrNodeState.LastFailedTime = &now
			newCurrNodeState.LastFailedCount++
			newCurrNodeState.LastFailedReason = nodeStatusOperandMissingReason
			newCurrNodeState.LastFailedRevisionErrors = []string{fmt.Sprintf("operand for revision %d is missing on node %q: %s", currNodeState.CurrentRevision, currNodeState.NodeName, reason)}
			// nothing is actually running on the node, so re-enter the transition state machine for the
			// latest revision: backoff, installer-<rev>-retry-<N>-<node> naming and progress tracking all
			// come from the existing machinery.
			newCurrNodeState.CurrentRevision = 0
			newCurrNodeState.TargetRevision = operatorStatus.LatestAvailableRevision
			return false, 0, newCurrNodeState, nil, nil
		}

		klog.Infof("%s and needs new revision %d", nodeChoiceReason, revisionToStart)

		newCurrNodeState := currNodeState.DeepCopy()
		newCurrNodeState.TargetRevision = revisionToStart

		// if we make a change to this status, we want to write it out to the API before we commence work on the next node.
		// it's an extra write/read, but it makes the state debuggable from outside this process
		if !equality.Semantic.DeepEqual(newCurrNodeState, currNodeState) {
			klog.Infof("%q moving to %v", currNodeState.NodeName, spew.Sdump(*newCurrNodeState))

			nodeTargetRevisionChangedFn := func() {
				if currNodeState.TargetRevision != newCurrNodeState.TargetRevision && newCurrNodeState.TargetRevision != 0 {
					c.eventRecorder.Eventf("NodeTargetRevisionChanged", "Updating node %q from revision %d to %d because %s", currNodeState.NodeName,
						currNodeState.CurrentRevision, newCurrNodeState.TargetRevision, nodeChoiceReason)
				}
			}
			return false, 0, newCurrNodeState, nodeTargetRevisionChangedFn, nil
		}
		break
	}

	if deferredRetry {
		return true, deferredRequeueAfter, nil, nil, nil
	}
	return false, 0, nil, nil, nil
}

func prepareNodeStatusApplyConfigurationFor(nodeStatuses []operatorv1.NodeStatus, updatedNodeStatus *operatorv1.NodeStatus) []*applyoperatorv1.NodeStatusApplyConfiguration {
	var ret []*applyoperatorv1.NodeStatusApplyConfiguration

	for _, nodeStatus := range nodeStatuses {
		if updatedNodeStatus != nil && nodeStatus.NodeName == updatedNodeStatus.NodeName {
			nodeStatus = *updatedNodeStatus
		}
		ret = append(ret, nodeStatusToNodeStatusApplyConfigurations(nodeStatus))
	}

	return ret
}

func nodeStatusToNodeStatusApplyConfigurations(nodeStatus operatorv1.NodeStatus) *applyoperatorv1.NodeStatusApplyConfiguration {
	nodeStatusApplyConfiguration := applyoperatorv1.NodeStatus().
		WithNodeName(nodeStatus.NodeName).
		WithCurrentRevision(nodeStatus.CurrentRevision).
		WithTargetRevision(nodeStatus.TargetRevision).
		WithLastFailedRevision(nodeStatus.LastFailedRevision).
		WithLastFailedReason(nodeStatus.LastFailedReason).
		WithLastFailedCount(nodeStatus.LastFailedCount).
		WithLastFallbackCount(nodeStatus.LastFallbackCount).
		WithLastFailedRevisionErrors(nodeStatus.LastFailedRevisionErrors...)
	if nodeStatus.NodeUID != "" {
		nodeStatusApplyConfiguration = nodeStatusApplyConfiguration.WithNodeUID(nodeStatus.NodeUID)
	}
	if nodeStatus.LastFailedTime != nil {
		nodeStatusApplyConfiguration = nodeStatusApplyConfiguration.WithLastFailedTime(*nodeStatus.LastFailedTime)
	}
	return nodeStatusApplyConfiguration
}

func nodeStatusApplyConfigToOperatorNodeStatus(nodeStatusApplyConfiguration *applyoperatorv1.NodeStatusApplyConfiguration) *operatorv1.NodeStatus {
	return &operatorv1.NodeStatus{
		NodeName:                 ptr.Deref(nodeStatusApplyConfiguration.NodeName, ""),
		NodeUID:                  ptr.Deref(nodeStatusApplyConfiguration.NodeUID, ""),
		CurrentRevision:          ptr.Deref(nodeStatusApplyConfiguration.CurrentRevision, 0),
		TargetRevision:           ptr.Deref(nodeStatusApplyConfiguration.TargetRevision, 0),
		LastFailedRevision:       ptr.Deref(nodeStatusApplyConfiguration.LastFailedRevision, 0),
		LastFailedTime:           nodeStatusApplyConfiguration.LastFailedTime,
		LastFailedReason:         ptr.Deref(nodeStatusApplyConfiguration.LastFailedReason, ""),
		LastFailedCount:          ptr.Deref(nodeStatusApplyConfiguration.LastFailedCount, 0),
		LastFallbackCount:        ptr.Deref(nodeStatusApplyConfiguration.LastFallbackCount, 0),
		LastFailedRevisionErrors: nodeStatusApplyConfiguration.LastFailedRevisionErrors,
	}
}

func prepareNodeInstallerConditionApplyConfiguration(nodeStatuses []*applyoperatorv1.NodeStatusApplyConfiguration, latestAvailableRevision int32) []*applyoperatorv1.OperatorConditionApplyConfiguration {
	// Available means that we have at least one pod at the latest level
	numAvailable := 0
	numProgressing := 0
	counts := map[int32]int{}
	failingCount := map[int32]int{}
	failing := map[int32][]string{}
	for _, nodeStatus := range nodeStatuses {
		currNodeStatus := nodeStatusApplyConfigToOperatorNodeStatus(nodeStatus)
		counts[currNodeStatus.CurrentRevision] = counts[currNodeStatus.CurrentRevision] + 1
		if currNodeStatus.CurrentRevision != 0 {
			numAvailable++
		}

		// keep track of failures so that we can report failing status
		if currNodeStatus.LastFailedRevision != 0 &&
			currNodeStatus.LastFailedRevision == currNodeStatus.TargetRevision &&
			currNodeStatus.LastFailedReason != nodeStatusOperandFailedFallbackReason {
			failingCount[currNodeStatus.LastFailedRevision] = failingCount[currNodeStatus.LastFailedRevision] + 1
			failing[currNodeStatus.LastFailedRevision] = append(failing[currNodeStatus.LastFailedRevision], currNodeStatus.LastFailedRevisionErrors...)
		}

		if latestAvailableRevision != currNodeStatus.CurrentRevision {
			numProgressing += 1
		}
	}

	revisionStrings := []string{}
	var nodesStr string
	for _, currentRevision := range sets.List(sets.KeySet(counts)) {
		count := counts[currentRevision]
		nodesStr = "node is"
		if count > 1 {
			nodesStr = "nodes are"
		}
		revisionStrings = append(revisionStrings, fmt.Sprintf("%d %s at revision %d", count, nodesStr, currentRevision))
	}
	// if we are progressing and no nodes have achieved that level, we should indicate
	if numProgressing > 0 && counts[latestAvailableRevision] == 0 {
		revisionStrings = append(revisionStrings, fmt.Sprintf("%d nodes have achieved new revision %d", 0, latestAvailableRevision))
	}
	revisionDescription := strings.Join(revisionStrings, "; ")

	availableCondition := applyoperatorv1.OperatorCondition().
		WithType(condition.StaticPodsAvailableConditionType).
		WithStatus(operatorv1.ConditionFalse).
		WithReason("ZeroNodesActive").
		WithMessage(fmt.Sprintf("%d nodes are active; %s", numAvailable, revisionDescription))
	if numAvailable > 0 {
		availableCondition = availableCondition.
			WithStatus(operatorv1.ConditionTrue).
			WithReason("")
	}

	// progressing means that any node is not at the latest available revision
	progressingCondition := applyoperatorv1.OperatorCondition().
		WithType(condition.NodeInstallerProgressingConditionType).
		WithStatus(operatorv1.ConditionFalse).
		WithReason("AllNodesAtLatestRevision").
		WithMessage(fmt.Sprintf("%s", revisionDescription))
	if numProgressing > 0 {
		progressingCondition = progressingCondition.
			WithStatus(operatorv1.ConditionTrue).
			WithReason("")
	}

	degradedCondition := applyoperatorv1.OperatorCondition().
		WithType(condition.NodeInstallerDegradedConditionType).
		WithStatus(operatorv1.ConditionFalse)
	if len(failing) > 0 {
		failingStrings := []string{}
		for _, failingRevision := range sets.List(sets.KeySet(failing)) {
			errorStrings := failing[failingRevision]
			failingStrings = append(failingStrings, fmt.Sprintf("%d nodes are failing on revision %d:\n%v", failingCount[failingRevision], failingRevision, strings.Join(errorStrings, "\n")))
		}
		failingDescription := strings.Join(failingStrings, "; ")

		degradedCondition = degradedCondition.
			WithStatus(operatorv1.ConditionTrue).
			WithReason("InstallerPodFailed").
			WithMessage(failingDescription)
	}

	return []*applyoperatorv1.OperatorConditionApplyConfiguration{availableCondition, progressingCondition, degradedCondition}
}

func prepareInstallerDegradedConditionApplyConfigurationFor(err error) *applyoperatorv1.OperatorConditionApplyConfiguration {
	installerDegradedCondition := applyoperatorv1.OperatorCondition().
		WithType(condition.InstallerControllerDegradedConditionType).
		WithStatus(operatorv1.ConditionFalse)

	if err != nil {
		installerDegradedCondition = installerDegradedCondition.WithReason("Error").
			WithMessage(err.Error()).
			WithStatus(operatorv1.ConditionTrue)
	}

	return installerDegradedCondition
}

// newNodeStateForInstallInProgress returns the new NodeState and a delay when the
// installer succeeded but the static pod has not reached the target revision yet.
func (c *InstallerController) newNodeStateForInstallInProgress(ctx context.Context, currNodeState *operatorv1.NodeStatus, latestRevisionAvailable int32) (status *operatorv1.NodeStatus, installerPodFailed bool, reason string, requeueAfter time.Duration, err error) {
	pendingNewRevision := latestRevisionAvailable > currNodeState.TargetRevision
	installerPodName := getInstallerPodName(currNodeState)
	installerPod, err := c.podsGetter.Pods(c.targetNamespace).Get(ctx, installerPodName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if !pendingNewRevision {
			// installer pod has disappeared before we saw it's termination state. Retry like if it had never existed.
			c.eventRecorder.Warning("InstallerPodDisappeared", err.Error())
			return currNodeState, true, fmt.Sprintf("pod %s disappeared", installerPodName), 0, nil
		}
	} else if err != nil {
		return nil, false, "", 0, err
	}

	// quickly move to new revision even when an old installer has been seen, if necessary with force by
	// deleting the old installer (it might be frozen).
	if pendingNewRevision {
		// stop early, don't wait for ready static operand pod because a new revision is waiting

		if installerPod != nil && installerPod.Status.Phase != corev1.PodSucceeded && installerPod.Status.Phase != corev1.PodFailed {
			// delete non-terminated pod. It may be in some state where it would never terminate, e.g. ContainerCreating
			if err := c.podsGetter.Pods(c.targetNamespace).Delete(ctx, installerPodName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return nil, false, "", 0, err
			}
		}

		ret := currNodeState.DeepCopy()
		ret.TargetRevision = latestRevisionAvailable
		return ret, false, "new revision pending", 0, nil
	}

	switch installerPod.Status.Phase {
	case corev1.PodSucceeded:
		if isOperandMissingRepairRetry(currNodeState) {
			_, nodeReady, reason, err := c.nodeEligibleForInstaller(currNodeState.NodeName)
			if err != nil {
				return nil, false, "", 0, err
			}
			if !nodeReady {
				return c.waitForStaticPodAfterInstallerSuccess(currNodeState, installerPod, fmt.Sprintf("node is not Ready: %s", reason))
			}
		}

		state, currentRevision, staticPodReason, staticPodErrors, ts, err := c.getStaticPodState(ctx, currNodeState.NodeName)
		if err != nil && apierrors.IsNotFound(err) {
			return c.waitForStaticPodAfterInstallerSuccess(currNodeState, installerPod, "static pod is pending")
		}
		if err != nil {
			return nil, false, "", 0, err
		}

		if currentRevision != strconv.Itoa(int(currNodeState.TargetRevision)) {
			// new updated pod to be launched
			if len(currentRevision) == 0 {
				return c.waitForStaticPodAfterInstallerSuccess(currNodeState, installerPod, fmt.Sprintf("waiting for static pod of revision %d", currNodeState.TargetRevision))
			}
			return c.waitForStaticPodAfterInstallerSuccess(currNodeState, installerPod, fmt.Sprintf("waiting for static pod of revision %d, found %s", currNodeState.TargetRevision, currentRevision))
		}

		startupMonitor, err := c.startupMonitorEnabled()
		if err != nil {
			return currNodeState, false, "", 0, err
		}

		switch state {
		case staticPodStateFailed:
			ns, name := c.targetNamespace, mirrorPodNameForNode(c.staticPodName, currNodeState.NodeName)
			if len(staticPodErrors) == 0 {
				staticPodErrors = append(staticPodErrors, fmt.Sprintf("no detailed termination message, see `oc get -oyaml -n %q pods %q`", ns, name))
			}

			ret := deepCopyNodeStatusWithoutOldFailedState(currNodeState)
			ret.LastFailedRevision = currNodeState.TargetRevision
			ret.LastFailedReason = nodeStatusOperandFailedReason
			ret.LastFailedRevisionErrors = staticPodErrors

			if startupMonitor {
				ret.LastFailedRevisionErrors = append(ret.LastFailedRevisionErrors, "falling back to last-known-good revision, might take up to 5 min")
			} else {
				ret.TargetRevision = 0 // stop installer retries in non-startup-monitor case
				if ret.LastFailedTime == nil || !ret.LastFailedTime.Time.Equal(ts) {
					// avoid increasing the count continuously by comparing the fail time
					failTime := metav1.NewTime(ts)
					ret.LastFailedTime = &failTime
					ret.LastFailedCount++
				}
			}

			return ret, false, fmt.Sprintf("operand pod failed: %v", strings.Join(staticPodErrors, "\n")), 0, nil

		case staticPodStateReady:
			if !startupMonitor {
				rev := currNodeState.CurrentRevision
				if currNodeState.TargetRevision > currNodeState.CurrentRevision {
					rev = currNodeState.TargetRevision
				}
				ret := currNodeState.DeepCopy()
				ret.CurrentRevision = rev
				ret.TargetRevision = 0
				return ret, false, staticPodReason, 0, nil
			}

			// in case of startup-monitor we leave marking a ready operand as current version to the startup-monitor.
			//
			// Two edge case:
			// 1. startup-monitor is enabled. A new operand is rolled out with the startup-monitor. It will mark the new revision as current.
			// 2. startup-monitor is disabled. A new operand is rolled out without the startup-monitor pod. The operator will now mark the revision as current.
			// 3. startup-monitor is disabled, while a new operator WITH startup-monitor is rolled out. The upper revision override will mark the revision as current.

			return currNodeState, false, staticPodReason, 0, nil

		case staticPodStateFallback:
			ret := deepCopyNodeStatusWithoutOldFailedState(currNodeState)
			if ret.LastFailedTime == nil || !ret.LastFailedTime.Time.Equal(ts) { // do this only once per fallback
				failTime := metav1.NewTime(ts)
				ret.LastFailedTime = &failTime
				ret.LastFailedRevision = ret.TargetRevision
				ret.LastFailedRevisionErrors = staticPodErrors
				ret.LastFallbackCount++
				ret.LastFailedReason = nodeStatusOperandFailedFallbackReason
			}

			// TODO: stop retrying on certain errors

			return ret, false, staticPodReason, 0, nil

		default:
			if isOperandMissingRepairRetry(currNodeState) {
				waitingReason := staticPodReason
				if waitingReason == "" {
					waitingReason = "static pod is pending"
				}
				return c.waitForStaticPodAfterInstallerSuccess(currNodeState, installerPod, waitingReason)
			}
			return currNodeState, false, "static pod is pending", 0, nil
		}

	case corev1.PodFailed:
		errors := []string{}
		for _, containerStatus := range installerPod.Status.ContainerStatuses {
			if containerStatus.State.Terminated != nil && len(containerStatus.State.Terminated.Message) > 0 {
				errors = append(errors, fmt.Sprintf("%s: %s", containerStatus.Name, containerStatus.State.Terminated.Message))
				c.eventRecorder.Warningf("InstallerPodFailed", "installer errors: %v", strings.Join(errors, "\n"))
			}
		}

		ret := deepCopyNodeStatusWithoutOldFailedState(currNodeState)
		ret.LastFailedRevision = currNodeState.TargetRevision
		now := metav1.NewTime(c.now())
		ret.LastFailedTime = &now
		ret.LastFailedCount++
		ret.LastFailedReason = installerFailureReasonForNodeState(currNodeState)
		if len(errors) == 0 {
			errors = append(errors, fmt.Sprintf("no detailed termination message, see `oc get -oyaml -n %q pods %q`", installerPod.Namespace, installerPod.Name))
		}
		ret.LastFailedRevisionErrors = errors

		return ret, true, fmt.Sprintf("installer pod failed: %v", strings.Join(errors, "\n")), 0, nil

	default:
		if len(installerPod.Status.Message) > 0 {
			return currNodeState, false, fmt.Sprintf("installer is not finished: %s", installerPod.Status.Message), 0, nil
		}
		return currNodeState, false, fmt.Sprintf("installer is not finished, but in %s phase", installerPod.Status.Phase), 0, nil
	}
}

func (c *InstallerController) waitForStaticPodAfterInstallerSuccess(currNodeState *operatorv1.NodeStatus, installerPod *corev1.Pod, waitingReason string) (*operatorv1.NodeStatus, bool, string, time.Duration, error) {
	finishedAt, found := installerPodCompletionTime(installerPod)
	now := c.now()
	if found {
		remaining := installerStaticPodWaitTimeout - now.Sub(finishedAt)
		if remaining > 0 {
			if remaining > installerRetryCheckInterval {
				remaining = installerRetryCheckInterval
			}
			return currNodeState, false, waitingReason, remaining, nil
		}
	}

	failureReason := fmt.Sprintf("static pod did not reach revision %d within %s after installer pod %q succeeded: %s", currNodeState.TargetRevision, installerStaticPodWaitTimeout, installerPod.Name, waitingReason)
	ret := deepCopyNodeStatusWithoutOldFailedState(currNodeState)
	ret.LastFailedRevision = currNodeState.TargetRevision
	failedAt := metav1.NewTime(now)
	ret.LastFailedTime = &failedAt
	ret.LastFailedCount++
	ret.LastFailedReason = installerFailureReasonForNodeState(currNodeState)
	ret.LastFailedRevisionErrors = []string{failureReason}
	c.eventRecorder.Warningf("InstallerPodFailed", "%s", failureReason)

	return ret, true, failureReason, 0, nil
}

func installerPodCompletionTime(pod *corev1.Pod) (time.Time, bool) {
	for _, containerStatus := range pod.Status.ContainerStatuses {
		if containerStatus.Name != "installer" || containerStatus.State.Terminated == nil {
			continue
		}
		terminated := containerStatus.State.Terminated
		if terminated.ExitCode == 0 && !terminated.FinishedAt.IsZero() {
			return terminated.FinishedAt.Time, true
		}
	}
	if pod.Status.StartTime != nil && !pod.Status.StartTime.IsZero() {
		return pod.Status.StartTime.Time, true
	}
	if !pod.CreationTimestamp.IsZero() {
		return pod.CreationTimestamp.Time, true
	}
	return time.Time{}, false
}

// getRevisionToStart returns the revision we need to start or zero if none
func (c *InstallerController) getRevisionToStart(currNodeState, prevNodeState *operatorv1.NodeStatus, operatorStatus *operatorv1.StaticPodOperatorStatus) int32 {
	if prevNodeState == nil {
		currentAtLatest := currNodeState.CurrentRevision == operatorStatus.LatestAvailableRevision
		if !currentAtLatest {
			return operatorStatus.LatestAvailableRevision
		}
		return 0
	}

	prevFinished := prevNodeState.TargetRevision == 0
	prevInTransition := prevNodeState.CurrentRevision != prevNodeState.TargetRevision
	if prevInTransition && !prevFinished {
		return 0
	}

	prevAhead := prevNodeState.CurrentRevision > currNodeState.CurrentRevision
	failedAtPrev := currNodeState.LastFailedRevision == prevNodeState.CurrentRevision
	if prevAhead && !failedAtPrev {
		return prevNodeState.CurrentRevision
	}

	return 0
}

// operandMissingOnNode reports whether a node that is considered stable (recorded at the latest revision)
// has no operand running, or an operand at an older revision than recorded. Node eligibility is checked
// separately so ineligible nodes can be requeued and checked again when they become schedulable.
func (c *InstallerController) operandMissingOnNode(ctx context.Context, currNodeState *operatorv1.NodeStatus, latestAvailableRevision int32) (bool, string, error) {
	// nothing to re-assert if the node is not considered at a revision yet
	if currNodeState.CurrentRevision == 0 {
		return false, "", nil
	}
	// only re-assert the latest revision; an older recorded revision is handled by the regular rollout logic
	if currNodeState.CurrentRevision != latestAvailableRevision {
		return false, "", nil
	}

	pod, err := c.podsGetter.Pods(c.targetNamespace).Get(ctx, mirrorPodNameForNode(c.staticPodName, currNodeState.NodeName), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return true, "mirror pod not found", nil
		}
		return false, "", fmt.Errorf("failed to get mirror pod for node %q: %w", currNodeState.NodeName, err)
	}

	runningRevision, err := strconv.Atoi(pod.Labels[revisionLabel])
	if err != nil {
		// a pod without a parseable revision label is suspicious, but not proof it is missing;
		// let the missing-static-pod controller report it instead
		return false, "", nil
	}
	if int32(runningRevision) < currNodeState.CurrentRevision {
		return true, fmt.Sprintf("mirror pod is at revision %d, expected %d", runningRevision, currNodeState.CurrentRevision), nil
	}
	return false, "", nil
}

func (c *InstallerController) nodeEligibleForInstaller(nodeName string) (bool, bool, string, error) {
	node, err := c.nodeLister.Get(nodeName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, false, "node not found", nil
		}
		return false, false, "", err
	}
	hasReadyCondition := false
	nodeReady := false
	for _, nodeCondition := range node.Status.Conditions {
		if nodeCondition.Type == corev1.NodeReady {
			hasReadyCondition = true
			nodeReady = nodeCondition.Status == corev1.ConditionTrue
			break
		}
	}
	if !hasReadyCondition {
		return false, false, "node has no Ready condition", nil
	}
	if !nodeReady {
		return false, false, "node is not Ready", nil
	}
	if node.Spec.Unschedulable {
		return false, true, "node is unschedulable", nil
	}
	return true, true, "", nil
}

// isOperandMissingRepairRetry reports whether an in-progress installer transition
// originated from re-asserting a missing operand. Keep this marker through installer
// failures so retries remain subject to the Ready and schedulable checks.
func isOperandMissingRepairRetry(nodeStatus *operatorv1.NodeStatus) bool {
	return nodeStatus.CurrentRevision == 0 &&
		nodeStatus.TargetRevision > 0 &&
		nodeStatus.LastFailedReason == nodeStatusOperandMissingReason
}

func installerFailureReasonForNodeState(nodeStatus *operatorv1.NodeStatus) string {
	if isOperandMissingRepairRetry(nodeStatus) {
		return nodeStatusOperandMissingReason
	}
	return nodeStatusInstalledFailedReason
}

func getInstallerPodName(ns *operatorv1.NodeStatus) string {
	installedRetryCount := 0 // including fallbacks
	if ns.TargetRevision == ns.LastFailedRevision {
		installedRetryCount = ns.LastFailedCount + ns.LastFallbackCount
	}

	if installedRetryCount == 0 {
		return fmt.Sprintf("installer-%d-%s", ns.TargetRevision, ns.NodeName)
	}
	return fmt.Sprintf("installer-%d-retry-%d-%s", ns.TargetRevision, installedRetryCount, ns.NodeName)
}

// ensureInstallerPod creates the installer pod with the secrets required to if it does not exist already
func (c *InstallerController) ensureInstallerPod(ctx context.Context, operatorSpec *operatorv1.StaticPodOperatorSpec, ns *operatorv1.NodeStatus) error {
	pod := resourceread.ReadPodV1OrDie(podTemplate)

	pod.Namespace = c.targetNamespace
	pod.Name = getInstallerPodName(ns)
	pod.Spec.NodeName = ns.NodeName
	pod.Spec.Containers[0].Image = c.installerPodImageFn()
	pod.Spec.Containers[0].Command = c.command

	ownerRefs, err := c.ownerRefsFn(ctx, ns.TargetRevision)
	if err != nil {
		return fmt.Errorf("unable to set installer pod ownerrefs: %+v", err)
	}
	pod.OwnerReferences = ownerRefs

	if c.configMaps[0].Optional {
		return fmt.Errorf("pod configmap %s is required, cannot be optional", c.configMaps[0].Name)
	}

	// if the startup monitor is enabled we need to acquire an exclusive lock
	// to coordinate the work between the installer and the monitor
	withStartupMonitorSupport, err := c.startupMonitorEnabled()
	if err != nil {
		return fmt.Errorf("unable to determine if the startup monitor should be enabled: %v", err)
	}

	args := []string{
		fmt.Sprintf("-v=%d", loglevel.LogLevelToVerbosity(operatorSpec.LogLevel)),
		fmt.Sprintf("--revision=%d", ns.TargetRevision),
		fmt.Sprintf("--namespace=%s", pod.Namespace),
		fmt.Sprintf("--pod=%s", c.configMaps[0].Name),
		fmt.Sprintf("--resource-dir=%s", hostResourceDirDir),
		fmt.Sprintf("--pod-manifest-dir=%s", hostPodManifestDir),
	}
	if withStartupMonitorSupport {
		args = append(args, fmt.Sprintf("--pod-manifests-lock-file=%s", fmt.Sprintf("/var/lock/%s-installer.lock", c.staticPodName)))
	}

	for _, cm := range c.configMaps {
		if cm.Optional {
			args = append(args, fmt.Sprintf("--optional-configmaps=%s", cm.Name))
		} else {
			args = append(args, fmt.Sprintf("--configmaps=%s", cm.Name))
		}
	}
	for _, s := range c.secrets {
		if s.Optional {
			args = append(args, fmt.Sprintf("--optional-secrets=%s", s.Name))
		} else {
			args = append(args, fmt.Sprintf("--secrets=%s", s.Name))
		}
	}
	if len(c.certDir) > 0 {
		args = append(args, fmt.Sprintf("--cert-dir=%s", filepath.Join(hostResourceDirDir, c.certDir)))
		for _, cm := range c.certConfigMaps {
			if cm.Optional {
				args = append(args, fmt.Sprintf("--optional-cert-configmaps=%s", cm.Name))
			} else {
				args = append(args, fmt.Sprintf("--cert-configmaps=%s", cm.Name))
			}
		}
		for _, s := range c.certSecrets {
			if s.Optional {
				args = append(args, fmt.Sprintf("--optional-cert-secrets=%s", s.Name))
			} else {
				args = append(args, fmt.Sprintf("--cert-secrets=%s", s.Name))
			}
		}
	}

	pod.Spec.Containers[0].Args = args

	// Some owners need to change aspects of the pod.  Things like arguments for instance
	for _, fn := range c.installerPodMutationFns {
		if err := fn(pod, ns.NodeName, operatorSpec, ns.TargetRevision); err != nil {
			return err
		}
	}

	_, _, err = resourceapply.ApplyPod(ctx, c.podsGetter, c.eventRecorder, pod)
	return err
}

func (c *InstallerController) setOwnerRefs(ctx context.Context, revision int32) ([]metav1.OwnerReference, error) {
	ownerReferences := []metav1.OwnerReference{}
	statusConfigMap, err := c.configMapsGetter.ConfigMaps(c.targetNamespace).Get(ctx, fmt.Sprintf("revision-status-%d", revision), metav1.GetOptions{})
	if err == nil {
		ownerReferences = append(ownerReferences, metav1.OwnerReference{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       statusConfigMap.Name,
			UID:        statusConfigMap.UID,
		})
	}
	return ownerReferences, err
}

func getInstallerPodImageFromEnv() string {
	return os.Getenv("OPERATOR_IMAGE")
}

func (c InstallerController) ensureSecretRevisionResourcesExists(ctx context.Context, secrets []revision.RevisionResource, latestRevisionNumber int32) error {
	missing := sets.New[string]()
	for _, secret := range secrets {
		if secret.Optional {
			continue
		}
		name := fmt.Sprintf("%s-%d", secret.Name, latestRevisionNumber)
		_, err := c.secretsGetter.Secrets(c.targetNamespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			continue
		}
		if apierrors.IsNotFound(err) {
			missing.Insert(name)
		}
	}
	if missing.Len() == 0 {
		return nil
	}
	return fmt.Errorf("secrets: %s", strings.Join(sets.List(missing), ","))
}

func (c InstallerController) ensureConfigMapRevisionResourcesExists(ctx context.Context, configs []revision.RevisionResource, latestRevisionNumber int32) error {
	missing := sets.New[string]()
	for _, config := range configs {
		if config.Optional {
			continue
		}
		name := fmt.Sprintf("%s-%d", config.Name, latestRevisionNumber)
		_, err := c.configMapsGetter.ConfigMaps(c.targetNamespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			continue
		}
		if apierrors.IsNotFound(err) {
			missing.Insert(name)
		}
	}
	if missing.Len() == 0 {
		return nil
	}
	return fmt.Errorf("configmaps: %s", strings.Join(sets.List(missing), ","))
}

func (c InstallerController) ensureUnrevisionedSecretResourcesExists(ctx context.Context, secrets []UnrevisionedResource) error {
	missing := sets.New[string]()
	for _, secret := range secrets {
		if secret.Optional {
			continue
		}
		_, err := c.secretsGetter.Secrets(c.targetNamespace).Get(ctx, secret.Name, metav1.GetOptions{})
		if err == nil {
			continue
		}
		if apierrors.IsNotFound(err) {
			missing.Insert(secret.Name)
		}
	}
	if missing.Len() == 0 {
		return nil
	}
	return fmt.Errorf("secrets: %s", strings.Join(sets.List(missing), ","))
}

func (c InstallerController) ensureUnrevisionedConfigMapResourcesExists(ctx context.Context, configs []UnrevisionedResource) error {
	missing := sets.New[string]()
	for _, config := range configs {
		if config.Optional {
			continue
		}
		_, err := c.configMapsGetter.ConfigMaps(c.targetNamespace).Get(ctx, config.Name, metav1.GetOptions{})
		if err == nil {
			continue
		}
		if apierrors.IsNotFound(err) {
			missing.Insert(config.Name)
		}
	}
	if missing.Len() == 0 {
		return nil
	}
	return fmt.Errorf("configmaps: %s", strings.Join(sets.List(missing), ","))
}

// ensureRequiredResourcesExist makes sure that all non-optional resources are ready or it will return an error to trigger a requeue so that we try again.
func (c InstallerController) ensureRequiredResourcesExist(ctx context.Context, revisionNumber int32) error {
	errs := []error{}

	errs = append(errs, c.ensureUnrevisionedConfigMapResourcesExists(ctx, c.certConfigMaps))
	errs = append(errs, c.ensureUnrevisionedSecretResourcesExists(ctx, c.certSecrets))

	errs = append(errs, c.ensureConfigMapRevisionResourcesExists(ctx, c.configMaps, revisionNumber))
	errs = append(errs, c.ensureSecretRevisionResourcesExists(ctx, c.secrets, revisionNumber))

	aggregatedErr := utilerrors.NewAggregate(errs)
	if aggregatedErr == nil {
		return nil
	}

	eventMessages := []string{}
	for _, err := range aggregatedErr.Errors() {
		eventMessages = append(eventMessages, err.Error())
	}
	c.eventRecorder.Warningf("RequiredInstallerResourcesMissing", "%s", strings.Join(eventMessages, ", "))
	return fmt.Errorf("missing required resources: %v", aggregatedErr)
}

func (c *InstallerController) shouldSkipNodeStatusUpdate(nodeName, nodeUid string) (bool, error) {
	if nodeUid == "" {
		return false, nil
	}
	node, err := c.nodeLister.Get(nodeName)
	if apierrors.IsNotFound(err) {
		klog.Warningf("Skipping node status update for %s: node not found", nodeName)
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if string(node.UID) != nodeUid {
		klog.Warningf("Skipping node status update for %s: node UID changed (stored=%s, actual=%s)", nodeName, nodeUid, node.UID)
		return true, nil
	}
	return false, nil
}

func (c *InstallerController) Sync(ctx context.Context, syncCtx factory.SyncContext) error {
	operatorSpec, originalOperatorStatus, operatorResourceVersion, err := c.operatorClient.GetStaticPodOperatorState()
	if err != nil {
		return err
	}
	operatorStatus := originalOperatorStatus.DeepCopy()

	// Perform a live get to obtain the RV of the object the controller applied
	// because for the MOM effort it is not allowed to get the RV from
	// Apply response.
	if c.podOperatorStatusApplied {
		if c.lastPodOperatorAppliedRV == 0 {
			_, _, resourceVersion, err := c.operatorClient.GetStaticPodOperatorStateWithQuorum(ctx)
			if err != nil {
				return err
			}

			c.lastPodOperatorAppliedRV, err = strconv.ParseUint(resourceVersion, 10, 64)
			if err != nil {
				return err
			}
		}

		operatorRV, err := strconv.ParseUint(operatorResourceVersion, 10, 64)
		if err != nil {
			return err
		}

		if operatorRV < c.lastPodOperatorAppliedRV {
			klog.V(4).Info("Skipping installer controller sync, StaticPodOperator lister hasn't observed the effect of its most recent write")
			return nil
		}

		c.podOperatorStatusApplied = false
		c.lastPodOperatorAppliedRV = 0
	}

	if !management.IsOperatorManaged(operatorSpec.ManagementState) {
		return nil
	}

	// Check for stale node status entries with mismatched UID
	for _, nodeStatus := range originalOperatorStatus.NodeStatuses {
		if shouldSkip, err := c.shouldSkipNodeStatusUpdate(nodeStatus.NodeName, nodeStatus.NodeUID); err != nil {
			return errors.Wrapf(err, "error validating uid for node %s", nodeStatus.NodeName)
		} else if shouldSkip {
			// Avoid applying node statuses when a stale entry is found
			// Sync will retrigger when the old node status is removed by the node controller
			return nil
		}
	}

	err = c.ensureRequiredResourcesExistFn(ctx, originalOperatorStatus.LatestAvailableRevision)

	// Only manage installation pods when all required certs are present.
	var updatedNode *operatorv1.NodeStatus
	var updatedNodeReportOnSuccessfulUpdateFn func()
	if err == nil {
		var requeue bool
		var after time.Duration
		var syncErr error
		requeue, after, updatedNode, updatedNodeReportOnSuccessfulUpdateFn, syncErr = c.manageInstallationPodsFn(ctx, operatorSpec, operatorStatus)
		if requeue && syncErr == nil {
			syncCtx.Queue().AddAfter(syncCtx.QueueKey(), after)
			return nil
		}
		err = syncErr
	}

	// Update failing condition
	// If required certs are missing, this will report degraded as we can't create installer pods because of this pre-condition.
	nodeStatusApplyConfigurations := prepareNodeStatusApplyConfigurationFor(originalOperatorStatus.NodeStatuses, updatedNode)
	operatorConditionApplyConfigurations := prepareNodeInstallerConditionApplyConfiguration(nodeStatusApplyConfigurations, originalOperatorStatus.LatestAvailableRevision)
	operatorConditionApplyConfigurations = append(operatorConditionApplyConfigurations, prepareInstallerDegradedConditionApplyConfigurationFor(err))
	status := applyoperatorv1.StaticPodOperatorStatus().
		WithConditions(operatorConditionApplyConfigurations...).
		WithNodeStatuses(nodeStatusApplyConfigurations...)
	// track the apply request regardless of an error being returned by the
	// client since the write could still succeed.
	c.podOperatorStatusApplied = true
	if updateErr := c.operatorClient.ApplyStaticPodOperatorStatus(ctx, c.controllerInstanceName, status); updateErr != nil {
		return updateErr
	} else if updatedNodeReportOnSuccessfulUpdateFn != nil {
		updatedNodeReportOnSuccessfulUpdateFn()
	}
	return err
}

func deepCopyNodeStatusWithoutOldFailedState(ns *operatorv1.NodeStatus) *operatorv1.NodeStatus {
	if ns.TargetRevision == 0 || ns.TargetRevision != ns.LastFailedRevision {
		return &operatorv1.NodeStatus{
			NodeName:        ns.NodeName,
			NodeUID:         ns.NodeUID,
			CurrentRevision: ns.CurrentRevision,
			TargetRevision:  ns.TargetRevision,
		}
	}
	return ns.DeepCopy()
}

func mirrorPodNameForNode(staticPodName, nodeName string) string {
	return staticPodName + "-" + nodeName
}

func backOffDuration(base time.Duration, factor float64, max time.Duration) func(count int) time.Duration {
	return func(count int) time.Duration {
		d := time.Duration(float64(base) * math.Pow(factor, float64(count)))
		if d > max {
			return max
		}
		return d
	}
}

func nthTimeOr1st(n int) string {
	switch {
	case n == 0:
		return "1st"
	case n%10 == 1 && n%100 != 11:
		return fmt.Sprintf("%dst", n)
	case n%10 == 2 && n%100 != 12:
		return fmt.Sprintf("%dnd", n)
	case n%10 == 3 && n%100 != 13:
		return fmt.Sprintf("%drd", n)
	}
	return fmt.Sprintf("%dth", n)
}

func max(x, y int) int {
	if x > y {
		return x
	}
	return y
}
