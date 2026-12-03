package etcdcertsigner

import (
	"crypto/rsa"
	"errors"
	"reflect"
	"testing"

	configv1alpha1 "github.com/openshift/api/config/v1alpha1"
	"github.com/openshift/library-go/pkg/pki"
)

// errorProvider fails to read the PKI profile.
type errorProvider struct {
	err error
}

func (p errorProvider) PKIProfile() (*configv1alpha1.PKIProfile, error) {
	return nil, p.err
}

// legacyRSAProfile is the profile an Unmanaged PKI resolves to.
func legacyRSAProfile() *configv1alpha1.PKIProfile {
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

func TestUnmanagedAsLegacyProvider(t *testing.T) {
	readErr := errors.New("failed to get PKI resource \"cluster\"")
	defaultProfile := pki.DefaultPKIProfile()

	testCases := []struct {
		name        string
		inner       pki.PKIProfileProvider
		wantProfile *configv1alpha1.PKIProfile
		wantErr     error
	}{
		{
			name:        "unmanaged resolves to today's RSA 2048 keys",
			inner:       pki.NewStaticPKIProfileProvider(nil),
			wantProfile: legacyRSAProfile(),
		},
		{
			name:        "a concrete profile passes through",
			inner:       pki.NewStaticPKIProfileProvider(&defaultProfile),
			wantProfile: &defaultProfile,
		},
		{
			name:    "an error passes through",
			inner:   errorProvider{err: readErr},
			wantErr: readErr,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := unmanagedAsLegacyProvider{inner: tc.inner}.PKIProfile()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
			if !reflect.DeepEqual(got, tc.wantProfile) {
				t.Errorf("expected profile %+v, got %+v", tc.wantProfile, got)
			}
		})
	}
}

// TestUnmanagedAsLegacyProviderResolvesRSA2048 checks every certificate type
// resolves to RSA 2048, the keys etcd generates without a profile.
func TestUnmanagedAsLegacyProviderResolvesRSA2048(t *testing.T) {
	provider := unmanagedAsLegacyProvider{inner: pki.NewStaticPKIProfileProvider(nil)}
	testCases := []struct {
		name     string
		certType pki.CertificateType
	}{
		{
			name:     "signer",
			certType: pki.CertificateTypeSigner,
		},
		{
			name:     "serving",
			certType: pki.CertificateTypeServing,
		},
		{
			name:     "client",
			certType: pki.CertificateTypeClient,
		},
		{
			name:     "peer",
			certType: pki.CertificateTypePeer,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := pki.ResolveCertificateConfig(provider, tc.certType, "test")
			if err != nil {
				t.Fatal(err)
			}
			if cfg == nil {
				t.Fatal("expected a concrete certificate config")
			}
			pub, _, err := cfg.Key.GenerateKeyPair()
			if err != nil {
				t.Fatal(err)
			}
			rsaPub, ok := pub.(*rsa.PublicKey)
			if !ok || rsaPub.N.BitLen() != 2048 {
				t.Errorf("expected an RSA 2048 key, got %T", pub)
			}
		})
	}
}
