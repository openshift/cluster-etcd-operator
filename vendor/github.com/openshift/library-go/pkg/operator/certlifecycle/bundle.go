package certlifecycle

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/openshift/library-go/pkg/crypto"
)

// ObservedTrustBundle is what PlanTrustBundle reads: the bundle ConfigMap
// (nil when it does not exist) and the source Secrets keyed by reference. A
// missing source is absent from the map or nil.
type ObservedTrustBundle struct {
	ConfigMap *corev1.ConfigMap
	Sources   map[ObjectRef]*corev1.Secret
}

// BundleAction is what the controller must do with the bundle ConfigMap.
type BundleAction int

const (
	// BundleKeep means the stored bundle is already correct.
	BundleKeep BundleAction = iota
	// BundleWrite means the ConfigMap must be written with TrustBundlePlan.Data.
	BundleWrite
	// BundleBlocked means no safe bundle can be computed; see Problem.
	BundleBlocked
)

// TrustBundlePlan is the result of PlanTrustBundle.
type TrustBundlePlan struct {
	// Action is what to do.
	Action BundleAction
	// Data is the PEM content for ca-bundle.crt. It is set unless Action is
	// BundleBlocked.
	Data string
	// Added lists certificates in Data that were not in the stored bundle.
	Added []*x509.Certificate
	// Removed lists certificates in the stored bundle that are not in Data.
	Removed []*x509.Certificate
	// Discarded counts the PEM blocks of the stored bundle that were dropped
	// because they are not certificates or do not parse.
	Discarded int
	// Problem explains BundleBlocked.
	Problem error
	// Deferred lists current source certificates that a RecoveryBundle left
	// out for now; see RecoveryBundleDelay.
	Deferred []*x509.Certificate
	// RecheckAt is when to plan again although no input changed: when the
	// earliest deferred certificate is due. Zero means wait for the next
	// input change.
	RecheckAt time.Time
}

// RecoveryBundleDelay is how long a RecoveryBundle leaves a missing current
// source certificate to the routine controller when consumers can already
// verify it: the stored bundle holds a certificate that signed an unexpired
// bridge for it. The delay is measured from the certificate's NotBefore and
// covers maxClockSkew between the two writers plus the routine controller's
// reaction time. Without a bridge, or once the delay has passed, recovery adds
// the certificate itself: the routine controller is either not running or the
// certificate cannot be verified any other way.
const RecoveryBundleDelay = 10 * time.Minute

// PlanTrustBundle decides the contents of a CA bundle. The result is the
// stored bundle plus the current certificate of every source, minus expired
// certificates in RoutineBundle mode, deduplicated and sorted by DER. Only
// current source certificates are ever added, so a certificate that was
// pruned is never resurrected from a source's older generations. It never
// produces an empty bundle.
//
// In RecoveryBundle mode a missing current source certificate that is
// bridged into the stored bundle and younger than RecoveryBundleDelay is left
// out (Deferred), so a routine rotation is written once, by the routine
// controller, which also prunes expired certificates in the same write.
//
// The stored bundle is parsed block by block: blocks that are not
// certificates or do not parse are dropped and counted in Discarded, and the
// valid certificates around them are kept. Discarding anything forces a
// write.
func PlanTrustBundle(spec TrustBundle, obs ObservedTrustBundle, now time.Time) TrustBundlePlan {
	if err := spec.Validate(); err != nil {
		return blockedBundle(err)
	}

	var current []*x509.Certificate
	var chains [][]*x509.Certificate
	for _, src := range spec.Trusts {
		ref := src.Secret
		secret := obs.Sources[ref]
		if secret == nil {
			return blockedBundle(fmt.Errorf("source secret %s/%s not found", ref.Namespace, ref.Name))
		}
		chain, err := ParseChain(secret.Data["tls.crt"])
		if err != nil {
			return blockedBundle(fmt.Errorf("source secret %s/%s: tls.crt: %w", ref.Namespace, ref.Name, err))
		}
		current = append(current, chain[0])
		chains = append(chains, chain)
	}

	var existing []*x509.Certificate
	var stored string
	var discarded int
	if obs.ConfigMap != nil {
		stored = obs.ConfigMap.Data[BundleDataKey]
		// A block that does not parse must not cost the bundle the valid
		// certificates around it.
		existing, discarded = parseBundle([]byte(stored))
	}

	var deferred []*x509.Certificate
	var recheckAt time.Time
	if spec.Mode == RecoveryBundle {
		var kept []*x509.Certificate
		for i, c := range current {
			due := c.NotBefore.Add(RecoveryBundleDelay)
			if !InBundle(c, existing) && now.Before(due) && trustedBridgeIssuer(c, chains[i], existing, now) != nil {
				deferred = append(deferred, c)
				recheckAt = earliest(recheckAt, due)
				continue
			}
			kept = append(kept, c)
		}
		current = kept
	}

	var final []*x509.Certificate
	for _, c := range append(append([]*x509.Certificate{}, existing...), current...) {
		if spec.Mode == RoutineBundle && !now.Before(c.NotAfter) {
			continue
		}
		if !InBundle(c, final) {
			final = append(final, c)
		}
	}
	sort.Slice(final, func(i, j int) bool { return bytes.Compare(final[i].Raw, final[j].Raw) < 0 })

	if len(final) == 0 {
		return blockedBundle(fmt.Errorf("trust bundle %q would be empty", spec.Name))
	}
	for _, c := range current {
		if !InBundle(c, final) {
			return blockedBundle(fmt.Errorf("trust bundle %q would omit a current source certificate", spec.Name))
		}
	}

	bundlePEM, err := crypto.EncodeCertificates(final...)
	if err != nil {
		return blockedBundle(fmt.Errorf("encoding trust bundle: %w", err))
	}

	plan := TrustBundlePlan{Action: BundleWrite, Data: string(bundlePEM), Discarded: discarded, Deferred: deferred, RecheckAt: recheckAt}
	if plan.Data == stored && discarded == 0 {
		plan.Action = BundleKeep
	}
	for _, c := range final {
		if !InBundle(c, existing) {
			plan.Added = append(plan.Added, c)
		}
	}
	for _, c := range existing {
		if !InBundle(c, final) {
			plan.Removed = append(plan.Removed, c)
		}
	}
	return plan
}

// parseBundle returns every CERTIFICATE block of data that parses, in order,
// and the number of blocks it discarded: blocks of other types and
// certificates that do not parse.
func parseBundle(data []byte) ([]*x509.Certificate, int) {
	var certs []*x509.Certificate
	discarded := 0
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return certs, discarded
		}
		if block.Type != "CERTIFICATE" {
			discarded++
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			discarded++
			continue
		}
		certs = append(certs, c)
	}
}

func blockedBundle(err error) TrustBundlePlan {
	return TrustBundlePlan{Action: BundleBlocked, Problem: err}
}
