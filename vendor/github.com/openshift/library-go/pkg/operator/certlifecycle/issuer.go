package certlifecycle

import (
	"github.com/openshift/library-go/pkg/pki"
)

// Issuer signs a Certificate. It is sealed: use SelfSigned or IssuedBy.
type Issuer interface {
	isIssuer()
}

type selfSigned struct{}

func (selfSigned) isIssuer() {}

type issuedBy struct {
	// secret is the issuer's Secret.
	secret ObjectRef
	// issuerType is the issuer template's certificate type, or empty when the
	// issuer has no template.
	issuerType pki.CertificateType
	// trustedVia is the ConfigMap consumers use to trust the issuer.
	trustedVia ObjectRef
	// spec is a copy of the issuer's spec. It is a pointer so issuedBy stays
	// comparable.
	spec *Certificate
}

func (issuedBy) isIssuer() {}

// SelfSigned produces a root. It is only valid with CATemplate.
func SelfSigned() Issuer {
	return selfSigned{}
}

// IssuedBy signs with the current certificate in issuer's Secret. issuer must
// have a CATemplate. trustedVia names the bundle consumers use to trust the
// chain.
func IssuedBy(issuer Certificate, trustedVia TrustBundle) Issuer {
	ib := issuedBy{
		secret:     issuer.Secret,
		trustedVia: trustedVia.ConfigMap,
		spec:       &issuer,
	}
	if issuer.Template != nil {
		ib.issuerType = issuer.Template.certificateType()
	}
	return ib
}
