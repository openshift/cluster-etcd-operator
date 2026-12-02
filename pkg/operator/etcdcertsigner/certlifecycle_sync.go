package etcdcertsigner

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1informers "k8s.io/client-go/informers/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"

	apiannotations "github.com/openshift/api/annotations"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/staticpod/trustgates"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	"github.com/openshift/library-go/pkg/pki"

	"github.com/openshift/cluster-etcd-operator/pkg/operator/operatorclient"
	"github.com/openshift/cluster-etcd-operator/pkg/tlshelpers"
)

// certLifecycleConfig is what syncCertLifecycle needs besides the legacy
// controller fields.
type certLifecycleConfig struct {
	lifetimes tlshelpers.EtcdLifetimes
	keys      func(profileName string) certlifecycle.KeySource
	// serverLeafPolicy gates the leaves of etcd-signer, metricsLeafPolicy
	// the leaves of etcd-metric-signer.
	serverLeafPolicy  certlifecycle.Policy
	metricsLeafPolicy certlifecycle.Policy
	// configMaps reads openshift-etcd ConfigMaps through the client.
	configMaps corev1listers.ConfigMapLister
}

func newCertLifecycleConfig(
	shortCertRotation bool,
	provider pki.PKIProfileProvider,
	operatorClient v1helpers.StaticPodOperatorClient,
	cmInformer corev1informers.ConfigMapInformer,
	cmLister corev1listers.ConfigMapLister,
) certLifecycleConfig {
	keysProvider := unmanagedAsLegacyProvider{inner: provider}
	revisioned := clientBackedConfigMapInformer{ConfigMapInformer: cmInformer, lister: cmLister}
	leafPolicy := func(key string) certlifecycle.Policy {
		return certlifecycle.Routine().GatedBy(certlifecycle.AnyOf(
			certlifecycle.BridgeAvailable(),
			trustgates.RevisionRolledOut(operatorClient, revisioned, trustgates.RevisionedBundle{
				Namespace: operatorclient.TargetNamespace,
				Name:      tlshelpers.EtcdAllBundlesConfigMapName,
				Key:       key,
			}),
		))
	}
	return certLifecycleConfig{
		lifetimes: tlshelpers.NewEtcdLifetimes(shortCertRotation),
		keys: func(profileName string) certlifecycle.KeySource {
			return certlifecycle.ProfileKeys(keysProvider, profileName)
		},
		serverLeafPolicy:  leafPolicy(serverCABundleKey),
		metricsLeafPolicy: leafPolicy(metricsCABundleKey),
		configMaps:        cmLister,
	}
}

const (
	serverCABundleKey  = "server-ca-bundle.crt"
	metricsCABundleKey = "metrics-ca-bundle.crt"
)

// clientBackedConfigMapInformer hands the RevisionRolledOut gate the
// client-backed lister, so it reads the revisioned bundles as the rest of the
// sync reads its objects: without informer lag.
type clientBackedConfigMapInformer struct {
	corev1informers.ConfigMapInformer
	lister corev1listers.ConfigMapLister
}

func (i clientBackedConfigMapInformer) Lister() corev1listers.ConfigMapLister { return i.lister }

// outcome is what syncing one certificate or trust bundle produced.
type outcome struct {
	// name is the spec name.
	name string
	// blocked is the problem of a Blocked plan.
	blocked error
	// err is a failure to read, issue or write.
	err error
	// waiting describes the closed gates of a Wait plan.
	waiting string
	// recheckAt is when to plan again although nothing changed: when a
	// closed gate asked to be evaluated again, or when a kept certificate
	// next becomes due, near expiry or expired.
	recheckAt time.Time
}

// syncStatus collects the outcomes of one sync.
type syncStatus struct {
	outcomes []outcome
}

func (s *syncStatus) add(o outcome) {
	s.outcomes = append(s.outcomes, o)
}

func (s *syncStatus) errors() []error {
	var errs []error
	for _, o := range s.outcomes {
		if o.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", o.name, o.err))
		}
	}
	return errs
}

// condition is the EtcdCertSignerControllerDegraded condition: True with one
// "<Name>: <problem>" line per blocked or failed object, otherwise False with
// one "<Name>: waiting for <gates>" line per waiting certificate.
func (s *syncStatus) condition() operatorv1.OperatorCondition {
	var degraded, waiting []string
	failed := false
	for _, o := range s.outcomes {
		switch {
		case o.err != nil:
			failed = true
			degraded = append(degraded, fmt.Sprintf("%s: %v", o.name, o.err))
		case o.blocked != nil:
			degraded = append(degraded, fmt.Sprintf("%s: %v", o.name, o.blocked))
		case o.waiting != "":
			waiting = append(waiting, fmt.Sprintf("%s: waiting for %s", o.name, o.waiting))
		}
	}
	if len(degraded) > 0 {
		reason := "CertificatesBlocked"
		if failed {
			reason = "Error"
		}
		return operatorv1.OperatorCondition{
			Type:    "EtcdCertSignerControllerDegraded",
			Status:  operatorv1.ConditionTrue,
			Reason:  reason,
			Message: strings.Join(degraded, "\n"),
		}
	}
	return operatorv1.OperatorCondition{
		Type:    "EtcdCertSignerControllerDegraded",
		Status:  operatorv1.ConditionFalse,
		Reason:  "AsExpected",
		Message: strings.Join(waiting, "\n"),
	}
}

// recheckAt is the earliest recheck time of the outcomes, or zero.
func (s *syncStatus) recheckAt() time.Time {
	var at time.Time
	for _, o := range s.outcomes {
		if !o.recheckAt.IsZero() && (at.IsZero() || o.recheckAt.Before(at)) {
			at = o.recheckAt
		}
	}
	return at
}

// syncCertLifecycle keeps every etcd certificate current with the
// certlifecycle primitives, in one pass:
//  1. the signers, which consult no gates;
//  2. their trust bundles;
//  3. the client certificates and every control-plane node's peer, serving
//     and serving-metrics certificates, whose rotation to a new trust anchor
//     waits until a bridge exists or every node runs a revision of
//     etcd-all-bundles that trusts it. The gates are observed once per leaf
//     policy, so every leaf of a signer sees the same result and a rotation
//     never splits across two etcd-all-certs writes;
//  4. etcd-all-bundles, rebuilt from the two bundles, and right after it
//     etcd-all-certs, written once from every node certificate.
//
// etcd-all-bundles and etcd-all-certs are both revisioned, so they are written
// back to back at the end of the pass: the revision controller copies them a
// few seconds after the first change, so a signer rotation whose leaves are
// reissued in the same pass lands in one revision. Writing etcd-all-bundles
// before the leaves would leave a window as long as the leaf writes, which
// is long enough under client-side throttling for an intermediate revision
// with only the new bundle. No leaf depends on etcd-all-bundles: their gates
// read its revisioned copies and their trust check reads the trust bundles.
//
// A missing Secret is unusable, so bootstrap, a missing etcd-all-bundles and a
// new node issue their certificates right away, without a special path.
func (c *EtcdCertSignerController) syncCertLifecycle(ctx context.Context, syncCtx factory.SyncContext, now time.Time) error {
	recorder := syncCtx.Recorder()
	l := c.lifecycle
	// syncLeaf sets the policy of every leaf below.
	set := tlshelpers.EtcdSpecs(l.lifetimes, l.keys, l.serverLeafPolicy)
	if c.disableCrossSigning {
		set.Signer.Template = certlifecycle.CATemplate{DisableCrossSigning: true}
		set.MetricsSigner.Template = certlifecycle.CATemplate{DisableCrossSigning: true}
	}

	var status syncStatus

	// 1. Signers.
	for _, signer := range []struct {
		spec   certlifecycle.Certificate
		metric string
	}{
		{spec: set.Signer, metric: "signer-ca"},
		{spec: set.MetricsSigner, metric: "metrics-signer-ca"},
	} {
		secret, out := c.syncCertificate(ctx, recorder, signer.spec, certlifecycle.ObserveGates(ctx, signer.spec.Policy.Gates), now)
		status.add(out)
		c.reportSignerExpiration(secret, signer.metric, now)
	}

	// 2. Trust bundles.
	serverBundle, out := c.syncTrustBundle(ctx, recorder, set.Bundle, now)
	status.add(out)
	metricsBundle, out := c.syncTrustBundle(ctx, recorder, set.MetricsBundle, now)
	status.add(out)

	// applyAllBundles writes etcd-all-bundles; it runs immediately before
	// etcd-all-certs (step 4), including when the pass stops early.
	applyAllBundles := func() {
		if serverBundle != nil && metricsBundle != nil {
			status.add(outcome{name: tlshelpers.EtcdAllBundlesConfigMapName, err: c.applyAllBundles(ctx, recorder, serverBundle, metricsBundle)})
		}
	}

	// 3. Leaves, after the trust bundles are written. A leaf issued by
	// etcd-signer waits on the server bundle, one issued by
	// etcd-metric-signer on the metrics bundle.
	serverLeaves := observePolicy(ctx, l.serverLeafPolicy)
	metricsLeaves := observePolicy(ctx, l.metricsLeafPolicy)
	for _, leaf := range []struct {
		spec   certlifecycle.Certificate
		policy observedPolicy
	}{
		{spec: set.Client, policy: serverLeaves},
		{spec: set.MetricsClient, policy: metricsLeaves},
	} {
		_, out := c.syncLeaf(ctx, recorder, leaf.spec, leaf.policy, now)
		status.add(out)
	}

	nodes, err := c.masterNodeLister.List(c.masterNodeSelector)
	if err != nil {
		status.add(outcome{name: "ControlPlaneNodes", err: fmt.Errorf("listing control-plane nodes: %w", err)})
		applyAllBundles()
		return c.finishCertLifecycle(ctx, syncCtx, now, &status)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })

	var nodeSecrets []*corev1.Secret
	var missing []string
	for _, node := range nodes {
		hostnames, hostnamesErr := tlshelpers.NodeHostnames(node)
		nc := tlshelpers.NodeCertificateSpecs(set, node.Name, hostnames, l.keys, l.serverLeafPolicy)

		for _, leaf := range []struct {
			spec   certlifecycle.Certificate
			policy observedPolicy
		}{
			{spec: nc.Peer, policy: serverLeaves},
			{spec: nc.Serving, policy: serverLeaves},
			{spec: nc.ServingMetrics, policy: metricsLeaves},
		} {
			var secret *corev1.Secret
			if hostnamesErr != nil {
				// Without hostnames the spec cannot be planned; keep the
				// current certificate.
				secret, out = c.blockedCertificate(leaf.spec, fmt.Errorf("hostnames are not available: %w", hostnamesErr))
			} else {
				secret, out = c.syncLeaf(ctx, recorder, leaf.spec, leaf.policy, now)
			}
			status.add(out)
			if secret == nil {
				missing = append(missing, leaf.spec.Secret.Name)
				continue
			}
			nodeSecrets = append(nodeSecrets, secret)
		}
	}

	// 4. etcd-all-bundles, then etcd-all-certs once. A partial aggregate would
	// roll out a revision missing certificates, so etcd-all-certs is written
	// only when every node certificate exists and nothing failed.
	// etcd-all-bundles is written either way: without a bridge, leaves wait
	// for a revision that trusts the new anchor, so it must still roll out.
	applyAllBundles()
	switch {
	case len(status.errors()) > 0:
		klog.Warningf("not writing %s: some certificates failed to sync", tlshelpers.EtcdAllCertsSecretName)
	case len(missing) > 0:
		status.add(outcome{name: tlshelpers.EtcdAllCertsSecretName, blocked: fmt.Errorf("not written: missing certificates %s", strings.Join(missing, ", "))})
	default:
		status.add(outcome{name: tlshelpers.EtcdAllCertsSecretName, err: c.applyAllCerts(ctx, recorder, nodeSecrets)})
	}

	return c.finishCertLifecycle(ctx, syncCtx, now, &status)
}

// finishCertLifecycle reports the condition, requeues for the earliest
// recheck and returns the sync errors.
func (c *EtcdCertSignerController) finishCertLifecycle(ctx context.Context, syncCtx factory.SyncContext, now time.Time, status *syncStatus) error {
	if at := status.recheckAt(); !at.IsZero() {
		syncCtx.Queue().AddAfter(syncCtx.QueueKey(), at.Sub(now))
	}
	errs := status.errors()
	if _, _, err := v1helpers.UpdateStatus(ctx, c.operatorClient, v1helpers.UpdateConditionFn(status.condition())); err != nil {
		errs = append(errs, fmt.Errorf("updating status: %w", err))
	}
	return errors.Join(errs...)
}

// observedPolicy is a leaf policy with its gates observed once for the sync.
type observedPolicy struct {
	policy certlifecycle.Policy
	gates  []certlifecycle.ObservedGate
}

func observePolicy(ctx context.Context, policy certlifecycle.Policy) observedPolicy {
	return observedPolicy{policy: policy, gates: certlifecycle.ObserveGates(ctx, policy.Gates)}
}

// syncLeaf syncs spec under policy. The policy replaces spec's own, so the
// policy planned against and the gates observed for it always match.
func (c *EtcdCertSignerController) syncLeaf(ctx context.Context, recorder events.Recorder, spec certlifecycle.Certificate, policy observedPolicy, now time.Time) (*corev1.Secret, outcome) {
	spec.Policy = policy.policy
	return c.syncCertificate(ctx, recorder, spec, policy.gates, now)
}

// syncCertificate observes, plans and applies one certificate. gates are the
// observed spec.Policy.Gates. It returns the Secret as it is after the sync
// (nil when it does not exist) and the outcome.
func (c *EtcdCertSignerController) syncCertificate(ctx context.Context, recorder events.Recorder, spec certlifecycle.Certificate, gates []certlifecycle.ObservedGate, now time.Time) (*corev1.Secret, outcome) {
	out := outcome{name: spec.Name}
	obs, err := c.observeCertificate(spec)
	if err != nil {
		out.err = err
		return obs.Secret, out
	}
	obs.Gates = gates
	plan := certlifecycle.PlanCertificate(spec, obs, now)

	switch plan.Action {
	case certlifecycle.ActionBlocked:
		out.blocked = plan.Problem
		return obs.Secret, out

	case certlifecycle.ActionIssue:
		in, err := certlifecycle.IssueInputFor(spec, obs, plan)
		if err != nil {
			out.err = fmt.Errorf("issuing certificate %s: %w", secretName(spec), err)
			return obs.Secret, out
		}
		issued, err := certlifecycle.Issue(spec, in, now)
		if err != nil {
			out.err = fmt.Errorf("issuing certificate %s: %w", secretName(spec), err)
			return obs.Secret, out
		}
		desired := desiredSecret(spec, obs.Secret)
		desired.Data[corev1.TLSCertKey] = issued.CertPEM
		desired.Data[corev1.TLSPrivateKeyKey] = issued.KeyPEM
		labels, annos := certlifecycle.CertificateMetadata(spec, issued.Certs[0])
		merge(&desired.Labels, labels)
		merge(&desired.Annotations, annos)
		written, err := c.writeSecret(ctx, obs.Secret, desired)
		if err != nil {
			out.err = err
			return obs.Secret, out
		}
		recorder.Eventf("CertificateIssued", "Issued certificate %s: %s", secretName(spec), strings.Join(plan.Reasons, "; "))
		if len(issued.SkippedBridges) > 0 {
			recorder.Warningf("CrossSigningSkipped", "Reissued CA %s without some cross-signing bridges (%s); clients that trust only an older CA may not validate certificates it issues",
				secretName(spec), strings.Join(issued.SkippedBridges, "; "))
		}
		return written, out

	case certlifecycle.ActionWait:
		out.waiting = joinWaiting(plan.Waiting)
		out.recheckAt = plan.RecheckAt

	case certlifecycle.ActionKeep:
		// Renew when a timed trigger fires rather than on the next resync.
		out.recheckAt = plan.RecheckAt
	}

	// Keep and Wait keep the certificate; its metadata stays current.
	secret, err := c.reconcileSecretMetadata(ctx, spec, obs.Secret)
	if err != nil {
		out.err = err
		return obs.Secret, out
	}
	return secret, out
}

// blockedCertificate reports spec as blocked by problem and returns its
// current Secret.
func (c *EtcdCertSignerController) blockedCertificate(spec certlifecycle.Certificate, problem error) (*corev1.Secret, outcome) {
	out := outcome{name: spec.Name, blocked: problem}
	secret, err := getOptional(c.secretLister.Secrets(spec.Secret.Namespace).Get, spec.Secret.Name)
	if err != nil {
		out.err = err
	}
	return secret, out
}

// observeCertificate reads what PlanCertificate needs, except the gates,
// through the client-backed listers.
func (c *EtcdCertSignerController) observeCertificate(spec certlifecycle.Certificate) (certlifecycle.ObservedCertificate, error) {
	var obs certlifecycle.ObservedCertificate
	var err error
	if obs.Secret, err = getOptional(c.secretLister.Secrets(spec.Secret.Namespace).Get, spec.Secret.Name); err != nil {
		return obs, err
	}
	if refs, issued := spec.IssuerRefs(); issued {
		if obs.IssuerSecret, err = getOptional(c.secretLister.Secrets(refs.Secret.Namespace).Get, refs.Secret.Name); err != nil {
			return obs, err
		}
		if obs.TrustedVia, err = getOptional(c.lifecycle.configMaps.ConfigMaps(refs.TrustedVia.Namespace).Get, refs.TrustedVia.Name); err != nil {
			return obs, err
		}
	}
	gen, keyErr := spec.Keys.Resolve(spec.CertificateType())
	obs.Keys = certlifecycle.KeyResolution{Generator: gen, Err: keyErr}
	obs.Hostnames = observeHostnames(spec.Template)
	return obs, nil
}

// observeHostnames reads the hostname source of a serving or peer template
// once. Other templates have no hostnames.
func observeHostnames(t certlifecycle.Template) certlifecycle.HostnameResolution {
	var src certlifecycle.HostnameSource
	switch t := t.(type) {
	case certlifecycle.ServingTemplate:
		src = t.Hostnames
	case certlifecycle.PeerTemplate:
		src = t.Hostnames
	default:
		return certlifecycle.HostnameResolution{}
	}
	if src.Get == nil {
		// Validate rejects this; report it rather than panic.
		return certlifecycle.HostnameResolution{Err: errors.New("the hostname source has no Get function")}
	}
	names, err := src.Get()
	return certlifecycle.HostnameResolution{Names: names, Err: err}
}

// syncTrustBundle plans and applies one trust bundle. It returns the
// ConfigMap as it is after the sync (nil when it does not exist or no safe
// bundle could be computed) and the outcome.
func (c *EtcdCertSignerController) syncTrustBundle(ctx context.Context, recorder events.Recorder, spec certlifecycle.TrustBundle, now time.Time) (*corev1.ConfigMap, outcome) {
	out := outcome{name: spec.Name}
	obs := certlifecycle.ObservedTrustBundle{Sources: map[certlifecycle.ObjectRef]*corev1.Secret{}}
	var err error
	if obs.ConfigMap, err = getOptional(c.lifecycle.configMaps.ConfigMaps(spec.ConfigMap.Namespace).Get, spec.ConfigMap.Name); err != nil {
		out.err = err
		return nil, out
	}
	for _, src := range spec.Trusts {
		secret, err := getOptional(c.secretLister.Secrets(src.Secret.Namespace).Get, src.Secret.Name)
		if err != nil {
			out.err = err
			return nil, out
		}
		obs.Sources[src.Secret] = secret
	}

	plan := certlifecycle.PlanTrustBundle(spec, obs, now)
	switch plan.Action {
	case certlifecycle.BundleBlocked:
		out.blocked = plan.Problem
		return nil, out

	case certlifecycle.BundleWrite:
		desired := desiredConfigMap(spec, obs.ConfigMap)
		desired.Data[certlifecycle.BundleDataKey] = plan.Data
		labels, annos := certlifecycle.TrustBundleMetadata(spec)
		merge(&desired.Labels, labels)
		merge(&desired.Annotations, annos)
		written, err := c.writeConfigMap(ctx, obs.ConfigMap, desired)
		if err != nil {
			out.err = err
			return nil, out
		}
		recorder.Eventf("TrustBundleUpdated", "Updated trust bundle %s/%s: added [%s], removed [%s]",
			spec.ConfigMap.Namespace, spec.ConfigMap.Name, commonNames(plan.Added), commonNames(plan.Removed))
		if plan.Discarded > 0 {
			recorder.Warningf("TrustBundleDiscardedData", "Discarded %d PEM blocks of trust bundle %s/%s that are not certificates or do not parse",
				plan.Discarded, spec.ConfigMap.Namespace, spec.ConfigMap.Name)
		}
		return written, out

	default: // BundleKeep
		desired := desiredConfigMap(spec, obs.ConfigMap)
		labels, annos := certlifecycle.TrustBundleMetadata(spec)
		changed := merge(&desired.Labels, labels)
		changed = merge(&desired.Annotations, annos) || changed
		if !changed {
			return obs.ConfigMap, out
		}
		written, err := c.writeConfigMap(ctx, obs.ConfigMap, desired)
		if err != nil {
			out.err = err
			return obs.ConfigMap, out
		}
		return written, out
	}
}

// applyAllBundles writes etcd-all-bundles from the two trust bundles, as the
// legacy sync does but without the rollout revision annotation: the leaf
// gates read the revisioned copies instead.
func (c *EtcdCertSignerController) applyAllBundles(ctx context.Context, recorder events.Recorder, server, metrics *corev1.ConfigMap) error {
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: operatorclient.TargetNamespace,
			Name:      tlshelpers.EtcdAllBundlesConfigMapName,
			Annotations: map[string]string{
				apiannotations.OpenShiftComponent: "Etcd",
			},
		},
		Data: map[string]string{
			serverCABundleKey:  server.Data[certlifecycle.BundleDataKey],
			metricsCABundleKey: metrics.Data[certlifecycle.BundleDataKey],
		},
	}
	if _, _, err := resourceapply.ApplyConfigMap(ctx, c.configMapClient, recorder, configMap); err != nil {
		return fmt.Errorf("could not apply bundle configmap: %w", err)
	}
	return nil
}

// applyAllCerts writes etcd-all-certs from every node certificate, so a
// rotation causes at most one static pod rollout.
func (c *EtcdCertSignerController) applyAllCerts(ctx context.Context, recorder events.Recorder, nodeSecrets []*corev1.Secret) error {
	allCerts := map[string][]byte{}
	for _, s := range nodeSecrets {
		allCerts = addCertSecretToMap(allCerts, s)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: operatorclient.TargetNamespace,
			Name:      tlshelpers.EtcdAllCertsSecretName,
			Annotations: map[string]string{
				apiannotations.OpenShiftComponent: "Etcd",
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: allCerts,
	}
	if _, _, err := resourceapply.ApplySecret(ctx, c.secretClient, recorder, secret); err != nil {
		return fmt.Errorf("could not apply %s: %w", tlshelpers.EtcdAllCertsSecretName, err)
	}
	return nil
}

func (c *EtcdCertSignerController) reportSignerExpiration(secret *corev1.Secret, name string, now time.Time) {
	if secret == nil {
		return
	}
	chain, err := certlifecycle.ParseChain(secret.Data[corev1.TLSCertKey])
	if err != nil {
		return
	}
	c.signerExpirationGauge.WithLabelValues(name).Set(chain[0].NotAfter.Sub(now).Hours() / 24)
}

// reconcileSecretMetadata keeps the ownership metadata of an unchanged
// certificate current and fixes the Secret type. It writes only when
// something differs. Every etcd policy reconciles metadata.
func (c *EtcdCertSignerController) reconcileSecretMetadata(ctx context.Context, spec certlifecycle.Certificate, existing *corev1.Secret) (*corev1.Secret, error) {
	if existing == nil {
		return nil, nil
	}
	chain, err := certlifecycle.ParseChain(existing.Data[corev1.TLSCertKey])
	if err != nil {
		// The planner keeps only parsable certificates; nothing to describe.
		return existing, nil
	}
	desired := desiredSecret(spec, existing)
	labels, annos := certlifecycle.CertificateMetadata(spec, chain[0])
	changed := merge(&desired.Labels, labels)
	changed = merge(&desired.Annotations, annos) || changed
	if !changed && existing.Type == corev1.SecretTypeTLS {
		return existing, nil
	}
	return c.writeSecret(ctx, existing, desired)
}

// writeSecret applies desired: Create when existing is nil, Update otherwise,
// and delete-then-create when existing's type is not kubernetes.io/tls
// (Secret type is immutable).
func (c *EtcdCertSignerController) writeSecret(ctx context.Context, existing, desired *corev1.Secret) (*corev1.Secret, error) {
	client := c.secretClient.Secrets(desired.Namespace)
	var written *corev1.Secret
	var err error
	switch {
	case existing == nil:
		written, err = client.Create(ctx, desired, metav1.CreateOptions{})
	case existing.Type != corev1.SecretTypeTLS:
		uid := existing.UID
		err = client.Delete(ctx, existing.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if err == nil || apierrors.IsNotFound(err) {
			written, err = client.Create(ctx, secretForCreate(desired), metav1.CreateOptions{})
		}
	default:
		written, err = client.Update(ctx, desired, metav1.UpdateOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("writing secret %s/%s: %w", desired.Namespace, desired.Name, err)
	}
	return written, nil
}

// writeConfigMap applies desired: Create when existing is nil, Update
// otherwise.
func (c *EtcdCertSignerController) writeConfigMap(ctx context.Context, existing, desired *corev1.ConfigMap) (*corev1.ConfigMap, error) {
	client := c.configMapClient.ConfigMaps(desired.Namespace)
	var written *corev1.ConfigMap
	var err error
	if existing == nil {
		written, err = client.Create(ctx, desired, metav1.CreateOptions{})
	} else {
		written, err = client.Update(ctx, desired, metav1.UpdateOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("writing configmap %s/%s: %w", desired.Namespace, desired.Name, err)
	}
	return written, nil
}

// desiredSecret returns the Secret to write: a copy of existing, or a new
// Secret, with type kubernetes.io/tls and non-nil Data.
func desiredSecret(spec certlifecycle.Certificate, existing *corev1.Secret) *corev1.Secret {
	var s *corev1.Secret
	if existing != nil {
		s = existing.DeepCopy()
	} else {
		s = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: spec.Secret.Namespace, Name: spec.Secret.Name}}
	}
	s.Type = corev1.SecretTypeTLS
	if s.Data == nil {
		s.Data = map[string][]byte{}
	}
	return s
}

// desiredConfigMap returns the ConfigMap to write: a copy of existing, or a
// new ConfigMap, with non-nil Data.
func desiredConfigMap(spec certlifecycle.TrustBundle, existing *corev1.ConfigMap) *corev1.ConfigMap {
	var cm *corev1.ConfigMap
	if existing != nil {
		cm = existing.DeepCopy()
	} else {
		cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: spec.ConfigMap.Namespace, Name: spec.ConfigMap.Name}}
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	return cm
}

// secretForCreate strips the server-assigned fields of s so it can be
// created.
func secretForCreate(s *corev1.Secret) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       s.Namespace,
			Name:            s.Name,
			Labels:          s.Labels,
			Annotations:     s.Annotations,
			OwnerReferences: s.OwnerReferences,
		},
		Type: s.Type,
		Data: s.Data,
	}
}

// merge sets every key of want in *dst and reports whether anything changed.
// Keys of *dst absent from want are kept.
func merge(dst *map[string]string, want map[string]string) bool {
	changed := false
	for k, v := range want {
		if cur, ok := (*dst)[k]; ok && cur == v {
			continue
		}
		if *dst == nil {
			*dst = map[string]string{}
		}
		(*dst)[k] = v
		changed = true
	}
	return changed
}

// getOptional reads name from a lister, returning nil when it doesn't exist.
func getOptional[T any](get func(string) (*T, error), name string) (*T, error) {
	obj, err := get(name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return obj, nil
}

func secretName(spec certlifecycle.Certificate) string {
	return spec.Secret.Namespace + "/" + spec.Secret.Name
}

func joinWaiting(waiting []certlifecycle.GateResult) string {
	parts := make([]string, 0, len(waiting))
	for _, w := range waiting {
		parts = append(parts, w.Gate+": "+w.Reason)
	}
	return strings.Join(parts, "; ")
}

// commonNames joins the subject common names of certs.
func commonNames(certs []*x509.Certificate) string {
	names := make([]string, 0, len(certs))
	for _, c := range certs {
		names = append(names, fmt.Sprintf("%q", c.Subject.CommonName))
	}
	return strings.Join(names, ", ")
}
