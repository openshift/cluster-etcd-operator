package certlifecycle

import (
	"bytes"
	gocrypto "crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/keyutil"

	"github.com/openshift/library-go/pkg/crypto"
)

// ObservedCertificate is what a controller (or any other caller) read for one
// Certificate. It holds raw objects: PlanCertificate parses them, so a caller
// never has to.
type ObservedCertificate struct {
	// Secret is the owned Secret, or nil if it doesn't exist.
	Secret *corev1.Secret
	// IssuerSecret is the issuer's Secret, or nil if it doesn't exist. It is
	// ignored for SelfSigned certificates.
	IssuerSecret *corev1.Secret
	// TrustedVia is the issuer's trust bundle ConfigMap, or nil if it doesn't
	// exist. It is ignored for SelfSigned certificates.
	TrustedVia *corev1.ConfigMap
	// Keys is the result of resolving the spec's KeySource.
	Keys KeyResolution
	// IssuerKeys is the issuer's key resolution: the result of resolving the
	// issuer spec's KeySource for the issuer's certificate type. It is used
	// to tell whether the issuer is about to be reissued. The zero value (nil
	// Generator, nil Err) means unknown and disables that check. It is
	// ignored for SelfSigned certificates.
	IssuerKeys KeyResolution
	// Hostnames is the result of one call to the template's
	// HostnameSource.Get, for serving and peer templates. It is ignored for
	// other templates.
	Hostnames HostnameResolution
	// Gates holds one ObservedGate per entry of spec.Policy.Gates, in order,
	// as returned by ObserveGates(ctx, spec.Policy.Gates).
	Gates []ObservedGate
}

// Action is what a CertificatePlan asks the caller to do.
type Action int

const (
	// ActionKeep leaves the certificate as it is.
	ActionKeep Action = iota
	// ActionWait means the certificate should be reissued but a gate is
	// closed, or, with no Reasons, that it is usable but not valid yet. It
	// is not a failure.
	ActionWait
	// ActionIssue issues a new certificate.
	ActionIssue
	// ActionBlocked means the plan cannot be made; Problem says why.
	ActionBlocked
)

func (a Action) String() string {
	switch a {
	case ActionKeep:
		return "Keep"
	case ActionWait:
		return "Wait"
	case ActionIssue:
		return "Issue"
	case ActionBlocked:
		return "Blocked"
	default:
		return fmt.Sprintf("Action(%d)", int(a))
	}
}

// CertificatePlan is the outcome of PlanCertificate.
type CertificatePlan struct {
	Action Action
	// Reasons are why the certificate should be reissued: the single reason
	// it is unusable, or the reasons of the triggers that fired. It is empty
	// when a certificate that is not valid yet waits for its NotBefore.
	Reasons []string
	// Waiting holds the closed gates when Action is ActionWait.
	Waiting []GateResult
	// RecheckAt is when to plan again although no input changed. For
	// ActionWait it is the earliest time a closed gate asked to be evaluated
	// again. For ActionKeep it is the earliest time a timed trigger of the
	// policy (Due, NearExpiry) fires, or the certificate expires. Zero means
	// wait for the next input change.
	RecheckAt time.Time
	// Problem is set when Action is ActionBlocked.
	Problem error
	// Keys is the generator Issue must use when Action is ActionIssue: the
	// resolved profile generator, or the current key's parameters when the
	// profile could not be resolved.
	Keys crypto.KeyPairGenerator
}

// PlanCertificate decides what to do with the certificate spec describes,
// given what was observed and the current time. It is pure: it reads only its
// arguments. Hostnames and key parameters come from obs.Hostnames and
// obs.Keys; it never calls HostnameSource.Get or KeySource.Resolve.
//
// The rules, in order:
//   - an invalid spec, an unavailable or expired issuer or an unavailable
//     trust bundle blocks the plan;
//   - an unusable certificate is reissued, bypassing every gate, except
//     that a chain which does not verify against the trust bundle waits
//     (gate "IssuerTrusted") while the issuer's own certificate does not
//     verify against that bundle either (its anchor is missing, or a
//     certificate in its chain has expired or is not yet valid), because
//     reissuing could not fix it, until the issuer becomes valid when it
//     is not yet valid by at most maxClockSkew; and a certificate that is
//     only not yet valid, whose chain verifies at its own NotBefore, waits
//     (gate "CertificateValid") until then instead of being reissued when
//     that NotBefore is at most maxClockSkew ahead, as happens when it was
//     written by a host whose clock is ahead;
//   - otherwise the policy's triggers run, and none firing keeps the
//     certificate;
//   - a certificate whose issuer is itself about to be reissued for key
//     drift waits (gate "IssuerPending") instead of issuing twice: the
//     issuer's own policy has the KeyDrift trigger and it fires for the
//     issuer's chain and obs.IssuerKeys;
//   - a self-signed certificate, or one whose new chain keeps the trust
//     anchor its current chain has, is reissued without consulting gates;
//   - otherwise every gate must be open, and any closed gate makes the plan
//     wait.
//
// A plan that would issue is blocked when the observed hostnames of a serving
// or peer template could not be read or are empty, or when no key parameters
// are available.
func PlanCertificate(spec Certificate, obs ObservedCertificate, now time.Time) CertificatePlan {
	if err := spec.Validate(); err != nil {
		return blocked(err)
	}

	in := TriggerInput{Spec: spec, Keys: obs.Keys, Hostnames: obs.Hostnames, Now: now}
	var trustedVia []*x509.Certificate
	refs, issued := spec.IssuerRefs()
	if issued {
		chain, err := parseIssuer(obs.IssuerSecret)
		if err == nil && !now.Before(chain[0].NotAfter) {
			// Issue clamps validity to the issuer's remaining lifetime, which
			// would be negative.
			err = errors.New("issuer certificate expired")
		}
		if err != nil {
			return blocked(fmt.Errorf("issuer %s/%s is not available: %w", refs.Secret.Namespace, refs.Secret.Name, err))
		}
		in.IssuerChain = chain
		trustedVia, err = parseTrustBundle(obs.TrustedVia)
		if err != nil {
			return blocked(fmt.Errorf("trust bundle %s/%s is not available: %w", refs.TrustedVia.Namespace, refs.TrustedVia.Name, err))
		}
	}
	in.Chain, in.Key = parseCurrent(obs.Secret)

	// Rule 1: an unusable certificate bypasses every gate.
	if why := unusable(in, obs.Secret, trustedVia); why != "" {
		if why == reasonChainUntrusted {
			if err := verifyAgainst(in.IssuerChain[0], in.IssuerChain[1:], trustedVia, now); err != nil {
				// Reissuing from an issuer that does not verify against the
				// bundle would produce another chain that does not verify.
				// A bundle or issuer update requeues the controller, and so
				// does the issuer becoming valid when it is not yet.
				recheckAt := notYetValidUntil(err, now)
				if !withinClockSkew(recheckAt, now) {
					// Clock skew does not explain it: leave it to the resync.
					recheckAt = time.Time{}
				}
				waiting := issuerUntrusted(in.IssuerChain[0], refs.TrustedVia, describeVerifyError(err, now), recheckAt)
				return CertificatePlan{
					Action:    ActionWait,
					Reasons:   []string{why},
					Waiting:   []GateResult{waiting},
					RecheckAt: waiting.RecheckAt,
				}
			}
			if leaf := in.Chain[0]; now.Before(leaf.NotBefore) && verifyAgainst(leaf, in.Chain[1:], trustedVia, leaf.NotBefore) == nil {
				if !withinClockSkew(leaf.NotBefore, now) {
					// Clock skew does not explain a NotBefore this far
					// ahead, and clients would reject it until then.
					return issue(spec, in, []string{fmt.Sprintf("certificate is not valid until %s, beyond the tolerated clock skew", leaf.NotBefore.UTC().Format(time.RFC3339))})
				}
				// Only the clock is in the way: a host whose clock is ahead
				// wrote it. Reissuing would rotate it for nothing.
				// Nothing asks for a reissue, so there are no reasons.
				return CertificatePlan{
					Action:    ActionWait,
					Waiting:   []GateResult{certificateNotYetValid(leaf)},
					RecheckAt: leaf.NotBefore,
				}
			}
		}
		return issue(spec, in, []string{why})
	}

	var reasons []string
	for _, t := range spec.Policy.Triggers {
		if r := t.Fire(in); r != "" {
			reasons = append(reasons, r)
		}
	}
	if len(reasons) == 0 {
		return CertificatePlan{Action: ActionKeep, RecheckAt: nextTransition(spec.Policy.Triggers, in)}
	}
	if !issued {
		// A self-signed certificate is its own anchor: there is no issuer
		// trust to wait for.
		return issue(spec, in, reasons)
	}

	// An issuer about to be reissued for key drift would make this issuance
	// stale at once: wait for it. Its rotation requeues the controller, and
	// IssuerChanged then fires.
	if pending := issuerPending(spec, obs.IssuerKeys, in.IssuerChain, refs.Secret, now); pending != nil {
		return CertificatePlan{Action: ActionWait, Reasons: reasons, Waiting: []GateResult{*pending}}
	}

	gateCtx := GateContext{
		Certificate: spec,
		Current:     in.Chain,
		IssuerChain: in.IssuerChain,
		TrustedVia:  trustedVia,
		Anchor:      anchorOf(in.IssuerChain, trustedVia),
		Now:         now,
	}
	// Rule 2: gates apply only when issuance changes the trust anchor. An
	// anchor that cannot be determined counts as a change.
	if current := anchorOf(in.Chain, trustedVia); current != nil && gateCtx.Anchor != nil && bytes.Equal(current.Raw, gateCtx.Anchor.Raw) {
		return issue(spec, in, reasons)
	}

	// Rule 3: every gate must be open.
	if len(obs.Gates) != len(spec.Policy.Gates) {
		// Issuing ungated because the caller skipped ObserveGates would be
		// unsafe, so fail loudly instead.
		return CertificatePlan{
			Action:  ActionBlocked,
			Reasons: reasons,
			Problem: fmt.Errorf("internal error: observed %d gates but the policy has %d", len(obs.Gates), len(spec.Policy.Gates)),
		}
	}
	var closed []GateResult
	var recheckAt time.Time
	for _, og := range obs.Gates {
		r := evaluateGate(og, gateCtx)
		if !r.Open {
			closed = append(closed, r)
			recheckAt = earliest(recheckAt, r.RecheckAt)
		}
	}
	if len(closed) > 0 {
		return CertificatePlan{Action: ActionWait, Reasons: reasons, Waiting: closed, RecheckAt: recheckAt}
	}
	return issue(spec, in, reasons)
}

// issuerPending returns the waiting result of a certificate whose issuer
// would itself be reissued for key drift, or nil when it would not or that
// cannot be told: the issuer's keys are unknown or failed to resolve, or its
// policy has no KeyDrift trigger. Only the immediate issuer is checked.
func issuerPending(spec Certificate, issuerKeys KeyResolution, issuerChain []*x509.Certificate, issuerRef ObjectRef, now time.Time) *GateResult {
	if issuerKeys.Err != nil || issuerKeys.Generator == nil || len(issuerChain) == 0 {
		return nil
	}
	issuer, ok := spec.IssuerSpec()
	if !ok {
		return nil
	}
	keyDrift := KeyDrift().Name()
	in := TriggerInput{
		Spec:  issuer,
		Chain: issuerChain,
		Key:   issuerChain[0].PublicKey,
		Keys:  issuerKeys,
		Now:   now,
	}
	for _, t := range issuer.Policy.Triggers {
		if t == nil || t.Name() != keyDrift {
			continue
		}
		if why := t.Fire(in); why != "" {
			return &GateResult{
				Gate:   "IssuerPending",
				Reason: fmt.Sprintf("issuer %s/%s will be reissued: %s", issuerRef.Namespace, issuerRef.Name, why),
			}
		}
	}
	return nil
}

// issuerUntrusted is the waiting result of a certificate whose chain does not
// verify because its issuer does not verify against the trust bundle either.
// cause must not depend on the current time: the controller dedups waiting
// events on the reason. recheckAt is when a certificate that is not yet valid
// becomes valid, or zero.
func issuerUntrusted(issuer *x509.Certificate, bundle ObjectRef, cause string, recheckAt time.Time) GateResult {
	return GateResult{
		Gate:      "IssuerTrusted",
		Reason:    fmt.Sprintf("issuer %q does not verify against trust bundle %s/%s: %s", issuer.Subject.CommonName, bundle.Namespace, bundle.Name, cause),
		RecheckAt: recheckAt,
	}
}

// maxClockSkew is the tolerated clock difference between writers: how far
// ahead of now a NotBefore may be for the certificate to be waited for
// instead of being treated as unusable.
const maxClockSkew = 5 * time.Minute

// withinClockSkew reports whether at is at most maxClockSkew after now.
func withinClockSkew(at, now time.Time) bool {
	return !at.After(now.Add(maxClockSkew))
}

// certificateNotYetValid is the waiting result of a certificate that is not
// valid yet but whose chain verifies from its NotBefore on. The reason names
// an absolute instant so that it does not change as time passes.
func certificateNotYetValid(leaf *x509.Certificate) GateResult {
	return GateResult{
		Gate:      "CertificateValid",
		Reason:    fmt.Sprintf("certificate %q is not valid before %s", leaf.Subject.CommonName, leaf.NotBefore.UTC().Format(time.RFC3339)),
		RecheckAt: leaf.NotBefore,
	}
}

func blocked(err error) CertificatePlan {
	return CertificatePlan{Action: ActionBlocked, Problem: err}
}

// issue returns an Issue plan, or a Blocked one when the observed hostnames
// are unusable or no key parameters are available.
func issue(spec Certificate, in TriggerInput, reasons []string) CertificatePlan {
	if needsHostnames(spec.Template) {
		// Issuing without hostnames would produce a certificate with the
		// wrong names.
		if _, err := requireHostnames(in.Hostnames); err != nil {
			return CertificatePlan{Action: ActionBlocked, Reasons: reasons, Problem: err}
		}
	}
	keys, err := issueKeys(in.Keys, in.Key)
	if err != nil {
		return CertificatePlan{Action: ActionBlocked, Reasons: reasons, Problem: err}
	}
	return CertificatePlan{Action: ActionIssue, Reasons: reasons, Keys: keys}
}

// evaluateGate evaluates og, failing closed on a nil gate.
func evaluateGate(og ObservedGate, in GateContext) GateResult {
	if og.Gate == nil {
		return GateResult{Gate: "<nil>", Reason: "internal error: nil gate"}
	}
	return og.Evaluate(in)
}

// issueKeys returns the resolved profile generator, or a generator matching
// the current key when the profile could not be resolved.
func issueKeys(resolved KeyResolution, current gocrypto.PublicKey) (crypto.KeyPairGenerator, error) {
	if resolved.Err == nil {
		if resolved.Generator == nil {
			return nil, errors.New("PKI config unavailable: no key generator was resolved")
		}
		return resolved.Generator, nil
	}
	if current == nil {
		return nil, fmt.Errorf("PKI config unavailable: %w", resolved.Err)
	}
	gen, err := MatchingKeys(current)
	if err != nil {
		return nil, fmt.Errorf("PKI config unavailable: %w (and the current key cannot be matched: %v)", resolved.Err, err)
	}
	return gen, nil
}

// parseCurrent parses the owned Secret's chain and the public half of its
// key. Either is nil when missing or unparsable; unusable reports why.
func parseCurrent(secret *corev1.Secret) ([]*x509.Certificate, gocrypto.PublicKey) {
	if secret == nil {
		return nil, nil
	}
	var chain []*x509.Certificate
	if certPEM := secret.Data[corev1.TLSCertKey]; len(certPEM) > 0 {
		if parsed, err := ParseChain(certPEM); err == nil {
			chain = parsed
		}
	}
	var pub gocrypto.PublicKey
	if keyPEM := secret.Data[corev1.TLSPrivateKeyKey]; len(keyPEM) > 0 {
		if priv, err := keyutil.ParsePrivateKeyPEM(keyPEM); err == nil {
			if signer, ok := priv.(gocrypto.Signer); ok {
				pub = signer.Public()
			}
		}
	}
	return chain, pub
}

// parseIssuer returns the issuer Secret's chain, checking that the issuer can
// sign: the Secret exists, its certificate is a CA and its key parses.
func parseIssuer(secret *corev1.Secret) ([]*x509.Certificate, error) {
	if secret == nil {
		return nil, errors.New("secret doesn't exist")
	}
	certPEM := secret.Data[corev1.TLSCertKey]
	if len(certPEM) == 0 {
		return nil, errors.New("missing tls.crt")
	}
	chain, err := ParseChain(certPEM)
	if err != nil {
		return nil, err
	}
	if !chain[0].IsCA {
		return nil, fmt.Errorf("certificate %q is not a CA", chain[0].Subject.CommonName)
	}
	keyPEM := secret.Data[corev1.TLSPrivateKeyKey]
	if len(keyPEM) == 0 {
		return nil, errors.New("missing tls.key")
	}
	if _, err := keyutil.ParsePrivateKeyPEM(keyPEM); err != nil {
		return nil, fmt.Errorf("parsing tls.key: %w", err)
	}
	return chain, nil
}

// parseIssuerCA returns the issuer Secret's CA and chain, with the checks of
// parseIssuer. Both come from the same Secret, so they are consistent.
func parseIssuerCA(secret *corev1.Secret) (*crypto.CA, []*x509.Certificate, error) {
	chain, err := parseIssuer(secret)
	if err != nil {
		return nil, nil, err
	}
	ca, err := crypto.GetCAFromBytes(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, nil, err
	}
	return ca, chain, nil
}

// previousCA returns the CA in the owned Secret, or nil when the Secret is
// missing or does not hold a parsable CA certificate and key.
func previousCA(secret *corev1.Secret) *crypto.CA {
	if secret == nil {
		return nil
	}
	ca, err := crypto.GetCAFromBytes(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil || len(ca.Config.Certs) == 0 || !ca.Config.Certs[0].IsCA {
		return nil
	}
	return ca
}

// parseTrustBundle returns the certificates in the bundle ConfigMap. It reads
// the bundle as PlanTrustBundle does: blocks that are not certificates or do
// not parse are skipped, so one bad block does not cost consumers the valid
// certificates around it while the trust bundle controller repairs it. It
// fails only when the ConfigMap or its key is missing or empty, or when no
// certificate parses.
func parseTrustBundle(cm *corev1.ConfigMap) ([]*x509.Certificate, error) {
	if cm == nil {
		return nil, errors.New("configmap doesn't exist")
	}
	data := cm.Data[BundleDataKey]
	if len(data) == 0 {
		return nil, fmt.Errorf("missing %s", BundleDataKey)
	}
	certs, discarded := parseBundle([]byte(data))
	if len(certs) == 0 {
		return nil, fmt.Errorf("%s holds no parsable certificate (%d blocks discarded)", BundleDataKey, discarded)
	}
	return certs, nil
}
