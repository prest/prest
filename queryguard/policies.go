package queryguard

type Policies struct {
	Default   Policy
	Databases map[string]Policy
}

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
