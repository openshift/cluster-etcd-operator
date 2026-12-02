package certlifecycle

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/library-go/pkg/crypto"
)

// IssueInput is what Issue reads besides the spec.
type IssueInput struct {
	// Issuer signs the new certificate: the current CA in the issuer's
	// Secret. It is nil for SelfSigned.
	Issuer *crypto.CA
	// IssuerChain is the issuer's chain as stored in its Secret. It follows
	// the new certificate in the issued chain. It is nil for SelfSigned.
	IssuerChain []*x509.Certificate
	// Previous is the owned Secret's current CA, when it is usable. A
	// CATemplate reissue cross-signs the new CA with it.
	Previous *crypto.CA
	// PreviousChain is the owned Secret's current chain. Bridges from older
	// generations are carried over from it.
	PreviousChain []*x509.Certificate
	// Keys generates the new key pair.
	Keys crypto.KeyPairGenerator
	// Hostnames are the hostnames of a serving or peer certificate.
	Hostnames []string
}

// IssueInputFor builds the IssueInput for an Issue plan from the same
// observed objects the plan was made from. It is pure.
//
// The issuer CA and IssuerChain are parsed from obs.IssuerSecret, so they are
// consistent with each other and with what the planner checked. Previous and
// PreviousChain are set only when obs.Secret holds a parsable CA. Keys come
// from plan.Keys and, for serving and peer templates, Hostnames from
// obs.Hostnames.
func IssueInputFor(spec Certificate, obs ObservedCertificate, plan CertificatePlan) (IssueInput, error) {
	if plan.Action != ActionIssue {
		return IssueInput{}, fmt.Errorf("plan action is %v, not Issue", plan.Action)
	}
	in := IssueInput{Keys: plan.Keys}
	if refs, issued := spec.IssuerRefs(); issued {
		issuer, chain, err := parseIssuerCA(obs.IssuerSecret)
		if err != nil {
			return IssueInput{}, fmt.Errorf("issuer %s/%s is not available: %w", refs.Secret.Namespace, refs.Secret.Name, err)
		}
		in.Issuer, in.IssuerChain = issuer, chain
	}
	if previous := previousCA(obs.Secret); previous != nil {
		in.Previous, in.PreviousChain = previous, previous.Config.Certs
	}
	if needsHostnames(spec.Template) {
		names, err := requireHostnames(obs.Hostnames)
		if err != nil {
			return IssueInput{}, err
		}
		in.Hostnames = names
	}
	return in, nil
}

// IssuedCertificate is a newly issued certificate, ready to store.
type IssuedCertificate struct {
	// CertPEM is the chain to store as tls.crt.
	CertPEM []byte
	// KeyPEM is the new private key to store as tls.key.
	KeyPEM []byte
	// Certs is the chain encoded in CertPEM, in the same order.
	Certs []*x509.Certificate
	// SkippedBridges says, for a CA reissued with cross-signing enabled,
	// why no new bridge was issued or why a carried bridge was dropped.
	SkippedBridges []string
}

// Issue builds a new certificate for spec at now. It is pure: it reads no
// clients, clocks or hostname sources (serving and peer certificates are
// issued for in.Hostnames), and its only randomness is key and serial
// generation.
//
// The validity is spec.Lifetime.Validity, clamped so an issued certificate
// never outlives in.Issuer. CA certificates are named
// "<namespace>_<name>@<unix seconds>" after the owned Secret.
//
// The issued chain is:
//   - leaf: the leaf followed by in.IssuerChain as stored;
//   - CA: the new CA, then, when cross-signing is enabled and in.Previous is
//     unexpired, a bridge (the new CA's subject and key signed by
//     in.Previous) and the still-valid bridges carried from
//     in.PreviousChain, then in.IssuerChain for an intermediate.
//
// When cross-signing is enabled, IssuedCertificate.SkippedBridges reports an
// expired in.Previous (no new bridge) and every carried bridge dropped for
// path length.
func Issue(spec Certificate, in IssueInput, now time.Time) (*IssuedCertificate, error) {
	if spec.Template == nil {
		return nil, errors.New("template is required")
	}
	if in.Keys == nil {
		return nil, errors.New("key pair generator is required")
	}

	validity := spec.Lifetime.Validity
	if validity <= 0 {
		return nil, fmt.Errorf("validity must be positive, got %s", validity)
	}

	var issuer *crypto.CA
	switch spec.Issuer.(type) {
	case selfSigned:
		if _, ok := spec.Template.(CATemplate); !ok {
			return nil, fmt.Errorf("SelfSigned requires CATemplate, got %T", spec.Template)
		}
	case issuedBy:
		if in.Issuer == nil || in.Issuer.Config == nil || len(in.Issuer.Config.Certs) == 0 {
			return nil, errors.New("issuer CA is required")
		}
		issuer = in.Issuer
		issuerCert := issuer.Config.Certs[0]
		remaining := issuerCert.NotAfter.Sub(now)
		if remaining <= 0 {
			return nil, fmt.Errorf("issuer %q expired at %s", issuerCert.Subject.CommonName, issuerCert.NotAfter.UTC().Format(time.RFC3339))
		}
		validity = min(validity, remaining)
	default:
		return nil, fmt.Errorf("unknown issuer %T", spec.Issuer)
	}

	opts := []crypto.CertificateOption{
		crypto.WithNow(func() time.Time { return now }),
		crypto.WithLifetime(validity),
	}

	var cfg *crypto.TLSCertificateConfig
	var err error
	switch tmpl := spec.Template.(type) {
	case CATemplate:
		return issueCA(spec, tmpl, in, issuer, now, opts)
	case ServingTemplate:
		hostnames, herr := requireHostnames(HostnameResolution{Names: in.Hostnames})
		if herr != nil {
			return nil, herr
		}
		cfg, err = issuer.NewServerCertificate(sets.New(hostnames...), in.Keys, append(slices.Clone(opts), crypto.WithExtensions(tmpl.Extensions...))...)
	case ClientTemplate:
		if tmpl.Identity == nil {
			return nil, errors.New("client identity is required")
		}
		cfg, err = issuer.NewClientCertificate(tmpl.Identity, in.Keys, opts...)
	case PeerTemplate:
		if tmpl.Identity == nil {
			return nil, errors.New("peer identity is required")
		}
		hostnames, herr := requireHostnames(HostnameResolution{Names: in.Hostnames})
		if herr != nil {
			return nil, herr
		}
		cfg, err = issuer.NewPeerCertificate(sets.New(hostnames...), tmpl.Identity, in.Keys, append(slices.Clone(opts), crypto.WithExtensions(tmpl.Extensions...))...)
	default:
		return nil, fmt.Errorf("unknown template %T", spec.Template)
	}
	if err != nil {
		return nil, fmt.Errorf("issuing certificate: %w", err)
	}

	// The constructors append the issuer's in-memory chain; deliver the
	// issuer chain as stored instead.
	certs := append([]*x509.Certificate{cfg.Certs[0]}, in.IssuerChain...)
	return encodeIssued(certs, cfg)
}

// issueCA issues a CA certificate, self-signed when issuer is nil, and
// bridges it from in.Previous when cross-signing applies. opts pin the clock
// and the validity.
func issueCA(spec Certificate, tmpl CATemplate, in IssueInput, issuer *crypto.CA, now time.Time, opts []crypto.CertificateOption) (*IssuedCertificate, error) {
	caOpts := slices.Clone(opts)
	if issuer != nil {
		caOpts = append(caOpts, crypto.WithSigner(issuer))
	}
	name := caName(spec, now, in.PreviousChain)
	cfg, err := crypto.NewSigningCertificate(name, in.Keys, caOpts...)
	if err != nil {
		return nil, fmt.Errorf("issuing CA certificate: %w", err)
	}

	certs := []*x509.Certificate{cfg.Certs[0]}
	var skipped []string
	switch {
	case crossSigns(tmpl, in.Previous, now):
		// The bridge is clamped to the previous CA by CrossSignCA and to the
		// new CA's validity here, so it never outlives the key it certifies.
		bridge, err := crypto.CrossSignCA(cfg, in.Previous, opts...)
		if err != nil {
			return nil, fmt.Errorf("cross-signing CA certificate: %w", err)
		}
		carried, dropped := carriedBridges(in, now)
		certs = append(certs, bridge)
		certs = append(certs, carried...)
		skipped = dropped
	case !tmpl.DisableCrossSigning && hasCertificate(in.Previous):
		// crossSigns refused only because the previous CA has expired.
		skipped = append(skipped, fmt.Sprintf("previous CA %q expired", in.Previous.Config.Certs[0].Subject.CommonName))
	}
	certs = append(certs, in.IssuerChain...)
	issued, err := encodeIssued(certs, cfg)
	if err != nil {
		return nil, err
	}
	issued.SkippedBridges = skipped
	return issued, nil
}

// caName returns the common name of a new CA for spec: "<namespace>_<name>@<unix
// seconds>", as certrotation names its signers. The suffix is now, but never
// at or below the suffix of a generation already in previous: a CA reissued
// within the same second as the one it replaces, or by a host whose clock is
// behind, would otherwise share its subject, and its bridge (which carries
// the new CA's subject) would not be told apart from it.
func caName(spec Certificate, now time.Time, previous []*x509.Certificate) string {
	prefix := fmt.Sprintf("%s_%s@", spec.Secret.Namespace, spec.Secret.Name)
	suffix := now.Unix()
	for _, c := range previous {
		s, ok := strings.CutPrefix(c.Subject.CommonName, prefix)
		if !ok {
			continue
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n >= suffix {
			suffix = n + 1
		}
	}
	return prefix + strconv.FormatInt(suffix, 10)
}

// crossSigns reports whether a reissued CA gets a bridge from previous:
// cross-signing is enabled and previous is present and unexpired.
func crossSigns(tmpl CATemplate, previous *crypto.CA, now time.Time) bool {
	if tmpl.DisableCrossSigning || !hasCertificate(previous) {
		return false
	}
	return now.Before(previous.Config.Certs[0].NotAfter)
}

// hasCertificate reports whether ca holds a certificate.
func hasCertificate(ca *crypto.CA) bool {
	return ca != nil && ca.Config != nil && len(ca.Config.Certs) > 0
}

// carriedBridges returns the bridges from older generations in
// in.PreviousChain that are worth keeping behind the new bridge, and why
// each candidate it dropped for path length was dropped.
//
// A candidate is a certificate after the first that belongs neither to the
// previous certificate's direct chain (an intermediate's own parents) nor to
// the issuer chain (which is appended separately), and that is a CA but not
// self-signed. Expired candidates are dropped.
//
// Path length check: in a leaf's path through the bridges, the new bridge and
// every bridge kept before a candidate sit below it, so a candidate is
// skipped when its own MaxPathLen is smaller than that count, or when the
// certificate it chains to is present in the input and its MaxPathLen is
// smaller than that count plus one (the candidate itself). Issuers that are
// not present cannot be checked.
func carriedBridges(in IssueInput, now time.Time) ([]*x509.Certificate, []string) {
	if len(in.PreviousChain) < 2 {
		return nil, nil
	}
	direct := directChain(in.PreviousChain)
	pool := append([]*x509.Certificate{in.Previous.Config.Certs[0]}, in.PreviousChain...)

	var out []*x509.Certificate
	var dropped []string
	for _, c := range in.PreviousChain[1:] {
		if InBundle(c, direct) || InBundle(c, in.IssuerChain) || !c.IsCA || isSelfSigned(c) {
			continue
		}
		if !now.Before(c.NotAfter) {
			// An expired bridge is useless to every client: dropping it
			// loses nothing, so it is not reported.
			continue
		}
		below := 1 + len(out)
		parent := findIssuer(c, pool)
		if exceedsPathLen(c, below) || (parent != nil && exceedsPathLen(parent, below+1)) {
			dropped = append(dropped, fmt.Sprintf("carried bridge %q exceeds path length", c.Subject.CommonName))
			continue
		}
		out = append(out, c)
	}
	return out, dropped
}

// exceedsPathLen reports whether c carries a path length constraint that
// forbids below CA certificates under it.
func exceedsPathLen(c *x509.Certificate, below int) bool {
	limited := c.MaxPathLen > 0 || (c.MaxPathLen == 0 && c.MaxPathLenZero)
	return c.BasicConstraintsValid && limited && below > c.MaxPathLen
}

// encodeIssued encodes certs and cfg's key.
func encodeIssued(certs []*x509.Certificate, cfg *crypto.TLSCertificateConfig) (*IssuedCertificate, error) {
	certPEM, err := crypto.EncodeCertificates(certs...)
	if err != nil {
		return nil, fmt.Errorf("encoding certificates: %w", err)
	}
	keyPEM, err := crypto.EncodeKey(cfg.Key)
	if err != nil {
		return nil, fmt.Errorf("encoding key: %w", err)
	}
	return &IssuedCertificate{
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
		Certs:   certs,
	}, nil
}
