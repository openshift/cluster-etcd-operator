package certlifecycle

// MetadataMode controls whether a controller reconciles the ownership
// metadata of its object.
type MetadataMode int

const (
	// Reconcile keeps ownership metadata current. It is the zero value.
	Reconcile MetadataMode = iota
	// Preserve leaves existing metadata untouched.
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
// existing metadata is preserved.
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
