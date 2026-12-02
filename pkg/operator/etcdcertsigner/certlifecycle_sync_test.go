package etcdcertsigner

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	features "github.com/openshift/api/features"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	"github.com/openshift/library-go/pkg/pki"

	"github.com/openshift/cluster-etcd-operator/pkg/dnshelpers"
	"github.com/openshift/cluster-etcd-operator/pkg/operator/health"
	"github.com/openshift/cluster-etcd-operator/pkg/operator/operatorclient"
	u "github.com/openshift/cluster-etcd-operator/pkg/testutils"
	"github.com/openshift/cluster-etcd-operator/pkg/tlshelpers"
)

const degradedCondition = "EtcdCertSignerControllerDegraded"

// lifecycleFixture is an EtcdCertSignerController over fake clients.
type lifecycleFixture struct {
	client   *fake.Clientset
	operator v1helpers.StaticPodOperatorClient
	// clock drives every controller the fixture starts. It starts at the
	// wall clock, because the legacy sync that some tests seed with reads
	// the wall clock.
	clock      *clocktesting.FakePassiveClock
	signer     *EtcdCertSignerController
	controller factory.Controller
	syncCtx    factory.SyncContext
	nodeLister corev1listers.NodeLister
}

func defaultControlPlaneNodes() []*corev1.Node {
	return []*corev1.Node{
		u.FakeNode("cp-0", u.WithMasterLabel(), u.WithNodeInternalIP("10.0.0.1")),
		u.FakeNode("cp-1", u.WithMasterLabel(), u.WithNodeInternalIP("10.0.0.2")),
		u.FakeNode("cp-2", u.WithMasterLabel(), u.WithNodeInternalIP("10.0.0.3")),
	}
}

// setupCertLifecycle starts from an empty openshift-etcd namespace with the
// given control-plane nodes, each reporting revision 3.
func setupCertLifecycle(t *testing.T, configurablePKI bool, nodes []*corev1.Node) *lifecycleFixture {
	opts := controllerOptions{
		configurablePKI:   configurablePKI,
		shortCertRotation: true,
	}
	if configurablePKI {
		profile := pki.DefaultPKIProfile()
		opts.provider = pki.NewStaticPKIProfileProvider(&profile)
	}
	f := newLifecycleFixture(nodes)
	f.start(t, opts)
	return f
}

// newLifecycleFixture creates the fake clients, without a controller.
func newLifecycleFixture(nodes []*corev1.Node) *lifecycleFixture {
	objects := []runtime.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: operatorclient.TargetNamespace}},
		u.BootstrapConfigMap(u.WithBootstrapStatus("complete")),
	}
	statusOpts := []func(*operatorv1.StaticPodOperatorStatus){u.WithLatestRevision(3)}
	for _, node := range nodes {
		objects = append(objects, node)
		statusOpts = append(statusOpts, u.WithNodeStatusAtCurrentRevisionNamed(3, node.Name))
	}
	return &lifecycleFixture{
		client: fake.NewSimpleClientset(objects...),
		clock:  clocktesting.NewFakePassiveClock(time.Now()),
		operator: v1helpers.NewFakeStaticPodOperatorClient(
			&operatorv1.StaticPodOperatorSpec{
				OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed},
			},
			u.StaticPodOperatorStatus(statusOpts...),
			nil,
			nil,
		),
	}
}

// controllerOptions selects the feature gates and PKI provider of a
// controller.
type controllerOptions struct {
	configurablePKI   bool
	shortCertRotation bool
	provider          pki.PKIProfileProvider
}

// start builds a new controller, with its own informers, over the fixture's
// clients, replacing any previous one.
func (f *lifecycleFixture) start(t *testing.T, opts controllerOptions) {
	t.Helper()
	recorder := events.NewInMemoryRecorder("test-cert-signer", f.clock)
	kubeInformers, signer, controller, err := f.newController(t, opts, recorder)
	require.NoError(t, err)

	stopChan := make(chan struct{})
	t.Cleanup(func() { close(stopChan) })
	kubeInformers.Start(stopChan)
	for ns := range kubeInformers.Namespaces() {
		kubeInformers.InformersFor(ns).WaitForCacheSync(stopChan)
	}

	f.signer = signer
	f.controller = controller
	f.syncCtx = factory.NewSyncContext("test", recorder)
	f.nodeLister = kubeInformers.InformersFor("").Core().V1().Nodes().Lister()
}

// newController builds a controller and its informers over the fixture's
// clients, without starting the informers.
func (f *lifecycleFixture) newController(t *testing.T, opts controllerOptions, recorder events.Recorder) (v1helpers.KubeInformersForNamespaces, *EtcdCertSignerController, factory.Controller, error) {
	t.Helper()
	kubeInformers := v1helpers.NewKubeInformersForNamespaces(f.client,
		"",
		operatorclient.TargetNamespace,
		operatorclient.OperatorNamespace,
		operatorclient.GlobalUserSpecifiedConfigNamespace,
		operatorclient.KubeSystemNamespace)
	nodeSelector, err := labels.Parse("node-role.kubernetes.io/master")
	require.NoError(t, err)

	registry := metrics.NewKubeRegistry()
	legacyregistry.DefaultGatherer = registry

	enabled := sets.New[configv1.FeatureGateName]()
	disabled := sets.New[configv1.FeatureGateName]()
	if opts.shortCertRotation {
		enabled.Insert(features.FeatureShortCertRotation)
	} else {
		disabled.Insert(features.FeatureShortCertRotation)
	}
	if opts.configurablePKI {
		enabled.Insert(features.FeatureGateConfigurablePKI)
	} else {
		disabled.Insert(features.FeatureGateConfigurablePKI)
	}
	featureGateAccessor := featuregates.NewHardcodedFeatureGateAccess(enabled.UnsortedList(), disabled.UnsortedList())

	signer, controller, err := newEtcdCertSignerController(
		health.NewMultiAlivenessChecker(),
		f.client,
		f.operator,
		kubeInformers,
		kubeInformers.InformersFor("").Core().V1().Nodes().Informer(),
		kubeInformers.InformersFor("").Core().V1().Nodes().Lister(),
		nodeSelector,
		recorder,
		f.clock,
		registry,
		false,
		featureGateAccessor,
		opts.provider,
	)
	return kubeInformers, signer, controller, err
}

func (f *lifecycleFixture) sync(t *testing.T) {
	t.Helper()
	require.NoError(t, f.controller.Sync(context.TODO(), f.syncCtx))
}

// rollOut simulates the revision controller and installer: it copies the
// current etcd-all-bundles to etcd-all-bundles-<revision> and moves every node
// to that revision.
func (f *lifecycleFixture) rollOut(t *testing.T, revision int32) {
	t.Helper()
	f.createRevision(t, revision)
	_, status, _, err := f.operator.GetStaticPodOperatorState()
	require.NoError(t, err)
	var nodes []string
	for _, ns := range status.NodeStatuses {
		nodes = append(nodes, ns.NodeName)
	}
	f.moveNodes(t, revision, nodes...)
}

// createRevision simulates the revision controller: it copies the current
// etcd-all-bundles to etcd-all-bundles-<revision>.
func (f *lifecycleFixture) createRevision(t *testing.T, revision int32) {
	t.Helper()
	ctx := context.TODO()
	current, err := f.client.CoreV1().ConfigMaps(operatorclient.TargetNamespace).Get(ctx, tlshelpers.EtcdAllBundlesConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
	_, err = f.client.CoreV1().ConfigMaps(operatorclient.TargetNamespace).Create(ctx,
		u.FakeConfigMap(operatorclient.TargetNamespace, fmt.Sprintf("%s-%d", tlshelpers.EtcdAllBundlesConfigMapName, revision), current.Data),
		metav1.CreateOptions{})
	require.NoError(t, err)
}

// moveNodes simulates the installer: it moves the named nodes to revision,
// which becomes the latest available revision. It does not touch the fake
// clientset, so a reactor may call it.
func (f *lifecycleFixture) moveNodes(t *testing.T, revision int32, nodes ...string) {
	t.Helper()
	_, status, rv, err := f.operator.GetStaticPodOperatorState()
	require.NoError(t, err)
	status = status.DeepCopy()
	status.LatestAvailableRevision = revision
	moved := 0
	for i := range status.NodeStatuses {
		if slices.Contains(nodes, status.NodeStatuses[i].NodeName) {
			status.NodeStatuses[i].CurrentRevision = revision
			moved++
		}
	}
	require.Equal(t, len(nodes), moved, "unknown node in %v", nodes)
	_, err = f.operator.UpdateStaticPodOperatorStatus(context.TODO(), rv, status)
	require.NoError(t, err)
}

func (f *lifecycleFixture) secret(t *testing.T, name string) *corev1.Secret {
	t.Helper()
	s, err := f.client.CoreV1().Secrets(operatorclient.TargetNamespace).Get(context.TODO(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return s
}

func (f *lifecycleFixture) configMap(t *testing.T, name string) *corev1.ConfigMap {
	t.Helper()
	cm, err := f.client.CoreV1().ConfigMaps(operatorclient.TargetNamespace).Get(context.TODO(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return cm
}

func (f *lifecycleFixture) forceRegenerate(t *testing.T, name string) {
	t.Helper()
	s := f.secret(t, name)
	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}
	s.Annotations[certlifecycle.AnnotationNotAfter] = certlifecycle.ForceRegenerationValue
	_, err := f.client.CoreV1().Secrets(operatorclient.TargetNamespace).Update(context.TODO(), s, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func (f *lifecycleFixture) condition(t *testing.T) operatorv1.OperatorCondition {
	t.Helper()
	_, status, _, err := f.operator.GetStaticPodOperatorState()
	require.NoError(t, err)
	cond := v1helpers.FindOperatorCondition(status.Conditions, degradedCondition)
	require.NotNilf(t, cond, "expected condition %s", degradedCondition)
	return *cond
}

// waitForNode waits until the node informer sees a node matching ok.
func (f *lifecycleFixture) waitForNode(t *testing.T, name string, ok func(*corev1.Node) bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		n, err := f.nodeLister.Get(name)
		return err == nil && ok(n)
	}, 10*time.Second, 10*time.Millisecond)
}

// writesTo counts the create and update actions on the named object.
func writesTo(actions []k8stesting.Action, resource, name string) int {
	count := 0
	for _, action := range actions {
		if action.GetResource().Resource != resource {
			continue
		}
		switch a := action.(type) {
		case k8stesting.CreateAction:
			if obj, ok := a.GetObject().(metav1.Object); ok && obj.GetName() == name {
				count++
			}
		case k8stesting.UpdateAction:
			if obj, ok := a.GetObject().(metav1.Object); ok && obj.GetName() == name {
				count++
			}
		}
	}
	return count
}

// objectWrites lists the names of Secrets and ConfigMaps created, updated or
// deleted.
func objectWrites(actions []k8stesting.Action) []string {
	var out []string
	for _, action := range actions {
		resource := action.GetResource().Resource
		if resource != "secrets" && resource != "configmaps" {
			continue
		}
		switch a := action.(type) {
		case k8stesting.CreateAction:
			out = append(out, a.GetVerb()+" "+resource+"/"+a.GetObject().(metav1.Object).GetName())
		case k8stesting.UpdateAction:
			out = append(out, a.GetVerb()+" "+resource+"/"+a.GetObject().(metav1.Object).GetName())
		case k8stesting.DeleteAction:
			out = append(out, a.GetVerb()+" "+resource+"/"+a.GetName())
		}
	}
	return out
}

func nodeSecretNames(node string) []string {
	return []string{
		tlshelpers.GetPeerClientSecretNameForNode(node),
		tlshelpers.GetServingSecretNameForNode(node),
		tlshelpers.GetServingMetricsSecretNameForNode(node),
	}
}

// expectedAllCertsKeys are the keys of etcd-all-certs for nodes.
func expectedAllCertsKeys(nodes ...string) []string {
	var keys []string
	for _, node := range nodes {
		for _, name := range nodeSecretNames(node) {
			keys = append(keys, name+".crt", name+".key")
		}
	}
	sort.Strings(keys)
	return keys
}

func dataKeys[V any](data map[string]V) []string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// leafData snapshots the data of every certificate Secret except the signers.
func leafData(t *testing.T, f *lifecycleFixture, nodes ...string) map[string]map[string][]byte {
	t.Helper()
	names := []string{tlshelpers.EtcdClientCertSecretName, tlshelpers.EtcdMetricsClientCertSecretName}
	for _, node := range nodes {
		names = append(names, nodeSecretNames(node)...)
	}
	out := map[string]map[string][]byte{}
	for _, name := range names {
		out[name] = f.secret(t, name).Data
	}
	return out
}

func parseChain(t *testing.T, s *corev1.Secret) []*x509.Certificate {
	t.Helper()
	certs, err := crypto.CertsFromPEM(s.Data[corev1.TLSCertKey])
	require.NoError(t, err)
	return certs
}

func parseBundle(t *testing.T, pem string) []*x509.Certificate {
	t.Helper()
	certs, err := crypto.CertsFromPEM([]byte(pem))
	require.NoError(t, err)
	return certs
}

// requireSignedBy checks that the leaf in secret was signed by the current
// certificate of the signer Secret.
func requireSignedBy(t *testing.T, f *lifecycleFixture, secretName, signerName string) {
	t.Helper()
	leaf := parseChain(t, f.secret(t, secretName))[0]
	signer := parseChain(t, f.secret(t, signerName))[0]
	require.NoErrorf(t, leaf.CheckSignatureFrom(signer), "%s should be signed by the current %s", secretName, signerName)
}

// assertLifecycleNodeCerts is assertNodeCerts without the extended key usage
// order: certlifecycle lists ServerAuth before ClientAuth, the legacy
// certificates the reverse.
func assertLifecycleNodeCerts(t *testing.T, nodes *corev1.NodeList, secretMap map[string]corev1.Secret) {
	t.Helper()
	for _, node := range nodes.Items {
		names, err := dnshelpers.GetInternalIPAddressesForNodeName(&node)
		require.NoError(t, err)
		for _, secretName := range nodeSecretNames(node.Name) {
			secret, ok := secretMap[secretName]
			require.Truef(t, ok, "expected secret/%s to exist", secretName)
			checkCertPairSecret(t, secretName, corev1.TLSCertKey, corev1.TLSPrivateKeyKey, secret.Data)
			cfg, err := crypto.GetTLSCertificateConfigFromBytes(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
			require.NoError(t, err)
			leaf := cfg.Certs[0]
			require.ElementsMatch(t, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, leaf.ExtKeyUsage)
			for _, name := range names {
				require.Truef(t, containsIP(leaf.IPAddresses, name), "expected %s to carry IP %s, has %v", secretName, name, leaf.IPAddresses)
			}
		}
	}
}

func assertAllCertificates(t *testing.T, f *lifecycleFixture) {
	t.Helper()
	nodes, secretMap, configMaps := allNodesAndSecrets(t, f.client)
	assertLifecycleNodeCerts(t, nodes, secretMap)
	assertStaticPodAllCerts(t, nodes, secretMap)
	assertCertificateCorrectness(t, secretMap)
	assertStaticPodAllBundles(t, configMaps)
	assertClientCerts(t, secretMap)
}

func TestCertLifecycleSyncFromEmpty(t *testing.T) {
	f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
	f.sync(t)

	nodes, secretMap, configMaps := allNodesAndSecrets(t, f.client)
	require.Equal(t, 3, len(nodes.Items))
	wantSecrets := []string{
		tlshelpers.EtcdAllCertsSecretName,
		tlshelpers.EtcdClientCertSecretName,
		tlshelpers.EtcdMetricsClientCertSecretName,
		tlshelpers.EtcdMetricsSignerCertSecretName,
		tlshelpers.EtcdSignerCertSecretName,
	}
	for _, node := range []string{"cp-0", "cp-1", "cp-2"} {
		wantSecrets = append(wantSecrets, nodeSecretNames(node)...)
	}
	sort.Strings(wantSecrets)
	require.Equal(t, wantSecrets, dataKeys(secretMap))
	require.Equal(t, []string{
		tlshelpers.EtcdAllBundlesConfigMapName,
		tlshelpers.EtcdSignerCaBundleConfigMapName,
		tlshelpers.EtcdMetricsSignerCaBundleConfigMapName,
	}, dataKeys(configMaps))

	// etcd-all-certs aggregates the node certificates only, as today.
	require.Equal(t, expectedAllCertsKeys("cp-0", "cp-1", "cp-2"), dataKeys(secretMap[tlshelpers.EtcdAllCertsSecretName].Data))
	allBundles := configMaps[tlshelpers.EtcdAllBundlesConfigMapName]
	require.Equal(t, []string{"metrics-ca-bundle.crt", "server-ca-bundle.crt"}, dataKeys(allBundles.Data))
	require.NotContains(t, allBundles.Annotations, BundleRolloutRevisionAnnotation)

	assertAllCertificates(t, f)
	assertBundleCorrectness(t, secretMap, configMaps)
	assertExpirationMetric(t)
	for _, node := range []string{"cp-0", "cp-1", "cp-2"} {
		requireSignedBy(t, f, tlshelpers.GetPeerClientSecretNameForNode(node), tlshelpers.EtcdSignerCertSecretName)
		requireSignedBy(t, f, tlshelpers.GetServingSecretNameForNode(node), tlshelpers.EtcdSignerCertSecretName)
		requireSignedBy(t, f, tlshelpers.GetServingMetricsSecretNameForNode(node), tlshelpers.EtcdMetricsSignerCertSecretName)
	}
	requireSignedBy(t, f, tlshelpers.EtcdClientCertSecretName, tlshelpers.EtcdSignerCertSecretName)
	requireSignedBy(t, f, tlshelpers.EtcdMetricsClientCertSecretName, tlshelpers.EtcdMetricsSignerCertSecretName)

	cond := f.condition(t)
	require.Equal(t, operatorv1.ConditionFalse, cond.Status)
	require.Empty(t, cond.Message)

	// A second sync changes nothing.
	f.client.ClearActions()
	f.sync(t)
	require.Empty(t, objectWrites(f.client.Actions()))
}

// recordingSyncContext records the delays a sync requeues with.
type recordingSyncContext struct {
	factory.SyncContext
	queue *recordingQueue
}

func (r recordingSyncContext) Queue() workqueue.RateLimitingInterface { return r.queue }

type recordingQueue struct {
	workqueue.RateLimitingInterface
	addAfter []time.Duration
}

func (q *recordingQueue) AddAfter(item interface{}, d time.Duration) {
	q.addAfter = append(q.addAfter, d)
	q.RateLimitingInterface.AddAfter(item, d)
}

func TestCertLifecycleKeepPassRequeuesAtNextTransition(t *testing.T) {
	f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
	f.sync(t)
	f.clock.SetTime(f.clock.Now().Add(10 * time.Minute))

	// Every certificate is kept, so only their next transitions requeue.
	f.client.ClearActions()
	queue := &recordingQueue{RateLimitingInterface: f.syncCtx.Queue()}
	require.NoError(t, f.controller.Sync(context.TODO(), recordingSyncContext{SyncContext: f.syncCtx, queue: queue}))
	require.Empty(t, objectWrites(f.client.Actions()))

	// With short cert rotation the earliest transition is the first
	// certificate becoming due: a leaf renews after 90 minutes, sooner than
	// its NearExpiry point and its expiry, and sooner than the signers.
	lifetimes := f.signer.lifecycle.lifetimes
	renewAt := map[string]time.Duration{
		tlshelpers.EtcdSignerCertSecretName:        lifetimes.Signer.RenewAfter,
		tlshelpers.EtcdMetricsSignerCertSecretName: lifetimes.Signer.RenewAfter,
		tlshelpers.EtcdClientCertSecretName:        lifetimes.Leaf.RenewAfter,
		tlshelpers.EtcdMetricsClientCertSecretName: lifetimes.Leaf.RenewAfter,
	}
	for _, node := range []string{"cp-0", "cp-1", "cp-2"} {
		for _, name := range nodeSecretNames(node) {
			renewAt[name] = lifetimes.Leaf.RenewAfter
		}
	}
	var earliest time.Time
	for name, renewAfter := range renewAt {
		at := parseChain(t, f.secret(t, name))[0].NotBefore.Add(renewAfter)
		if earliest.IsZero() || at.Before(earliest) {
			earliest = at
		}
	}
	require.Equal(t, []time.Duration{earliest.Sub(f.clock.Now())}, queue.addAfter)
}

// signerRotation describes the rotation of one signer.
type signerRotation struct {
	// signer is the signer Secret.
	signer string
	// allBundlesKey is the etcd-all-bundles key that carries its root.
	allBundlesKey string
	// rotating are the leaves the signer issues; stable are the others.
	rotating []string
	stable   []string
	// waiting are spec names that must, and notWaiting spec name prefixes
	// that must not, appear in the waiting message.
	waiting    []string
	notWaiting []string
}

var nodeNames = []string{"cp-0", "cp-1", "cp-2"}

func serverSignerRotation() signerRotation {
	r := signerRotation{
		signer:        tlshelpers.EtcdSignerCertSecretName,
		allBundlesKey: serverCABundleKey,
		rotating:      []string{tlshelpers.EtcdClientCertSecretName},
		stable:        []string{tlshelpers.EtcdMetricsClientCertSecretName},
		waiting:       []string{"EtcdClient", "EtcdPeer-cp-0", "EtcdServing-cp-2"},
		notWaiting:    []string{"EtcdMetricClient", "EtcdServingMetrics-"},
	}
	for _, node := range nodeNames {
		r.rotating = append(r.rotating, tlshelpers.GetPeerClientSecretNameForNode(node), tlshelpers.GetServingSecretNameForNode(node))
		r.stable = append(r.stable, tlshelpers.GetServingMetricsSecretNameForNode(node))
	}
	return r
}

func metricsSignerRotation() signerRotation {
	r := signerRotation{
		signer:        tlshelpers.EtcdMetricsSignerCertSecretName,
		allBundlesKey: metricsCABundleKey,
		rotating:      []string{tlshelpers.EtcdMetricsClientCertSecretName},
		stable:        []string{tlshelpers.EtcdClientCertSecretName},
		waiting:       []string{"EtcdMetricClient", "EtcdServingMetrics-cp-1"},
		notWaiting:    []string{"EtcdClient:", "EtcdPeer-", "EtcdServing-"},
	}
	for _, node := range nodeNames {
		r.rotating = append(r.rotating, tlshelpers.GetServingMetricsSecretNameForNode(node))
		r.stable = append(r.stable, tlshelpers.GetPeerClientSecretNameForNode(node), tlshelpers.GetServingSecretNameForNode(node))
	}
	return r
}

// startSignerWait issues everything, rolls the bundles out, then
// force-regenerates the signer of r without a bridge, so its leaves wait for
// a revision that trusts the new root. It returns the leaves as they were
// before the rotation.
func startSignerWait(t *testing.T, f *lifecycleFixture, r signerRotation) map[string]map[string][]byte {
	t.Helper()
	f.signer.disableCrossSigning = true
	f.sync(t)
	f.rollOut(t, 4)
	f.sync(t)

	before := leafData(t, f, nodeNames...)
	oldSigner := f.secret(t, r.signer)
	oldAllCerts := f.secret(t, tlshelpers.EtcdAllCertsSecretName)

	f.forceRegenerate(t, r.signer)
	f.client.ClearActions()
	f.sync(t)

	newSigner := f.secret(t, r.signer)
	require.NotEqual(t, oldSigner.Data, newSigner.Data)
	require.Len(t, parseChain(t, newSigner), 1, "cross-signing is disabled: no bridge")
	newRoot := parseChain(t, newSigner)[0]
	allBundle := parseBundle(t, f.configMap(t, tlshelpers.EtcdAllBundlesConfigMapName).Data[r.allBundlesKey])
	require.Len(t, allBundle, 2)
	require.True(t, certlifecycle.InBundle(newRoot, allBundle))

	require.Equal(t, before, leafData(t, f, nodeNames...), "leaves must wait for the revision rollout")
	require.Equal(t, 0, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
	require.Equal(t, oldAllCerts.Data, f.secret(t, tlshelpers.EtcdAllCertsSecretName).Data)

	cond := f.condition(t)
	require.Equal(t, operatorv1.ConditionFalse, cond.Status)
	require.Contains(t, cond.Message, "RevisionRolledOut(etcd-all-bundles)")
	for _, name := range r.waiting {
		require.Contains(t, cond.Message, name+": waiting for")
	}
	for _, name := range r.notWaiting {
		require.NotContains(t, cond.Message, name)
	}
	return before
}

func TestCertLifecycleSignerRotationWaitsForRevision(t *testing.T) {
	testCases := []struct {
		name     string
		rotation signerRotation
	}{
		{
			name:     "etcd-signer",
			rotation: serverSignerRotation(),
		},
		{
			name:     "etcd-metric-signer",
			rotation: metricsSignerRotation(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
			before := startSignerWait(t, f, tc.rotation)

			// Still waiting while the nodes run a revision without the new root.
			f.sync(t)
			require.Equal(t, before, leafData(t, f, nodeNames...))
			signer := f.secret(t, tc.rotation.signer).Data
			allBundles := f.configMap(t, tlshelpers.EtcdAllBundlesConfigMapName).Data

			// Revision 5 contains the new root, but cp-2 still runs revision 4:
			// the leaves keep waiting, while the signer and etcd-all-bundles
			// have already moved on.
			f.createRevision(t, 5)
			f.moveNodes(t, 5, "cp-0", "cp-1")
			f.client.ClearActions()
			f.sync(t)
			require.Equal(t, before, leafData(t, f, nodeNames...), "leaves must wait for every node")
			require.Equal(t, 0, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
			require.Equal(t, signer, f.secret(t, tc.rotation.signer).Data)
			require.Equal(t, allBundles, f.configMap(t, tlshelpers.EtcdAllBundlesConfigMapName).Data)
			newRoot := parseChain(t, f.secret(t, tc.rotation.signer))[0]
			require.True(t, certlifecycle.InBundle(newRoot, parseBundle(t, allBundles[tc.rotation.allBundlesKey])))
			cond := f.condition(t)
			require.Equal(t, operatorv1.ConditionFalse, cond.Status)
			require.Contains(t, cond.Message, "cp-2 (revision 4)")
			require.NotContains(t, cond.Message, "cp-0 (revision")

			// The last node reaches revision 5.
			f.moveNodes(t, 5, "cp-2")
			f.client.ClearActions()
			f.sync(t)

			after := leafData(t, f, nodeNames...)
			for _, name := range tc.rotation.rotating {
				require.NotEqualf(t, before[name], after[name], "%s should be reissued", name)
				requireSignedBy(t, f, name, tc.rotation.signer)
			}
			for _, name := range tc.rotation.stable {
				require.Equalf(t, before[name], after[name], "%s should not change", name)
			}
			require.Equal(t, 1, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
			assertAllCertificates(t, f)

			cond = f.condition(t)
			require.Equal(t, operatorv1.ConditionFalse, cond.Status)
			require.Empty(t, cond.Message)
		})
	}
}

func TestCertLifecycleSignerRotationWithBridge(t *testing.T) {
	f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
	f.sync(t)
	f.rollOut(t, 4)
	f.sync(t)
	before := leafData(t, f, "cp-0", "cp-1", "cp-2")
	oldRoot := parseChain(t, f.secret(t, tlshelpers.EtcdSignerCertSecretName))[0]

	// Reissued within the same second as the old root: CA names must still
	// differ, or the bridge would not be recognized.
	f.forceRegenerate(t, tlshelpers.EtcdSignerCertSecretName)
	f.client.ClearActions()
	f.sync(t)

	signerChain := parseChain(t, f.secret(t, tlshelpers.EtcdSignerCertSecretName))
	require.Len(t, signerChain, 2, "the new root carries a bridge from the old one")
	require.NoError(t, signerChain[1].CheckSignatureFrom(oldRoot))

	after := leafData(t, f, "cp-0", "cp-1", "cp-2")
	for _, name := range []string{
		tlshelpers.EtcdClientCertSecretName,
		tlshelpers.GetPeerClientSecretNameForNode("cp-0"),
		tlshelpers.GetServingSecretNameForNode("cp-1"),
		tlshelpers.GetPeerClientSecretNameForNode("cp-2"),
	} {
		require.NotEqualf(t, before[name], after[name], "%s should be reissued in the same sync", name)
		requireSignedBy(t, f, name, tlshelpers.EtcdSignerCertSecretName)
	}
	require.Equal(t, before[tlshelpers.EtcdMetricsClientCertSecretName], after[tlshelpers.EtcdMetricsClientCertSecretName])
	require.Equal(t, 1, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
	assertAllCertificates(t, f)

	// The two revisioned objects are the last writes of the pass, back to
	// back, so the revision controller copies both into one revision instead
	// of rolling out the new bundle with the old certificates first.
	writes := objectWrites(f.client.Actions())
	require.GreaterOrEqual(t, len(writes), 2)
	require.Equal(t, []string{
		"update configmaps/" + tlshelpers.EtcdAllBundlesConfigMapName,
		"update secrets/" + tlshelpers.EtcdAllCertsSecretName,
	}, writes[len(writes)-2:], "all writes: %v", writes)

	cond := f.condition(t)
	require.Equal(t, operatorv1.ConditionFalse, cond.Status)
	require.Empty(t, cond.Message)
}

// isRevisionedBundleGet reports whether action reads a revisioned copy of
// etcd-all-bundles, as the RevisionRolledOut gate does once per node.
func isRevisionedBundleGet(action k8stesting.Action) bool {
	get, ok := action.(k8stesting.GetAction)
	return ok && get.GetResource().Resource == "configmaps" &&
		strings.HasPrefix(get.GetName(), tlshelpers.EtcdAllBundlesConfigMapName+"-")
}

// TestCertLifecycleObservesGatesOncePerPolicy checks that a steady-state sync
// observes the leaf gates once per policy, not once per leaf.
func TestCertLifecycleObservesGatesOncePerPolicy(t *testing.T) {
	f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
	f.sync(t)
	f.rollOut(t, 4)
	f.sync(t)

	f.client.ClearActions()
	f.sync(t)
	require.Empty(t, objectWrites(f.client.Actions()))

	gets := 0
	for _, action := range f.client.Actions() {
		if isRevisionedBundleGet(action) {
			gets++
		}
	}
	// One observation for the etcd-signer leaves and one for the
	// etcd-metric-signer leaves, each reading one revisioned bundle per node.
	require.Equal(t, 2*len(nodeNames), gets)
}

// TestCertLifecycleLeavesShareOneGateObservation checks that every leaf of a
// policy sees the same gate result within a sync: a node reaching the trusting
// revision midway through a sync must not issue some leaves and leave the
// others waiting, which would take two etcd-all-certs writes and two rollouts.
func TestCertLifecycleLeavesShareOneGateObservation(t *testing.T) {
	f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
	r := serverSignerRotation()
	before := startSignerWait(t, f, r)

	// Revision 5 trusts the new root. cp-0 and cp-1 run it; cp-2 reaches it
	// right after the first gate observation of the next sync.
	f.createRevision(t, 5)
	f.moveNodes(t, 5, "cp-0", "cp-1")
	gets := 0
	f.client.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if isRevisionedBundleGet(action) {
			gets++
			if gets == len(nodeNames) {
				f.moveNodes(t, 5, "cp-2")
			}
		}
		return false, nil, nil
	})

	f.client.ClearActions()
	f.sync(t)
	during := leafData(t, f, nodeNames...)
	for _, name := range append(r.rotating, r.stable...) {
		require.Equalf(t, before[name], during[name], "%s must not change in the sync where the gate opened midway", name)
	}
	require.Equal(t, 0, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
	cond := f.condition(t)
	require.Equal(t, operatorv1.ConditionFalse, cond.Status)
	for _, name := range r.waiting {
		require.Contains(t, cond.Message, name+": waiting for")
	}

	// The next sync issues every leaf at once.
	f.client.ClearActions()
	f.sync(t)
	after := leafData(t, f, nodeNames...)
	for _, name := range r.rotating {
		require.NotEqualf(t, before[name], after[name], "%s should be reissued", name)
		requireSignedBy(t, f, name, r.signer)
	}
	for _, name := range r.stable {
		require.Equalf(t, before[name], after[name], "%s should not change", name)
	}
	require.Equal(t, 1, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
	assertAllCertificates(t, f)
}

func TestCertLifecycleNewNodeDuringWait(t *testing.T) {
	f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
	before := startSignerWait(t, f, serverSignerRotation())

	_, err := f.client.CoreV1().Nodes().Create(context.TODO(), u.FakeNode("cp-3", u.WithMasterLabel(), u.WithNodeInternalIP("10.0.0.4")), metav1.CreateOptions{})
	require.NoError(t, err)
	f.waitForNode(t, "cp-3", func(*corev1.Node) bool { return true })

	f.client.ClearActions()
	f.sync(t)

	require.Equal(t, before, leafData(t, f, "cp-0", "cp-1", "cp-2"), "other nodes keep waiting")
	requireSignedBy(t, f, tlshelpers.GetPeerClientSecretNameForNode("cp-3"), tlshelpers.EtcdSignerCertSecretName)
	requireSignedBy(t, f, tlshelpers.GetServingSecretNameForNode("cp-3"), tlshelpers.EtcdSignerCertSecretName)
	requireSignedBy(t, f, tlshelpers.GetServingMetricsSecretNameForNode("cp-3"), tlshelpers.EtcdMetricsSignerCertSecretName)
	require.Equal(t, 1, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
	require.Equal(t, expectedAllCertsKeys("cp-0", "cp-1", "cp-2", "cp-3"), dataKeys(f.secret(t, tlshelpers.EtcdAllCertsSecretName).Data))
	// Not assertAllCertificates: the waiting leaves are still signed by the
	// previous root.
	nodes, secretMap, configMaps := allNodesAndSecrets(t, f.client)
	assertLifecycleNodeCerts(t, nodes, secretMap)
	assertStaticPodAllCerts(t, nodes, secretMap)
	assertStaticPodAllBundles(t, configMaps)

	cond := f.condition(t)
	require.Equal(t, operatorv1.ConditionFalse, cond.Status)
	require.Contains(t, cond.Message, "EtcdPeer-cp-0: waiting for")
	require.NotContains(t, cond.Message, "cp-3")
}

func TestCertLifecycleNodeIPChange(t *testing.T) {
	f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
	f.sync(t)
	f.rollOut(t, 4)
	f.sync(t)
	before := leafData(t, f, "cp-0", "cp-1", "cp-2")

	n, err := f.client.CoreV1().Nodes().Get(context.TODO(), "cp-1", metav1.GetOptions{})
	require.NoError(t, err)
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.100.100.1"}}
	_, err = f.client.CoreV1().Nodes().Update(context.TODO(), n, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.waitForNode(t, "cp-1", func(n *corev1.Node) bool {
		return len(n.Status.Addresses) == 1 && n.Status.Addresses[0].Address == "10.100.100.1"
	})

	f.client.ClearActions()
	f.sync(t)

	after := leafData(t, f, "cp-0", "cp-1", "cp-2")
	for name := range before {
		changed := false
		for _, cp1 := range nodeSecretNames("cp-1") {
			if name == cp1 {
				changed = true
			}
		}
		if changed {
			require.NotEqualf(t, before[name], after[name], "%s should be reissued", name)
			leaf := parseChain(t, f.secret(t, name))[0]
			require.Truef(t, containsIP(leaf.IPAddresses, "10.100.100.1"), "%s should carry the new IP, has %v", name, leaf.IPAddresses)
			require.Falsef(t, containsIP(leaf.IPAddresses, "10.0.0.2"), "%s should not carry the old IP", name)
		} else {
			require.Equalf(t, before[name], after[name], "%s should not change", name)
		}
	}
	require.Equal(t, 1, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
	assertAllCertificates(t, f)
}

func TestCertLifecycleNonCanonicalIPv6IsStable(t *testing.T) {
	nodes := []*corev1.Node{
		u.FakeNode("cp-0", u.WithMasterLabel(), u.WithNodeInternalIP("2001:db8:0:0:0:0:0:1")),
		u.FakeNode("cp-1", u.WithMasterLabel(), u.WithNodeInternalIP("10.0.0.2")),
		u.FakeNode("cp-2", u.WithMasterLabel(), u.WithNodeInternalIP("10.0.0.3")),
	}
	f := setupCertLifecycle(t, true, nodes)
	f.sync(t)

	for _, name := range nodeSecretNames("cp-0") {
		leaf := parseChain(t, f.secret(t, name))[0]
		require.Truef(t, containsIP(leaf.IPAddresses, "2001:db8::1"), "%s should carry the IPv6 address, has %v", name, leaf.IPAddresses)
	}
	before := leafData(t, f, "cp-0", "cp-1", "cp-2")

	f.client.ClearActions()
	f.sync(t)
	require.Empty(t, objectWrites(f.client.Actions()), "the canonical SANs must not look like drift from the raw node address")
	require.Equal(t, before, leafData(t, f, "cp-0", "cp-1", "cp-2"))
}

func TestCertLifecycleNodeIPChangeDuringSignerWait(t *testing.T) {
	f := setupCertLifecycle(t, true, defaultControlPlaneNodes())
	before := startSignerWait(t, f, serverSignerRotation())
	oldMetricsSigner := f.secret(t, tlshelpers.EtcdMetricsSignerCertSecretName).Data

	setInternalIP(t, f, "cp-1", "10.100.100.1")
	f.client.ClearActions()
	f.sync(t)

	// The serving-metrics certificate keeps its anchor (etcd-metric-signer did
	// not rotate), so it reissues with the new IP without consulting gates.
	metricsCP1 := tlshelpers.GetServingMetricsSecretNameForNode("cp-1")
	during := leafData(t, f, nodeNames...)
	require.NotEqual(t, before[metricsCP1], during[metricsCP1])
	requireIPs(t, f, metricsCP1, "10.100.100.1", "10.0.0.2")
	require.Equal(t, oldMetricsSigner, f.secret(t, tlshelpers.EtcdMetricsSignerCertSecretName).Data)
	// Peer and serving would move to the new, not yet trusted root: they wait,
	// keeping the old IP.
	for name := range before {
		if name == metricsCP1 {
			continue
		}
		require.Equalf(t, before[name], during[name], "%s should not change while the signer waits", name)
	}
	requireIPs(t, f, tlshelpers.GetPeerClientSecretNameForNode("cp-1"), "10.0.0.2", "10.100.100.1")
	cond := f.condition(t)
	require.Equal(t, operatorv1.ConditionFalse, cond.Status)
	require.Contains(t, cond.Message, "EtcdPeer-cp-1: waiting for")
	require.Contains(t, cond.Message, "EtcdServing-cp-1: waiting for")
	require.NotContains(t, cond.Message, "EtcdServingMetrics-cp-1")

	// Once every node runs a revision that trusts the new root, peer and
	// serving certificates of every node reissue, cp-1's with the new IP.
	f.rollOut(t, 5)
	f.client.ClearActions()
	f.sync(t)

	after := leafData(t, f, nodeNames...)
	for _, node := range nodeNames {
		for _, name := range []string{tlshelpers.GetPeerClientSecretNameForNode(node), tlshelpers.GetServingSecretNameForNode(node)} {
			require.NotEqualf(t, during[name], after[name], "%s should be reissued", name)
			requireSignedBy(t, f, name, tlshelpers.EtcdSignerCertSecretName)
		}
	}
	requireIPs(t, f, tlshelpers.GetPeerClientSecretNameForNode("cp-1"), "10.100.100.1", "10.0.0.2")
	requireIPs(t, f, tlshelpers.GetServingSecretNameForNode("cp-1"), "10.100.100.1", "10.0.0.2")
	require.Equal(t, 1, writesTo(f.client.Actions(), "secrets", tlshelpers.EtcdAllCertsSecretName))
	assertAllCertificates(t, f)
	cond = f.condition(t)
	require.Equal(t, operatorv1.ConditionFalse, cond.Status)
	require.Empty(t, cond.Message)
}

// TestCertLifecycleAdoptionIsQuiet enables ConfigurablePKI on certificates the
// legacy sync wrote: with a legacy-equivalent (Unmanaged) profile nothing is
// rewritten.
func TestCertLifecycleAdoptionIsQuiet(t *testing.T) {
	testCases := []struct {
		name              string
		shortCertRotation bool
	}{
		{
			name:              "default lifetimes",
			shortCertRotation: false,
		},
		{
			name:              "short cert rotation",
			shortCertRotation: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(defaultControlPlaneNodes())
			f.start(t, controllerOptions{
				configurablePKI:   false,
				shortCertRotation: tc.shortCertRotation,
			})
			f.sync(t)
			f.sync(t)
			f.rollOut(t, 4)
			f.sync(t)
			require.Contains(t, f.configMap(t, tlshelpers.EtcdAllBundlesConfigMapName).Annotations, BundleRolloutRevisionAnnotation,
				"the certificates must come from the legacy sync")

			// The legacy sync stamped its certificates with the wall clock,
			// which has moved on since the fixture's clock was set.
			f.clock.SetTime(time.Now())
			f.start(t, controllerOptions{
				configurablePKI:   true,
				shortCertRotation: tc.shortCertRotation,
				provider:          pki.NewStaticPKIProfileProvider(nil),
			})
			f.client.ClearActions()
			f.sync(t)

			require.Empty(t, objectWrites(f.client.Actions()))
			cond := f.condition(t)
			require.Equal(t, operatorv1.ConditionFalse, cond.Status)
			require.Empty(t, cond.Message)
		})
	}
}

// setInternalIP replaces the node's addresses with one InternalIP and waits
// until the node informer sees it.
func setInternalIP(t *testing.T, f *lifecycleFixture, node, ip string) {
	t.Helper()
	n, err := f.client.CoreV1().Nodes().Get(context.TODO(), node, metav1.GetOptions{})
	require.NoError(t, err)
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	_, err = f.client.CoreV1().Nodes().Update(context.TODO(), n, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.waitForNode(t, node, func(n *corev1.Node) bool {
		return len(n.Status.Addresses) == 1 && n.Status.Addresses[0].Address == ip
	})
}

// requireIPs checks the leaf in the Secret carries has and not hasNot.
func requireIPs(t *testing.T, f *lifecycleFixture, secretName, has, hasNot string) {
	t.Helper()
	leaf := parseChain(t, f.secret(t, secretName))[0]
	require.Truef(t, containsIP(leaf.IPAddresses, has), "%s should carry %s, has %v", secretName, has, leaf.IPAddresses)
	require.Falsef(t, containsIP(leaf.IPAddresses, hasNot), "%s should not carry %s, has %v", secretName, hasNot, leaf.IPAddresses)
}

func TestCertLifecycleBlockedNodeDegrades(t *testing.T) {
	nodes := append(defaultControlPlaneNodes(), u.FakeNode("cp-3", u.WithMasterLabel()))
	f := setupCertLifecycle(t, true, nodes)
	f.sync(t)

	cond := f.condition(t)
	require.Equal(t, operatorv1.ConditionTrue, cond.Status)
	require.Equal(t, "CertificatesBlocked", cond.Reason)
	for _, name := range []string{"EtcdPeer-cp-3", "EtcdServing-cp-3", "EtcdServingMetrics-cp-3"} {
		require.Contains(t, cond.Message, name+": hostnames are not available")
	}
	require.Contains(t, cond.Message, tlshelpers.EtcdAllCertsSecretName+": not written: missing certificates")

	// The other nodes' certificates are issued, but no partial aggregate is
	// rolled out.
	_, secretMap, _ := allNodesAndSecrets(t, f.client)
	for _, node := range nodeNames {
		for _, name := range nodeSecretNames(node) {
			require.Contains(t, secretMap, name)
		}
	}
	require.NotContains(t, secretMap, tlshelpers.EtcdAllCertsSecretName)
}

// TestCertLifecycleRequiresPKIProvider checks that the controller refuses to
// start with ConfigurablePKI enabled and no PKI profile provider, which can
// only be a wiring bug: certificates would silently use the legacy keys.
func TestCertLifecycleRequiresPKIProvider(t *testing.T) {
	profile := pki.DefaultPKIProfile()
	testCases := []struct {
		name            string
		configurablePKI bool
		provider        pki.PKIProfileProvider
		wantErr         string
	}{
		{
			name:            "gate on, no provider",
			configurablePKI: true,
			provider:        nil,
			wantErr:         "PKI profile provider",
		},
		{
			name:            "gate on, provider with no profile",
			configurablePKI: true,
			provider:        pki.NewStaticPKIProfileProvider(nil),
		},
		{
			name:            "gate on, provider with a profile",
			configurablePKI: true,
			provider:        pki.NewStaticPKIProfileProvider(&profile),
		},
		{
			name:            "gate off, no provider",
			configurablePKI: false,
			provider:        nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(defaultControlPlaneNodes())
			recorder := events.NewInMemoryRecorder("test-cert-signer", f.clock)
			_, _, _, err := f.newController(t, controllerOptions{
				configurablePKI: tc.configurablePKI,
				provider:        tc.provider,
			}, recorder)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestCertLifecycleGateOff(t *testing.T) {
	f := setupCertLifecycle(t, false, defaultControlPlaneNodes())
	f.sync(t)

	// The legacy path still tags etcd-all-bundles with the rollout revision.
	allBundles := f.configMap(t, tlshelpers.EtcdAllBundlesConfigMapName)
	require.Contains(t, allBundles.Annotations, BundleRolloutRevisionAnnotation)
	// And aggregates the node certificates only.
	require.Equal(t, expectedAllCertsKeys("cp-0", "cp-1", "cp-2"), dataKeys(f.secret(t, tlshelpers.EtcdAllCertsSecretName).Data))
}

func containsIP(ips []net.IP, want string) bool {
	w := net.ParseIP(want)
	for _, ip := range ips {
		if ip.Equal(w) {
			return true
		}
	}
	return false
}
