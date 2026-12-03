// Package trustgates provides certlifecycle gates backed by static pod
// operand evidence.
package trustgates

import (
	"context"
	"crypto/x509"
	"fmt"
	"sort"
	"strings"

	corev1informers "k8s.io/client-go/informers/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/util/cert"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
)

// RevisionedBundle names a bundle ConfigMap that the revision controller
// copies per revision as <Name>-<revision>.
type RevisionedBundle struct {
	// Namespace is the operand namespace holding the revision copies.
	Namespace string
	// Name is the base name listed in the operator's RevisionConfigMaps.
	Name string
	// Key is the data key holding the PEM bundle. Empty means
	// "ca-bundle.crt".
	Key string
}

type nodeBundle struct {
	revision int32
	// certs is nil when the node has no installed revision yet.
	certs []*x509.Certificate
}

// RevisionRolledOut is open when every node's current static pod revision has
// a copy of the bundle that contains the trust anchor. It covers revisioned
// bundles only. It is closed while no node has reported a status.
func RevisionRolledOut(operator v1helpers.StaticPodOperatorClient, configMaps corev1informers.ConfigMapInformer, bundle RevisionedBundle) certlifecycle.Gate {
	if bundle.Key == "" {
		bundle.Key = certlifecycle.BundleDataKey
	}
	lister := configMaps.Lister().ConfigMaps(bundle.Namespace)
	return certlifecycle.NewGate("RevisionRolledOut("+bundle.Name+")",
		[]factory.Informer{operator.Informer(), configMaps.Informer()},
		func(ctx context.Context) (map[string]nodeBundle, error) {
			return observeRevisionedBundles(operator, lister, bundle)
		},
		func(perNode map[string]nodeBundle, in certlifecycle.GateContext) certlifecycle.GateResult {
			return evaluateRolledOut(perNode, bundle, in)
		},
	)
}

func observeRevisionedBundles(operator v1helpers.StaticPodOperatorClient, lister corev1listers.ConfigMapNamespaceLister, bundle RevisionedBundle) (map[string]nodeBundle, error) {
	_, status, _, err := operator.GetStaticPodOperatorState()
	if err != nil {
		return nil, err
	}
	perNode := map[string]nodeBundle{}
	for _, ns := range status.NodeStatuses {
		if ns.CurrentRevision == 0 {
			perNode[ns.NodeName] = nodeBundle{}
			continue
		}
		name := fmt.Sprintf("%s-%d", bundle.Name, ns.CurrentRevision) // revisioncontroller naming
		cm, err := lister.Get(name)
		if err != nil {
			return nil, fmt.Errorf("node %s revision %d: %w", ns.NodeName, ns.CurrentRevision, err)
		}
		certs, err := cert.ParseCertsPEM([]byte(cm.Data[bundle.Key]))
		if err != nil {
			return nil, fmt.Errorf("configmap %s/%s key %q: %w", bundle.Namespace, name, bundle.Key, err)
		}
		perNode[ns.NodeName] = nodeBundle{revision: ns.CurrentRevision, certs: certs}
	}
	return perNode, nil
}

func evaluateRolledOut(perNode map[string]nodeBundle, bundle RevisionedBundle, in certlifecycle.GateContext) certlifecycle.GateResult {
	var r certlifecycle.GateResult
	if in.Anchor == nil {
		r.Reason = "no trust anchor"
		return r
	}
	if len(perNode) == 0 {
		// No evidence that any node trusts the anchor.
		r.Reason = "no nodes reported"
		return r
	}
	var behind []string
	for node, nb := range perNode {
		if nb.certs == nil || !certlifecycle.InBundle(in.Anchor, nb.certs) {
			behind = append(behind, fmt.Sprintf("%s (revision %d)", node, nb.revision))
		}
	}
	if len(behind) > 0 {
		sort.Strings(behind)
		r.Reason = fmt.Sprintf("not yet running a revision whose %s trusts %q: %s", bundle.Name, in.Anchor.Subject.CommonName, strings.Join(behind, ", "))
		return r // a revision rollout changes the operator status, which requeues us
	}
	r.Open = true
	r.Reason = fmt.Sprintf("every node's current revision of %s trusts the anchor", bundle.Name)
	return r
}
