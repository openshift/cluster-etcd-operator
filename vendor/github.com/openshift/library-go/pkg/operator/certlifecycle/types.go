package certlifecycle

import (
	"time"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/pki"
)

// ObjectRef names a namespaced object.
type ObjectRef struct {
	Namespace string
	Name      string
}

// Ref returns an ObjectRef for namespace/name.
func Ref(namespace, name string) ObjectRef {
	return ObjectRef{Namespace: namespace, Name: name}
}

// Lifetime controls how long issued certificates live and when they are due
// for routine renewal.
type Lifetime struct {
	// Validity is the requested lifetime of each issued certificate.
	Validity time.Duration
	// RenewAfter is the certificate age at which routine renewal is due.
	// It must be less than Validity.
	RenewAfter time.Duration
}

// Ownership describes who owns a managed object. It is written to the object
// as annotations.
type Ownership struct {
	Component                        string
	Description                      string
	TestName                         string
	AutoRegenerateAfterOfflineExpiry string
}

// Certificate describes one certificate stored in a Secret and the controller
// that keeps it current.
type Certificate struct {
	// Name is the logical identity of the controller: the controller is
	// <Name>Certificate and writes the <Name>CertificateDegraded condition.
	Name string
	// Secret is the owned Secret.
	Secret ObjectRef
	// Template is the kind of certificate to issue.
	Template Template
	// Issuer is SelfSigned() or IssuedBy(...).
	Issuer Issuer
	// Lifetime is the validity and renewal age of issued certificates.
	Lifetime Lifetime
	// Keys resolves key parameters from a PKI profile.
	Keys KeySource
	// Policy decides why a certificate is reissued and when it is safe to.
	Policy Policy
	// Ownership is written to the Secret as annotations.
	Ownership Ownership
}

// IssuerRefs are the objects a certificate issued by another certificate
// reads: the issuer's Secret and the bundle consumers use to trust it.
type IssuerRefs struct {
	Secret     ObjectRef
	TrustedVia ObjectRef
}

// IssuerRefs returns the issuer's Secret and trust bundle ConfigMap. It
// returns false when the certificate is self-signed or has no issuer.
func (c Certificate) IssuerRefs() (IssuerRefs, bool) {
	ib, ok := c.Issuer.(issuedBy)
	if !ok {
		return IssuerRefs{}, false
	}
	return IssuerRefs{Secret: ib.secret, TrustedVia: ib.trustedVia}, true
}

// IssuerSpec returns the spec of the certificate's issuer, as passed to
// IssuedBy. It returns false when the certificate is self-signed or has no
// issuer.
func (c Certificate) IssuerSpec() (Certificate, bool) {
	ib, ok := c.Issuer.(issuedBy)
	if !ok || ib.spec == nil {
		return Certificate{}, false
	}
	return *ib.spec, true
}

// TemplateInputs returns the extra resources the certificate's template is
// derived from (the hostname source's informers for serving and peer
// templates). It returns nil for other templates.
func (c Certificate) TemplateInputs() []factory.Informer {
	if c.Template == nil {
		return nil
	}
	return c.Template.inputs()
}

// CertificateType returns the PKI certificate type of the certificate's
// template, used to resolve its key parameters. It returns "" when the
// certificate has no template.
func (c Certificate) CertificateType() pki.CertificateType {
	if c.Template == nil {
		return ""
	}
	return c.Template.certificateType()
}

// BundleMode selects how a trust bundle controller behaves.
type BundleMode int

const (
	// RoutineBundle is the default mode.
	RoutineBundle BundleMode = iota
	// RecoveryBundle is the mode used by recovery controllers. It never
	// removes certificates, not even expired ones, and never changes the
	// metadata of an existing ConfigMap; a ConfigMap it creates carries the
	// full TrustBundleMetadata. It leaves a bridged rotation to the routine
	// controller for RecoveryBundleDelay.
	RecoveryBundle
)

// TrustBundle describes a CA bundle stored in a ConfigMap and the controller
// that keeps it current.
type TrustBundle struct {
	// Name is the logical identity of the controller: the controller is
	// <Name>TrustBundle and writes the <Name>TrustBundleDegraded condition.
	Name string
	// ConfigMap is the owned ConfigMap.
	ConfigMap ObjectRef
	// Trusts lists the CA certificates whose certificates the bundle carries.
	// Each entry must have a CATemplate.
	Trusts []Certificate
	// Mode selects routine or recovery behavior.
	Mode BundleMode
	// Ownership is written to the ConfigMap as annotations.
	Ownership Ownership
}
