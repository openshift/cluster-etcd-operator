package operator

/*
TEST COVERAGE SUMMARY - job_controllers_test.go
================================================

This file tests TNF job controller startup logic for Two-Node Fencing clusters.

WHAT'S TESTED
-------------

Job Controller Startup:
├── TestRetryInitialTransitionOrDegrade - Bootstrap retry and degraded condition
│   ├── Success on first attempt (condition cleared)
│   ├── Success after retries (condition cleared)
│   └── Failure after all retries (condition set to degraded)
└── TestStartJobControllers - Entry point logic and path selection
    ├── Before transition (bootstrap path):
    │   ├── 2 ready nodes → bootstrap with retry
    │   └── 3 nodes → error (pacemaker only supports 2)
    └── After transition (post-transition path):
        ├── 2 ready nodes → ensure running
        └── 1 ready node → ensure running (single-node case)

Affected Node Filtering:
├── TestGetNodesWithFencingSecrets - Fencing job node filtering
    ├── All nodes have fencing secrets
    ├── Some nodes missing secrets (partial filtering)
    └── No nodes have secrets (empty result)
*/

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"

	operatorv1 "github.com/openshift/api/operator/v1"
	operatorversionedclientfake "github.com/openshift/client-go/operator/clientset/versioned/fake"
	extinfops "github.com/openshift/client-go/operator/informers/externalversions"
	operatorv1informers "github.com/openshift/client-go/operator/informers/externalversions/operator/v1"
	"github.com/openshift/cluster-etcd-operator/pkg/operator/ceohelpers"
	"github.com/openshift/cluster-etcd-operator/pkg/operator/operatorclient"
	u "github.com/openshift/cluster-etcd-operator/pkg/testutils"
	"github.com/openshift/cluster-etcd-operator/pkg/tnf/pkg/tools"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
)

func TestAuthJobPeerDrift(t *testing.T) {
	c, _ := generationManager(t)
	node := mustListGenerationNodes(t, c)[0]
	job := &batchv1.Job{}
	allowed, err := c.configureAuthJob(nil, job)
	require.NoError(t, err)
	require.True(t, allowed)
	for _, tc := range []struct {
		name, nodes, peerIP  string
		runtime, skip, drift bool
	}{
		{name: "reordered peers", nodes: "10"},
		{name: "peer UID and readiness", nodes: "01", runtime: true},
		{name: "third node", nodes: "012", skip: true},
		{name: "fourth node", nodes: "0123", skip: true},
		{name: "registered peer removed at three", nodes: "023", skip: true},
		{name: "new peer at two", nodes: "03", drift: true},
		{name: "changed peer IP", nodes: "01", peerIP: "10.0.0.99", drift: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []interface{}{}
			for _, id := range tc.nodes {
				n := node.DeepCopy()
				n.Name = "master-" + string(id)
				n.Status.Addresses[0].Address = fmt.Sprintf("10.0.0.%d", id-'0'+1)
				if tc.peerIP != "" && id == '1' {
					n.Status.Addresses[0].Address = tc.peerIP
				}
				if tc.runtime && id == '1' {
					n.UID, n.Status.Conditions[0].Status = "replacement", corev1.ConditionFalse
				}
				objects = append(objects, n)
			}
			require.NoError(t, c.controlPlaneNodeInformer.GetIndexer().Replace(objects, ""))
			required := &batchv1.Job{}
			allowed, err := c.configureAuthJob(nil, required)
			require.NoError(t, err)
			require.Equal(t, !tc.skip, allowed)
			if allowed {
				require.Equal(t, tc.drift, !reflect.DeepEqual(job.Annotations, required.Annotations))
			}
		})
	}
}

// TestRetryInitialTransitionOrDegrade tests the exponential backoff retry logic
// and TNFJobControllersDegraded condition management during initial bootstrap.
func TestRetryInitialTransitionOrDegrade(t *testing.T) {
	tests := []struct {
		name                    string
		setupMockStartFunc      func() func(context.Context, []*corev1.Node, *controllercmd.ControllerContext, v1helpers.StaticPodOperatorClient, kubernetes.Interface, v1helpers.KubeInformersForNamespaces, operatorv1informers.EtcdInformer, *pacemakerLifecycleManager) error
		expectDegradedCondition bool
		expectDegradedStatus    operatorv1.ConditionStatus
		expectRetries           bool
	}{
		{
			name: "Success on first attempt",
			setupMockStartFunc: func() func(context.Context, []*corev1.Node, *controllercmd.ControllerContext, v1helpers.StaticPodOperatorClient, kubernetes.Interface, v1helpers.KubeInformersForNamespaces, operatorv1informers.EtcdInformer, *pacemakerLifecycleManager) error {
				return func(_ context.Context, _ []*corev1.Node, _ *controllercmd.ControllerContext, _ v1helpers.StaticPodOperatorClient, _ kubernetes.Interface, _ v1helpers.KubeInformersForNamespaces, _ operatorv1informers.EtcdInformer, _ *pacemakerLifecycleManager) error {
					return nil
				}
			},
			expectDegradedCondition: true,
			expectDegradedStatus:    operatorv1.ConditionFalse,
			expectRetries:           false,
		},
		{
			name: "Success after retries",
			setupMockStartFunc: func() func(context.Context, []*corev1.Node, *controllercmd.ControllerContext, v1helpers.StaticPodOperatorClient, kubernetes.Interface, v1helpers.KubeInformersForNamespaces, operatorv1informers.EtcdInformer, *pacemakerLifecycleManager) error {
				attemptCount := 0
				return func(_ context.Context, _ []*corev1.Node, _ *controllercmd.ControllerContext, _ v1helpers.StaticPodOperatorClient, _ kubernetes.Interface, _ v1helpers.KubeInformersForNamespaces, _ operatorv1informers.EtcdInformer, _ *pacemakerLifecycleManager) error {
					attemptCount++
					if attemptCount < 3 {
						return &retryableError{msg: "temporary failure"}
					}
					return nil
				}
			},
			expectDegradedCondition: true,
			expectDegradedStatus:    operatorv1.ConditionFalse,
			expectRetries:           true,
		},
		{
			name: "Failure after all retries",
			setupMockStartFunc: func() func(context.Context, []*corev1.Node, *controllercmd.ControllerContext, v1helpers.StaticPodOperatorClient, kubernetes.Interface, v1helpers.KubeInformersForNamespaces, operatorv1informers.EtcdInformer, *pacemakerLifecycleManager) error {
				return func(_ context.Context, _ []*corev1.Node, _ *controllercmd.ControllerContext, _ v1helpers.StaticPodOperatorClient, _ kubernetes.Interface, _ v1helpers.KubeInformersForNamespaces, _ operatorv1informers.EtcdInformer, _ *pacemakerLifecycleManager) error {
					return &retryableError{msg: "persistent failure"}
				}
			},
			expectDegradedCondition: true,
			expectDegradedStatus:    operatorv1.ConditionTrue,
			expectRetries:           true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup test environment
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			fakeKubeClient := fake.NewClientset()
			fakeOperatorClient := v1helpers.NewFakeStaticPodOperatorClient(
				&operatorv1.StaticPodOperatorSpec{},
				u.StaticPodOperatorStatus(),
				nil,
				nil,
			)

			eventRecorder := events.NewRecorder(fakeKubeClient.CoreV1().Events(operatorclient.TargetNamespace),
				"test-retry", &corev1.ObjectReference{}, clock.RealClock{})

			controllerContext := &controllercmd.ControllerContext{
				EventRecorder: eventRecorder,
			}

			kubeInformersForNamespaces := v1helpers.NewKubeInformersForNamespaces(
				fakeKubeClient,
				operatorclient.TargetNamespace,
			)

			// Create etcd informer
			operatorClientFake := operatorversionedclientfake.NewClientset()
			etcdInformers := extinfops.NewSharedInformerFactory(operatorClientFake, 10*time.Minute)

			// Create lifecycle manager
			manager := &pacemakerLifecycleManager{
				operatorClient:             fakeOperatorClient,
				kubeClient:                 fakeKubeClient,
				controllerContext:          controllerContext,
				kubeInformersForNamespaces: kubeInformersForNamespaces,
				etcdInformer:               etcdInformers.Operator().V1().Etcds(),
			}

			// Store original startBootstrapJobControllersFunc and replace with mock
			originalStartFunc := startBootstrapJobControllersFunc
			startBootstrapJobControllersFunc = tt.setupMockStartFunc()
			defer func() { startBootstrapJobControllersFunc = originalStartFunc }()

			// Store original backoff config and use faster settings for testing
			originalBackoff := retryBackoffConfig
			retryBackoffConfig = wait.Backoff{
				Duration: 100 * time.Millisecond,
				Factor:   2.0,
				Steps:    5, // Much shorter for testing
				Cap:      500 * time.Millisecond,
			}
			defer func() { retryBackoffConfig = originalBackoff }()

			// Create test nodes
			nodes := []*corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "master-0"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "master-1"}},
			}

			// Run retryInitialTransitionOrDegrade
			err := manager.retryInitialTransitionOrDegrade(ctx, nodes)

			// Verify error expectation
			if tt.expectDegradedStatus == operatorv1.ConditionTrue {
				require.Error(t, err, "Expected error when retries exhausted")
			} else {
				require.NoError(t, err, "Expected no error on success")
			}

			// Verify the operator condition was set correctly
			if tt.expectDegradedCondition {
				_, status, _, err := fakeOperatorClient.GetStaticPodOperatorState()
				require.NoError(t, err, "failed to get operator status")

				// Find the TNFJobControllersDegraded condition
				var foundCondition *operatorv1.OperatorCondition
				for i, condition := range status.Conditions {
					if condition.Type == conditionTypeTNFJobControllersDegraded {
						foundCondition = &status.Conditions[i]
						break
					}
				}

				require.NotNil(t, foundCondition, "TNFJobControllersDegraded condition not found")
				require.Equal(t, tt.expectDegradedStatus, foundCondition.Status,
					"Expected degraded status %v but got %v", tt.expectDegradedStatus, foundCondition.Status)

				if tt.expectDegradedStatus == operatorv1.ConditionTrue {
					require.Equal(t, "SetupFailed", foundCondition.Reason,
						"Expected reason SetupFailed but got %s", foundCondition.Reason)
					require.Contains(t, foundCondition.Message, "Failed to setup TNF job controllers",
						"Expected message to contain failure info")
				} else {
					require.Equal(t, "AsExpected", foundCondition.Reason,
						"Expected reason AsExpected but got %s", foundCondition.Reason)
					require.Contains(t, foundCondition.Message, "successfully",
						"Expected success message")
				}
			}
		})
	}
}

// TestStartJobControllers tests the entry point logic for starting job controllers.
// This includes transition checks, node count validation, and path selection.
func TestStartJobControllers(t *testing.T) {
	tests := []struct {
		name               string
		transitionComplete bool
		nodeCount          int
		readyNodeCount     int
		expectStartCalled  bool
		expectRetryPath    bool
		expectError        bool
	}{
		{
			name:               "before transition - 2 ready nodes - bootstrap with retry",
			transitionComplete: false,
			nodeCount:          2,
			readyNodeCount:     2,
			expectStartCalled:  true,
			expectRetryPath:    true,
			expectError:        false,
		},
		{
			name:               "before transition - 3 nodes - error (pacemaker only supports 2)",
			transitionComplete: false,
			nodeCount:          3,
			readyNodeCount:     3,
			expectStartCalled:  false,
			expectRetryPath:    false,
			expectError:        true,
		},
		{
			name:               "after transition - 2 ready nodes - ensure running",
			transitionComplete: true,
			nodeCount:          2,
			readyNodeCount:     2,
			expectStartCalled:  true,
			expectRetryPath:    false,
			expectError:        false,
		},
		{
			name:               "after transition - 1 ready node - ensure running (handles single-node)",
			transitionComplete: true,
			nodeCount:          1,
			readyNodeCount:     1,
			expectStartCalled:  true,
			expectRetryPath:    false,
			expectError:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			// Create fake clients
			fakeKubeClient := fake.NewClientset()

			// Create nodes
			var nodes []runtime.Object
			for i := 0; i < tt.nodeCount; i++ {
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   fmt.Sprintf("master-%d", i),
						Labels: map[string]string{tools.ControlPlaneNodeLabelSelector: ""},
					},
					Status: corev1.NodeStatus{},
				}
				// Mark nodes as ready up to readyNodeCount
				if i < tt.readyNodeCount {
					node.Status.Conditions = []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
					}
				} else {
					node.Status.Conditions = []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
					}
				}
				nodes = append(nodes, node)
			}

			// Add nodes to fake client
			for _, node := range nodes {
				_, err := fakeKubeClient.CoreV1().Nodes().Create(ctx, node.(*corev1.Node), metav1.CreateOptions{})
				require.NoError(t, err)
			}

			// Create operator client with transition state
			var conditions []operatorv1.OperatorCondition
			if tt.transitionComplete {
				conditions = append(conditions, operatorv1.OperatorCondition{
					Type:   ceohelpers.OperatorConditionExternalEtcdHasCompletedTransition,
					Status: operatorv1.ConditionTrue,
				})
			}
			fakeOperatorClient := v1helpers.NewFakeStaticPodOperatorClient(
				&operatorv1.StaticPodOperatorSpec{},
				&operatorv1.StaticPodOperatorStatus{
					OperatorStatus: operatorv1.OperatorStatus{
						Conditions: conditions,
					},
				},
				nil,
				nil,
			)

			eventRecorder := events.NewRecorder(fakeKubeClient.CoreV1().Events(operatorclient.TargetNamespace),
				"test-start", &corev1.ObjectReference{}, clock.RealClock{})

			controllerContext := &controllercmd.ControllerContext{
				EventRecorder: eventRecorder,
			}

			kubeInformersForNamespaces := v1helpers.NewKubeInformersForNamespaces(
				fakeKubeClient,
				operatorclient.TargetNamespace,
			)

			// Create node informer
			nodeIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			for _, node := range nodes {
				require.NoError(t, nodeIndexer.Add(node), "failed to add node to indexer")
			}
			controlPlaneNodeInformer := &mockNodeInformer{
				indexer: nodeIndexer,
				synced:  true,
			}

			// Create etcd informer
			operatorClientFake := operatorversionedclientfake.NewClientset()
			etcdInformers := extinfops.NewSharedInformerFactory(operatorClientFake, 10*time.Minute)

			// Create lifecycle manager
			manager := &pacemakerLifecycleManager{
				operatorClient:             fakeOperatorClient,
				kubeClient:                 fakeKubeClient,
				controlPlaneNodeInformer:   controlPlaneNodeInformer,
				controllerContext:          controllerContext,
				kubeInformersForNamespaces: kubeInformersForNamespaces,
				etcdInformer:               etcdInformers.Operator().V1().Etcds(),
			}

			// Track if job controller startup functions were called
			bootstrapCalled := 0
			runtimeCalled := 0
			mockBootstrapFunc := func(_ context.Context, _ []*corev1.Node, _ *controllercmd.ControllerContext, _ v1helpers.StaticPodOperatorClient, _ kubernetes.Interface, _ v1helpers.KubeInformersForNamespaces, _ operatorv1informers.EtcdInformer, _ *pacemakerLifecycleManager) error {
				bootstrapCalled++
				return nil
			}
			mockRuntimeFunc := func(_ context.Context, _ []*corev1.Node, _ *controllercmd.ControllerContext, _ v1helpers.StaticPodOperatorClient, _ kubernetes.Interface, _ v1helpers.KubeInformersForNamespaces, _ operatorv1informers.EtcdInformer, _ *pacemakerLifecycleManager) error {
				runtimeCalled++
				return nil
			}

			// Mock both bootstrap and runtime paths
			originalBootstrapFunc := startBootstrapJobControllersFunc
			originalRuntimeFunc := startRuntimeJobControllersFunc
			startBootstrapJobControllersFunc = mockBootstrapFunc
			startRuntimeJobControllersFunc = mockRuntimeFunc
			defer func() {
				startBootstrapJobControllersFunc = originalBootstrapFunc
				startRuntimeJobControllersFunc = originalRuntimeFunc
			}()

			// Use faster backoff for testing
			originalBackoff := retryBackoffConfig
			retryBackoffConfig = wait.Backoff{
				Duration: 10 * time.Millisecond,
				Factor:   2.0,
				Steps:    2,
				Cap:      50 * time.Millisecond,
			}
			defer func() { retryBackoffConfig = originalBackoff }()

			// Execute
			err := manager.startJobControllers(ctx)

			// Verify
			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			// Check correct code path was taken
			if tt.transitionComplete {
				require.Equal(t, 0, bootstrapCalled, "Bootstrap should not be called when transition complete")
				if tt.expectStartCalled {
					require.Equal(t, 1, runtimeCalled, "Runtime should be called once when transition complete")
				} else {
					require.Equal(t, 0, runtimeCalled, "Runtime should not be called when start not expected")
				}
			} else {
				require.Equal(t, 0, runtimeCalled, "Runtime should not be called when transition not complete")
				if tt.expectStartCalled {
					require.Equal(t, 1, bootstrapCalled, "Bootstrap should be called once when transition not complete")
				} else {
					require.Equal(t, 0, bootstrapCalled, "Bootstrap should not be called when start not expected")
				}
			}

			// If retry path expected, verify TNFJobControllersDegraded condition was set
			if tt.expectRetryPath && tt.expectStartCalled {
				_, status, _, err := fakeOperatorClient.GetStaticPodOperatorState()
				require.NoError(t, err)

				var foundCondition *operatorv1.OperatorCondition
				for i, condition := range status.Conditions {
					if condition.Type == conditionTypeTNFJobControllersDegraded {
						foundCondition = &status.Conditions[i]
						break
					}
				}

				require.NotNil(t, foundCondition, "TNFJobControllersDegraded condition should be set on retry path")
				require.Equal(t, operatorv1.ConditionFalse, foundCondition.Status,
					"TNFJobControllersDegraded should be False on success")
			}
		})
	}
}

// TestGetNodesWithFencingSecrets tests the secret filtering logic
// that ensures we only wait for nodes that have fencing configured.
func TestGetNodesWithFencingSecrets(t *testing.T) {
	tests := []struct {
		name          string
		nodes         []*corev1.Node
		secrets       []*corev1.Secret
		expectedNodes []string
	}{
		{
			name: "all nodes have fencing secrets",
			nodes: []*corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "master-0"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "master-1"}},
			},
			secrets: []*corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "fencing-credentials-master-0", Namespace: operatorclient.TargetNamespace}},
				{ObjectMeta: metav1.ObjectMeta{Name: "fencing-credentials-master-1", Namespace: operatorclient.TargetNamespace}},
			},
			expectedNodes: []string{"master-0", "master-1"},
		},
		{
			name: "some nodes missing secrets",
			nodes: []*corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "master-0"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "master-1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "master-2"}},
			},
			secrets: []*corev1.Secret{
				{ObjectMeta: metav1.ObjectMeta{Name: "fencing-credentials-master-0", Namespace: operatorclient.TargetNamespace}},
				// master-1 missing
				{ObjectMeta: metav1.ObjectMeta{Name: "fencing-credentials-master-2", Namespace: operatorclient.TargetNamespace}},
			},
			expectedNodes: []string{"master-0", "master-2"},
		},
		{
			name: "no nodes have secrets",
			nodes: []*corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "master-0"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "master-1"}},
			},
			secrets:       []*corev1.Secret{},
			expectedNodes: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup fake clients
			fakeKubeClient := fake.NewClientset()

			// Create informers
			kubeInformersForNamespaces := v1helpers.NewKubeInformersForNamespaces(
				fakeKubeClient,
				operatorclient.TargetNamespace,
			)

			// Start informers first
			stopCh := make(chan struct{})
			defer close(stopCh)
			kubeInformersForNamespaces.Start(stopCh)
			synced := kubeInformersForNamespaces.WaitForCacheSync(stopCh)
			for ns, typeSynced := range synced {
				for typ, s := range typeSynced {
					require.True(t, s, "informer for namespace %s type %v failed to sync", ns, typ)
				}
			}

			// Add secrets manually to the informer's indexer AFTER sync
			secretInformer := kubeInformersForNamespaces.InformersFor(operatorclient.TargetNamespace).Core().V1().Secrets().Informer()
			for _, secret := range tt.secrets {
				require.NoError(t, secretInformer.GetIndexer().Add(secret))
			}

			// Execute
			result, err := getNodesWithFencingSecrets(tt.nodes, kubeInformersForNamespaces)

			// Verify
			require.NoError(t, err)
			actualNodeNames := make([]string, len(result))
			for i, node := range result {
				actualNodeNames[i] = node.Name
			}
			require.ElementsMatch(t, tt.expectedNodes, actualNodeNames)
		})
	}
}

// retryableError is a helper type for testing retry logic
type retryableError struct {
	msg string
}

func (e *retryableError) Error() string {
	return e.msg
}
