package certlifecycle

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/user"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/pki"
)

// Template is the kind of certificate a Certificate issues. It is sealed:
// only CATemplate, ServingTemplate, ClientTemplate and PeerTemplate exist.
type Template interface {
	isTemplate()
	certificateType() pki.CertificateType
	inputs() []factory.Informer
	// driftReason returns why current no longer matches the template's
	// subject, or "" when it does or when that cannot be determined.
	driftReason(current *x509.Certificate, hostnames HostnameResolution) string
}

// CATemplate issues a certificate authority.
type CATemplate struct {
	// DisableCrossSigning opts out of cross-signing, which is on by default.
	DisableCrossSigning bool
}

// ServingTemplate issues a TLS serving certificate.
type ServingTemplate struct {
	Hostnames  HostnameSource
	Extensions []crypto.CertificateExtensionFunc
}

// ClientTemplate issues a TLS client certificate for Identity.
type ClientTemplate struct {
	Identity user.Info
}

// PeerTemplate issues a certificate for both serving and client
// authentication.
type PeerTemplate struct {
	Hostnames  HostnameSource
	Identity   user.Info
	Extensions []crypto.CertificateExtensionFunc
}

func (CATemplate) isTemplate()      {}
func (ServingTemplate) isTemplate() {}
func (ClientTemplate) isTemplate()  {}
func (PeerTemplate) isTemplate()    {}

func (CATemplate) certificateType() pki.CertificateType      { return pki.CertificateTypeSigner }
func (ServingTemplate) certificateType() pki.CertificateType { return pki.CertificateTypeServing }
func (ClientTemplate) certificateType() pki.CertificateType  { return pki.CertificateTypeClient }
func (PeerTemplate) certificateType() pki.CertificateType    { return pki.CertificateTypePeer }

func (CATemplate) inputs() []factory.Informer        { return nil }
func (t ServingTemplate) inputs() []factory.Informer { return t.Hostnames.Inputs }
func (ClientTemplate) inputs() []factory.Informer    { return nil }
func (t PeerTemplate) inputs() []factory.Informer    { return t.Hostnames.Inputs }

// HostnameSource supplies the hostnames of a serving or peer certificate.
type HostnameSource struct {
	// Inputs are the resources the hostnames are derived from.
	Inputs []factory.Informer
	// Get reads those resources (via listers) and returns the hostnames.
	// Callers call it once per sync and pass the result to the planner as
	// ObservedCertificate.Hostnames; this package never calls it.
	Get func() ([]string, error)
}

// HostnameResolution is what a caller read from a HostnameSource: the
// result of one call to Get.
type HostnameResolution struct {
	Names []string
	Err   error
}

// StaticHostnames returns a HostnameSource with a fixed set of hostnames and
// no inputs.
func StaticHostnames(names ...string) HostnameSource {
	fixed := append([]string(nil), names...)
	return HostnameSource{
		Get: func() ([]string, error) {
			return append([]string(nil), fixed...), nil
		},
	}
}

func (CATemplate) driftReason(*x509.Certificate, HostnameResolution) string { return "" }

func (ServingTemplate) driftReason(current *x509.Certificate, hostnames HostnameResolution) string {
	return hostnamesDrift(hostnames, current)
}

func (t ClientTemplate) driftReason(current *x509.Certificate, _ HostnameResolution) string {
	return identityDrift(t.Identity, current)
}

func (t PeerTemplate) driftReason(current *x509.Certificate, hostnames HostnameResolution) string {
	if reason := hostnamesDrift(hostnames, current); reason != "" {
		return reason
	}
	return identityDrift(t.Identity, current)
}

func hostnamesDrift(observed HostnameResolution, current *x509.Certificate) string {
	want, err := requireHostnames(observed)
	if err != nil {
		// An unreadable or empty source says nothing about drift; the planner
		// blocks issuance from it instead.
		return ""
	}
	have := sets.New(current.DNSNames...)
	for _, ip := range current.IPAddresses {
		have.Insert(ip.String())
	}
	if !have.Equal(sets.New(want...)) {
		return "subject alternative names differ from the requested hostnames"
	}
	return ""
}

// needsHostnames reports whether t issues for hostnames: serving and peer
// templates do.
func needsHostnames(t Template) bool {
	switch t.(type) {
	case ServingTemplate, PeerTemplate:
		return true
	default:
		return false
	}
}

// requireHostnames returns the observed hostnames in canonical form, or why
// no certificate can be issued for them: they could not be read, or there are
// none. The planner, the drift trigger and Issue all check hostnames through
// it, so the names compared for drift are the names issued.
//
// An IP address is canonicalized to the form a parsed certificate reports
// (net.IP.String), so "0:0:0:0:0:0:0:1" and "::1", or "::ffff:10.0.0.1" and
// "10.0.0.1", never differ. DNS names are kept as they are.
func requireHostnames(observed HostnameResolution) ([]string, error) {
	if observed.Err != nil {
		return nil, fmt.Errorf("hostnames are not available: %w", observed.Err)
	}
	if len(observed.Names) == 0 {
		return nil, errors.New("hostnames are not available: the hostname source returned no hostnames")
	}
	names := make([]string, 0, len(observed.Names))
	for _, name := range observed.Names {
		if ip := net.ParseIP(name); ip != nil {
			name = ip.String()
		}
		names = append(names, name)
	}
	return names, nil
}

func identityDrift(identity user.Info, current *x509.Certificate) string {
	if identity == nil {
		return ""
	}
	if current.Subject.CommonName != identity.GetName() {
		return "subject common name differs from the requested user name"
	}
	if !sets.New(current.Subject.Organization...).Equal(sets.New(identity.GetGroups()...)) {
		return "subject organizations differ from the requested groups"
	}
	return ""
}
