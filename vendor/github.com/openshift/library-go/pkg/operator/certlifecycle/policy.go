package certlifecycle

// MetadataMode controls whether a controller changes the metadata of an
// object that already exists. An object a controller creates (including one
// it deletes and recreates to change its type) carries the full
// CertificateMetadata, labels and annotations, in every mode.
type MetadataMode int

const (
	// Reconcile keeps the labels and annotations of CertificateMetadata
	// current on the existing object, merging them over what is there. It is
	// the zero value.
	Reconcile MetadataMode = iota
	// Preserve never changes the metadata of an existing object, except that
	// a certificate written into it updates the annotations that describe
	// that certificate (not-before, not-after, issuer and hostnames).
	// Ownership annotations, the refresh period and labels are left as they
	// are.
	Preserve
)

// Policy decides why a certificate is reissued and when it is safe to issue.
type Policy struct {
	Triggers []Trigger
	Gates    []Gate
	Metadata MetadataMode
}

// Routine is the default policy: reissue when due, near expiry or drifted,
// once the new trust anchor is safe to rely on.
func Routine() Policy {
	return Policy{
		Triggers: []Trigger{Due(), NearExpiry(0.8), KeyDrift(), SubjectDrift(), IssuerChanged()},
		Gates:    []Gate{AnyOf(BridgeAvailable(), TrustSettled(FractionOfRenewAfter(0.1)))},
		Metadata: Reconcile,
	}
}

// Recovery acts only on unusable certificates: no triggers, no gates, and
// the metadata of an existing Secret is preserved (see Preserve).
func Recovery() Policy {
	return Policy{Metadata: Preserve}
}

// With returns a copy of p with the triggers appended.
func (p Policy) With(t ...Trigger) Policy {
	out := p
	out.Triggers = append(append([]Trigger(nil), p.Triggers...), t...)
	return out
}

// Without returns a copy of p without the triggers whose Name matches any of t.
func (p Policy) Without(t ...Trigger) Policy {
	drop := make(map[string]bool, len(t))
	for _, x := range t {
		drop[x.Name()] = true
	}
	out := p
	out.Triggers = nil
	for _, x := range p.Triggers {
		if !drop[x.Name()] {
			out.Triggers = append(out.Triggers, x)
		}
	}
	return out
}

// GatedBy returns a copy of p whose complete gate list is g.
func (p Policy) GatedBy(g ...Gate) Policy {
	out := p
	out.Gates = append([]Gate(nil), g...)
	return out
}
