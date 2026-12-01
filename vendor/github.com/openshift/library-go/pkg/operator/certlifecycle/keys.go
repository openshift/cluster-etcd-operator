package certlifecycle

import (
	gocrypto "crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"errors"
	"fmt"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/pki"
)

// KeySource resolves the key parameters for a certificate from a PKI profile.
type KeySource interface {
	// Inputs are the resources the key parameters are derived from.
	Inputs() []factory.Informer
	// Resolve returns the key pair generator for a certificate type.
	Resolve(t pki.CertificateType) (crypto.KeyPairGenerator, error)
}

// KeyResolution is what a controller observes from a KeySource and passes to
// the planner.
type KeyResolution struct {
	Generator crypto.KeyPairGenerator
	Err       error
}

type profileKeys struct {
	provider    pki.PKIProfileProvider
	profileName string
	inputs      []factory.Informer
}

// ProfileKeys returns a KeySource that resolves key parameters from the PKI
// profile returned by p. inputs are the informers the provider reads, for
// example the PKI informer.
func ProfileKeys(p pki.PKIProfileProvider, profileName string, inputs ...factory.Informer) KeySource {
	return &profileKeys{provider: p, profileName: profileName, inputs: inputs}
}

func (k *profileKeys) Inputs() []factory.Informer { return k.inputs }

func (k *profileKeys) Resolve(t pki.CertificateType) (crypto.KeyPairGenerator, error) {
	cfg, err := pki.ResolveCertificateConfig(k.provider, t, k.profileName)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("PKI profile resolved to unmanaged; the provider must return a concrete profile")
	}
	return cfg.Key, nil
}

// MatchingKeys returns a generator with the key parameters of an existing
// public key: RSA with the same modulus size, or ECDSA on the same curve.
// Other key types are an error.
func MatchingKeys(pub gocrypto.PublicKey) (crypto.KeyPairGenerator, error) {
	switch k := pub.(type) {
	case *rsa.PublicKey:
		if k == nil || k.N == nil {
			return nil, errors.New("RSA public key is nil")
		}
		return crypto.RSAKeyPairGenerator{Bits: k.N.BitLen()}, nil
	case *ecdsa.PublicKey:
		if k == nil {
			return nil, errors.New("ECDSA public key is nil")
		}
		switch k.Curve {
		case elliptic.P256():
			return crypto.ECDSAKeyPairGenerator{Curve: crypto.P256}, nil
		case elliptic.P384():
			return crypto.ECDSAKeyPairGenerator{Curve: crypto.P384}, nil
		case elliptic.P521():
			return crypto.ECDSAKeyPairGenerator{Curve: crypto.P521}, nil
		}
		return nil, fmt.Errorf("unsupported ECDSA curve %s", k.Curve.Params().Name)
	}
	return nil, fmt.Errorf("unsupported public key type %T", pub)
}
