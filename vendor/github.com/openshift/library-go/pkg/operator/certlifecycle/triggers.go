package certlifecycle

import (
	gocrypto "crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/keyutil"
)

// TriggerInput is everything a Trigger may look at. The planner fills it from
// the observed objects; triggers never read timing annotations.
type TriggerInput struct {
	Spec Certificate
	// Chain is the parsed tls.crt, leaf first.
	Chain []*x509.Certificate
	// Key is the public key parsed from tls.key.
	Key gocrypto.PublicKey
	// IssuerChain is the issuer's current chain, issuing certificate first.
	IssuerChain []*x509.Certificate
	Keys        KeyResolution
	// Hostnames is the observed hostnames of a serving or peer template.
	Hostnames HostnameResolution
	Now       time.Time
}

// Trigger is a reason to reissue a certificate.
type Trigger interface {
	// Name identifies the trigger in reasons and metrics.
	Name() string
	// Fire returns why the certificate should be reissued, or "" if it
	// should not.
	Fire(in TriggerInput) string
}

type trigger struct {
	name string
	fire func(in TriggerInput) string
}

func (t trigger) Name() string                { return t.name }
func (t trigger) Fire(in TriggerInput) string { return t.fire(in) }

// timedTrigger fires once a point in time is reached. A Keep plan rechecks
// at that point instead of waiting for the next resync.
type timedTrigger struct {
	name string
	// at returns when the trigger fires; in.Chain is not empty.
	at func(in TriggerInput) time.Time
	// reason returns why it fired.
	reason func(in TriggerInput) string
}

func (t timedTrigger) Name() string { return t.name }

func (t timedTrigger) Fire(in TriggerInput) string {
	if len(in.Chain) == 0 || in.Now.Before(t.at(in)) {
		return ""
	}
	return t.reason(in)
}

// Due fires once the certificate is older than Lifetime.RenewAfter.
func Due() Trigger {
	return timedTrigger{
		name: "Due",
		at: func(in TriggerInput) time.Time {
			return in.Chain[0].NotBefore.Add(in.Spec.Lifetime.RenewAfter)
		},
		reason: func(in TriggerInput) string {
			return fmt.Sprintf("certificate is older than the renewal age %v", in.Spec.Lifetime.RenewAfter)
		},
	}
}

// NearExpiry fires once fraction of the certificate's validity has elapsed.
func NearExpiry(fraction float64) Trigger {
	return timedTrigger{
		name: "NearExpiry",
		at: func(in TriggerInput) time.Time {
			leaf := in.Chain[0]
			return leaf.NotBefore.Add(time.Duration(fraction * float64(leaf.NotAfter.Sub(leaf.NotBefore))))
		},
		reason: func(TriggerInput) string {
			return fmt.Sprintf("%.0f%% of the certificate's validity has elapsed", fraction*100)
		},
	}
}

// nextTransition returns the earliest time after in.Now at which the
// certificate in in, which is usable and fires none of triggers, stops being
// kept: when one of the timed triggers among triggers fires, or when it
// expires and becomes unusable. Triggers that do not depend on time fire
// only on an input change, which requeues the caller anyway.
func nextTransition(triggers []Trigger, in TriggerInput) time.Time {
	if len(in.Chain) == 0 {
		return time.Time{}
	}
	next := in.Chain[0].NotAfter
	for _, t := range triggers {
		if timed, ok := t.(timedTrigger); ok {
			if at := timed.at(in); at.After(in.Now) {
				next = earliest(next, at)
			}
		}
	}
	return next
}

// KeyDrift fires when the certificate's key no longer matches the key
// parameters currently resolved. It never fires when resolution failed or the
// key algorithm is unknown.
func KeyDrift() Trigger {
	return trigger{name: "KeyDrift", fire: func(in TriggerInput) string {
		if in.Keys.Err != nil || in.Keys.Generator == nil || len(in.Chain) == 0 {
			return ""
		}
		pub := in.Chain[0].PublicKey
		switch pub.(type) {
		case *rsa.PublicKey, *ecdsa.PublicKey:
		default:
			return ""
		}
		if err := in.Keys.Generator.Matches(pub); err != nil {
			return fmt.Sprintf("key does not match the PKI profile: %v", err)
		}
		return ""
	}}
}

// SubjectDrift fires when the certificate's subject no longer matches the
// template.
func SubjectDrift() Trigger {
	return trigger{name: "SubjectDrift", fire: func(in TriggerInput) string {
		if len(in.Chain) == 0 || in.Spec.Template == nil {
			return ""
		}
		return in.Spec.Template.driftReason(in.Chain[0], in.Hostnames)
	}}
}

// IssuerChanged fires when the certificate was not signed by the issuer's
// current certificate. It never fires for self-signed certificates.
func IssuerChanged() Trigger {
	return trigger{name: "IssuerChanged", fire: func(in TriggerInput) string {
		if _, self := in.Spec.Issuer.(selfSigned); self || len(in.IssuerChain) == 0 || len(in.Chain) == 0 {
			return ""
		}
		if err := in.Chain[0].CheckSignatureFrom(in.IssuerChain[0]); err != nil {
			return fmt.Sprintf("certificate was not signed by the current issuer: %v", err)
		}
		return ""
	}}
}

// Drift is the triggers that detect a certificate that no longer matches its
// specification.
func Drift() []Trigger {
	return []Trigger{KeyDrift(), SubjectDrift(), IssuerChanged()}
}

// reasonChainUntrusted is the unusable reason for a certificate whose chain
// does not verify against its issuer's trust bundle.
const reasonChainUntrusted = "chain does not verify against trust bundle"

// unusable returns why the certificate in secret cannot be served as it is,
// or "" if it can. It runs regardless of the policy's triggers and gates.
//
// The chain of every certificate that is not self-signed, leaf or CA, must
// verify against trustedVia; when it does not, the reason is
// reasonChainUntrusted.
func unusable(in TriggerInput, secret *corev1.Secret, trustedVia []*x509.Certificate) string {
	if secret == nil {
		return "secret doesn't exist"
	}
	certPEM, keyPEM := secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey]
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return "missing tls.crt or tls.key"
	}
	chain, err := ParseChain(certPEM)
	if err != nil {
		return "unparsable certificate"
	}
	priv, err := keyutil.ParsePrivateKeyPEM(keyPEM)
	if err != nil {
		return "unparsable key"
	}
	signer, ok := priv.(gocrypto.Signer)
	if !ok {
		return "unparsable key"
	}
	leaf := chain[0]
	pub, ok := leaf.PublicKey.(interface{ Equal(gocrypto.PublicKey) bool })
	if !ok || !pub.Equal(signer.Public()) {
		return "key does not match certificate"
	}
	if ForceRegenerationRequested(secret.Annotations) {
		return "force regeneration requested"
	}
	if !in.Now.Before(leaf.NotAfter) {
		return "certificate expired"
	}
	if _, self := in.Spec.Issuer.(selfSigned); !self {
		if err := verifyAgainst(leaf, chain[1:], trustedVia, in.Now); err != nil {
			return reasonChainUntrusted
		}
	}
	return ""
}
