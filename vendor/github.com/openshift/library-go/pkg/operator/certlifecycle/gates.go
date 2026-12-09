package certlifecycle

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"
	"strings"
	"time"

	"github.com/openshift/library-go/pkg/controller/factory"
)

// Gate decides when it is safe to act on a trigger. Build gates with NewGate
// or NewContextGate.
type Gate interface {
	// Name identifies the gate in reasons and metrics.
	Name() string
	// Inputs returns extra informers whose changes should re-evaluate the gate.
	Inputs() []factory.Informer
	// Observe reads the resources the gate depends on. It is the only impure
	// part of a gate.
	Observe(ctx context.Context) (GateFacts, error)
	// Evaluate is pure: it reports Open, or Closed with a reason and an
	// optional time to check again.
	Evaluate(facts GateFacts, in GateContext) GateResult
}

// GateFacts is a snapshot produced by a gate's Observe and consumed only by
// the same gate's Evaluate.
type GateFacts any

// GateContext is what a gate may look at besides its own facts.
type GateContext struct {
	// Certificate is the spec being planned.
	Certificate Certificate
	// Current is the chain in the owned Secret now, leaf first.
	Current []*x509.Certificate
	// IssuerChain is the issuer Secret's tls.crt: [CA, bridges..., parents...].
	IssuerChain []*x509.Certificate
	// TrustedVia is the parsed bundle consumers use to trust the issuer.
	TrustedVia []*x509.Certificate
	// Anchor is the anchor of the chain the new certificate would carry.
	Anchor *x509.Certificate
	Now    time.Time
}

// GateResult is the outcome of evaluating a gate.
type GateResult struct {
	Gate   string
	Open   bool
	Reason string
	// RecheckAt is when to evaluate again. Zero means wait for the next input
	// change.
	RecheckAt time.Time
}

// ObservedGate pairs a gate with what its Observe returned, so facts can never
// reach the wrong gate.
type ObservedGate struct {
	Gate  Gate
	Facts GateFacts
	// Err is set when Observe failed: the gate evaluates as closed.
	Err error
}

// Evaluate evaluates the gate on its own facts. A failed Observe evaluates as
// closed.
func (o ObservedGate) Evaluate(in GateContext) GateResult {
	if o.Err != nil {
		return GateResult{Gate: o.Gate.Name(), Reason: fmt.Sprintf("cannot read inputs: %v", o.Err)}
	}
	return o.Gate.Evaluate(o.Facts, in)
}

// ObserveGates calls Observe on every gate.
func ObserveGates(ctx context.Context, gates []Gate) []ObservedGate {
	out := make([]ObservedGate, 0, len(gates))
	for _, g := range gates {
		f, err := g.Observe(ctx)
		out = append(out, ObservedGate{Gate: g, Facts: f, Err: err})
	}
	return out
}

type typedGate[F any] struct {
	name     string
	inputs   []factory.Informer
	observe  func(context.Context) (F, error)
	evaluate func(F, GateContext) GateResult
}

// NewGate builds a gate from typed functions, so gate authors never handle
// GateFacts or type assertions.
func NewGate[F any](
	name string,
	inputs []factory.Informer,
	observe func(ctx context.Context) (F, error),
	evaluate func(facts F, in GateContext) GateResult,
) Gate {
	return typedGate[F]{name: name, inputs: inputs, observe: observe, evaluate: evaluate}
}

func (g typedGate[F]) Name() string               { return g.name }
func (g typedGate[F]) Inputs() []factory.Informer { return g.inputs }

func (g typedGate[F]) Observe(ctx context.Context) (GateFacts, error) {
	f, err := g.observe(ctx)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (g typedGate[F]) Evaluate(facts GateFacts, in GateContext) GateResult {
	f, ok := facts.(F)
	if !ok {
		// Facts from another gate is a programming error: fail closed.
		return GateResult{Gate: g.name, Reason: fmt.Sprintf("internal error: unexpected facts %T", facts)}
	}
	r := g.evaluate(f, in)
	r.Gate = g.name
	return r
}

// NewContextGate builds a gate that reads only GateContext: no extra inputs,
// no facts.
func NewContextGate(name string, evaluate func(in GateContext) GateResult) Gate {
	return NewGate(name, nil,
		func(context.Context) (struct{}, error) { return struct{}{}, nil },
		func(_ struct{}, in GateContext) GateResult { return evaluate(in) },
	)
}

// MinAge computes how long an anchor must have been trusted.
type MinAge func(spec Certificate) time.Duration

// After is a fixed MinAge.
func After(d time.Duration) MinAge { return func(Certificate) time.Duration { return d } }

// FractionOfRenewAfter is f times the certificate's Lifetime.RenewAfter.
func FractionOfRenewAfter(f float64) MinAge {
	return func(c Certificate) time.Duration { return time.Duration(f * float64(c.Lifetime.RenewAfter)) }
}

// TrustSettled is open when the anchor is in the trusted bundle and its
// NotBefore plus the minimum age has passed.
func TrustSettled(minAge MinAge) Gate {
	return NewContextGate("TrustSettled", func(in GateContext) GateResult {
		var r GateResult
		if in.Anchor == nil {
			r.Reason = "no trust anchor"
			return r
		}
		name := in.Anchor.Subject.CommonName
		if !InBundle(in.Anchor, in.TrustedVia) {
			r.Reason = fmt.Sprintf("anchor %q is not in the trust bundle yet", name)
			return r // the bundle update itself will requeue the controller
		}
		need := minAge(in.Certificate)
		settledAt := in.Anchor.NotBefore.Add(need)
		if in.Now.Before(settledAt) {
			// The reason must not depend on Now: controllers deduplicate
			// waiting events and condition messages on it.
			r.Reason = fmt.Sprintf("anchor %q issued at %s, settles at %s", name, in.Anchor.NotBefore.UTC().Format(time.RFC3339), settledAt.UTC().Format(time.RFC3339))
			r.RecheckAt = settledAt
			return r
		}
		r.Open = true
		r.Reason = fmt.Sprintf("anchor %q has been trusted for at least %s", name, need)
		return r
	})
}

// BridgeAvailable is open when an unexpired bridge for the issuer chain is
// signed by a certificate consumers already trust.
func BridgeAvailable() Gate {
	return NewContextGate("BridgeAvailable", func(in GateContext) GateResult {
		var r GateResult
		// A leaf under an intermediate benefits from its root's bridge.
		for _, c := range directChain(in.IssuerChain) {
			if t := trustedBridgeIssuer(c, in.IssuerChain, in.TrustedVia, in.Now); t != nil {
				r.Open = true
				r.Reason = fmt.Sprintf("%q is bridged by %q, which consumers already trust", c.Subject.CommonName, t.Subject.CommonName)
				return r
			}
		}
		r.Reason = "no unexpired bridge to a certificate in the trust bundle"
		return r
	})
}

// trustedBridgeIssuer returns the unexpired certificate in trusted that signed
// an unexpired bridge for c found in chain, or nil if there is none: consumers
// holding trusted can then verify c's certificates through the bridge.
func trustedBridgeIssuer(c *x509.Certificate, chain, trusted []*x509.Certificate, now time.Time) *x509.Certificate {
	for _, b := range bridgesFor(c, chain) {
		if !now.Before(b.NotAfter) {
			continue
		}
		for _, t := range trusted {
			if now.Before(t.NotAfter) && bytes.Equal(b.RawIssuer, t.RawSubject) && b.CheckSignatureFrom(t) == nil {
				return t
			}
		}
	}
	return nil
}

// AnyOf is open when any child gate is open.
func AnyOf(gates ...Gate) Gate {
	return NewGate(combinedName("AnyOf", gates), unionInputs(gates),
		func(ctx context.Context) ([]ObservedGate, error) { return ObserveGates(ctx, gates), nil },
		func(children []ObservedGate, in GateContext) GateResult {
			var r GateResult
			var reasons []string
			for _, c := range children {
				cr := c.Evaluate(in)
				if cr.Open {
					return cr
				}
				reasons = append(reasons, c.Gate.Name()+": "+cr.Reason)
				r.RecheckAt = earliest(r.RecheckAt, cr.RecheckAt)
			}
			r.Reason = strings.Join(reasons, "; ")
			return r
		},
	)
}

// AllOf is open when every child gate is open.
func AllOf(gates ...Gate) Gate {
	return NewGate(combinedName("AllOf", gates), unionInputs(gates),
		func(ctx context.Context) ([]ObservedGate, error) { return ObserveGates(ctx, gates), nil },
		func(children []ObservedGate, in GateContext) GateResult {
			var r GateResult
			var reasons []string
			for _, c := range children {
				if cr := c.Evaluate(in); !cr.Open {
					reasons = append(reasons, c.Gate.Name()+": "+cr.Reason)
					r.RecheckAt = earliest(r.RecheckAt, cr.RecheckAt)
				}
			}
			if len(reasons) > 0 {
				r.Reason = strings.Join(reasons, "; ")
				return r
			}
			r.Open = true
			r.Reason = "all gates open"
			return r
		},
	)
}

func combinedName(kind string, gates []Gate) string {
	names := make([]string, 0, len(gates))
	for _, g := range gates {
		names = append(names, g.Name())
	}
	return kind + "(" + strings.Join(names, ",") + ")"
}

func unionInputs(gates []Gate) []factory.Informer {
	var out []factory.Informer
	for _, g := range gates {
		out = append(out, g.Inputs()...)
	}
	return out
}

// earliest returns the earlier of a and b, ignoring zero times.
func earliest(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero():
		return a
	case b.Before(a):
		return b
	default:
		return a
	}
}
