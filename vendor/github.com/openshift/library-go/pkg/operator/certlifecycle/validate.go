package certlifecycle

import (
	"fmt"

	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apiserver/pkg/authentication/user"

	"github.com/openshift/library-go/pkg/pki"
)

// Validate checks that the certificate is internally consistent: required
// fields are set, the template and issuer are compatible, the lifetime is
// sane, and the policy has no nil triggers or gates. It returns every problem found.
func (c Certificate) Validate() error {
	var errs []error
	if c.Name == "" {
		errs = append(errs, fmt.Errorf("name is required"))
	}
	if c.Keys == nil {
		errs = append(errs, fmt.Errorf("keys are required"))
	}
	errs = append(errs, validateLifetime(c.Lifetime)...)
	errs = append(errs, validatePolicy(c.Policy)...)

	if c.Template == nil {
		errs = append(errs, fmt.Errorf("template is required"))
	} else {
		errs = append(errs, validateTemplate(c.Template)...)
	}

	switch issuer := c.Issuer.(type) {
	case nil:
		errs = append(errs, fmt.Errorf("issuer is required"))
	case selfSigned:
		if _, ok := c.Template.(CATemplate); c.Template != nil && !ok {
			errs = append(errs, fmt.Errorf("SelfSigned requires CATemplate"))
		}
	case issuedBy:
		if issuer.issuerType != pki.CertificateTypeSigner {
			errs = append(errs, fmt.Errorf("issuer must have CATemplate"))
		}
	default:
		errs = append(errs, fmt.Errorf("unknown issuer %T", issuer))
	}

	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("invalid certificate %q: %w", c.Name, utilerrors.NewAggregate(errs))
}

func validateLifetime(l Lifetime) []error {
	var errs []error
	if l.Validity <= 0 {
		errs = append(errs, fmt.Errorf("validity must be positive"))
	}
	if l.RenewAfter <= 0 {
		errs = append(errs, fmt.Errorf("renewAfter must be positive"))
	}
	if l.Validity > 0 && l.RenewAfter >= l.Validity {
		errs = append(errs, fmt.Errorf("renewAfter must be less than validity"))
	}
	return errs
}

// validatePolicy rejects nil triggers and gates, which would panic or, for
// gates, fail closed forever.
func validatePolicy(p Policy) []error {
	var errs []error
	for i, t := range p.Triggers {
		if t == nil {
			errs = append(errs, fmt.Errorf("policy.triggers[%d] is nil", i))
		}
	}
	for i, g := range p.Gates {
		if g == nil {
			errs = append(errs, fmt.Errorf("policy.gates[%d] is nil", i))
		}
	}
	return errs
}

func validateTemplate(t Template) []error {
	var errs []error
	switch t := t.(type) {
	case CATemplate:
	case ServingTemplate:
		errs = append(errs, validateHostnames(t.Hostnames)...)
	case ClientTemplate:
		errs = append(errs, validateIdentity(t.Identity)...)
	case PeerTemplate:
		errs = append(errs, validateHostnames(t.Hostnames)...)
		errs = append(errs, validateIdentity(t.Identity)...)
	default:
		errs = append(errs, fmt.Errorf("unknown template %T", t))
	}
	return errs
}

func validateHostnames(h HostnameSource) []error {
	if h.Get == nil {
		return []error{fmt.Errorf("hostnames are required")}
	}
	return nil
}

func validateIdentity(u user.Info) []error {
	if u == nil || u.GetName() == "" {
		return []error{fmt.Errorf("identity is required")}
	}
	return nil
}

// Validate checks that the bundle is internally consistent: required fields
// are set, the mode is known, and every trusted certificate is a CA. It
// returns every problem found.
func (b TrustBundle) Validate() error {
	var errs []error
	if b.Name == "" {
		errs = append(errs, fmt.Errorf("name is required"))
	}
	switch b.Mode {
	case RoutineBundle, RecoveryBundle:
	default:
		errs = append(errs, fmt.Errorf("unknown bundle mode %d", b.Mode))
	}
	if len(b.Trusts) == 0 {
		errs = append(errs, fmt.Errorf("at least one trusted certificate is required"))
	}
	for i, c := range b.Trusts {
		if _, ok := c.Template.(CATemplate); !ok {
			errs = append(errs, fmt.Errorf("trusts[%d] (%q) must have CATemplate", i, c.Name))
		}
	}

	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("invalid trust bundle %q: %w", b.Name, utilerrors.NewAggregate(errs))
}
