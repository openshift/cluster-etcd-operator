package etcdcertsigner

import (
	configv1alpha1 "github.com/openshift/api/config/v1alpha1"

	"github.com/openshift/library-go/pkg/pki"
)

// unmanagedAsLegacyProvider resolves an Unmanaged PKI profile (a nil profile
// with no error) to legacyKeysProfile, the keys the legacy etcd certificate
// sync generates without a profile. certlifecycle.ProfileKeys treats a nil
// profile as an error, which would block creating a missing or deleted
// Secret; with this adapter Unmanaged keeps today's behavior, including
// regenerating a deleted Secret. Errors and concrete profiles pass through
// unchanged, so a missing or unreadable PKI resource still blocks new keys by
// design.
//
// Because Unmanaged resolves to concrete RSA 2048 keys, switching the PKI
// resource from Custom to Unmanaged makes the KeyDrift trigger fire on every
// certificate whose key is not RSA 2048, so those certificates are rotated
// right away: the signers at once, the leaves as soon as their gates open.
// The legacy sync instead keeps such a key until the certificate's natural
// rotation and only then generates an RSA 2048 key.
//
// It is a copy of the cluster-kube-apiserver-operator adapter and exists until
// library-go's pkg/pki maps Unmanaged to a concrete profile.
type unmanagedAsLegacyProvider struct {
	inner pki.PKIProfileProvider
}

var _ pki.PKIProfileProvider = unmanagedAsLegacyProvider{}

func (p unmanagedAsLegacyProvider) PKIProfile() (*configv1alpha1.PKIProfile, error) {
	profile, err := p.inner.PKIProfile()
	if err != nil || profile != nil {
		return profile, err
	}
	return legacyKeysProfile(), nil
}

// legacyKeysProfile resolves every certificate type, peer included (the
// stronger of serving and client), to RSA 2048, the key size etcd uses
// without a PKI profile.
func legacyKeysProfile() *configv1alpha1.PKIProfile {
	rsa2048 := configv1alpha1.KeyConfig{
		Algorithm: configv1alpha1.KeyAlgorithmRSA,
		RSA:       configv1alpha1.RSAKeyConfig{KeySize: 2048},
	}
	return &configv1alpha1.PKIProfile{
		Defaults:            configv1alpha1.DefaultCertificateConfig{Key: rsa2048},
		SignerCertificates:  configv1alpha1.CertificateConfig{Key: rsa2048},
		ServingCertificates: configv1alpha1.CertificateConfig{Key: rsa2048},
		ClientCertificates:  configv1alpha1.CertificateConfig{Key: rsa2048},
	}
}
