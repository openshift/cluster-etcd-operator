package render

import (
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"
	"github.com/openshift/cluster-etcd-operator/pkg/operator/etcdcertsigner"
	u "github.com/openshift/cluster-etcd-operator/pkg/testutils"
	"github.com/openshift/cluster-etcd-operator/pkg/tlshelpers"
	"github.com/openshift/library-go/pkg/pki"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func certTestGates(configurablePKI bool) (sets.Set[configv1.FeatureGateName], sets.Set[configv1.FeatureGateName], pki.PKIProfileProvider) {
	enabled, disabled := sets.Set[configv1.FeatureGateName]{}, sets.Set[configv1.FeatureGateName]{}
	disabled.Insert(features.FeatureShortCertRotation)
	if !configurablePKI {
		disabled.Insert(features.FeatureGateConfigurablePKI)
		return enabled, disabled, nil
	}
	enabled.Insert(features.FeatureGateConfigurablePKI)
	profile := pki.DefaultPKIProfile()
	return enabled, disabled, pki.NewStaticPKIProfileProvider(&profile)
}

func TestCertSingleNode(t *testing.T) {
	testCases := []struct {
		name            string
		configurablePKI bool
		// legacyRolloutAnnotation is true when etcd-all-bundles carries the
		// annotation only the legacy signer sync writes, which tells the two paths apart.
		legacyRolloutAnnotation bool
	}{
		{
			name:                    "ConfigurablePKI disabled",
			configurablePKI:         false,
			legacyRolloutAnnotation: true,
		},
		{
			name:                    "ConfigurablePKI enabled",
			configurablePKI:         true,
			legacyRolloutAnnotation: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			enabled, disabled, provider := certTestGates(tc.configurablePKI)
			node := u.FakeNode("cp-1", u.WithMasterLabel(), u.WithNodeInternalIP("192.168.2.1"))
			secrets, bundles, err := createCertSecrets([]*corev1.Node{node}, enabled, disabled, provider)
			require.NoError(t, err)

			require.Equal(t, 8, len(secrets))
			require.Equal(t, 3, len(bundles))

			assertRolloutAnnotation(t, bundles, tc.legacyRolloutAnnotation)
			u.AssertCertificateCorrectness(t, secrets)
			u.AssertBundleCorrectness(t, secrets, bundles)
			u.AssertNodeSpecificCertificates(t, node, secrets)
		})
	}
}

func TestCertsMultiNode(t *testing.T) {
	testCases := []struct {
		name            string
		configurablePKI bool
		// legacyRolloutAnnotation is true when etcd-all-bundles carries the
		// annotation only the legacy signer sync writes, which tells the two paths apart.
		legacyRolloutAnnotation bool
	}{
		{
			name:                    "ConfigurablePKI disabled",
			configurablePKI:         false,
			legacyRolloutAnnotation: true,
		},
		{
			name:                    "ConfigurablePKI enabled",
			configurablePKI:         true,
			legacyRolloutAnnotation: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			enabled, disabled, provider := certTestGates(tc.configurablePKI)
			nodes := []*corev1.Node{
				u.FakeNode("cp-1", u.WithMasterLabel(), u.WithNodeInternalIP("192.168.2.1")),
				u.FakeNode("cp-2", u.WithMasterLabel(), u.WithNodeInternalIP("192.168.2.2")),
				u.FakeNode("cp-3", u.WithMasterLabel(), u.WithNodeInternalIP("192.168.2.3")),
			}
			secrets, bundles, err := createCertSecrets(nodes, enabled, disabled, provider)
			require.NoError(t, err)

			require.Equal(t, 14, len(secrets))
			require.Equal(t, 3, len(bundles))

			assertRolloutAnnotation(t, bundles, tc.legacyRolloutAnnotation)
			u.AssertCertificateCorrectness(t, secrets)
			u.AssertBundleCorrectness(t, secrets, bundles)
			for _, node := range nodes {
				u.AssertNodeSpecificCertificates(t, node, secrets)
			}
		})
	}
}

func assertRolloutAnnotation(t *testing.T, bundles []corev1.ConfigMap, want bool) {
	t.Helper()
	for _, b := range bundles {
		if b.Name != tlshelpers.EtcdAllBundlesConfigMapName {
			continue
		}
		_, has := b.Annotations[etcdcertsigner.BundleRolloutRevisionAnnotation]
		require.Equal(t, want, has, "legacy rollout annotation on %s", b.Name)
		return
	}
	t.Fatalf("%s not found", tlshelpers.EtcdAllBundlesConfigMapName)
}
