package queryguard

// Policies is the set of policies a guarded executor enforces: one default plus
// optional per-database overrides, keyed by database alias.
type Policies struct {
	// Default applies to every database without an override.
	Default Policy
	// Databases maps a database alias to the policy that replaces Default for it.
	Databases map[string]Policy
}

// IsZero reports whether no policy in the set enforces anything.
func (p Policies) IsZero() bool {
	if !p.Default.IsZero() {
		return false
	}
	for _, policy := range p.Databases {
		if !policy.IsZero() {
			return false
		}
	}
	return true
}
