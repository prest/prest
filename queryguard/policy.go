package queryguard

import "strings"

type Policy struct {
	RejectSeqScan         bool
	RejectParallelSeqScan bool
	MaxCost               float64
	MaxRows               float64
	RequireIndexUsage     bool
	MaxJoins              int
	AllowTables           []string
}

func (p Policy) IsZero() bool {
	return !p.RejectSeqScan &&
		!p.RejectParallelSeqScan &&
		!p.RequireIndexUsage &&
		p.MaxCost <= 0 &&
		p.MaxRows <= 0 &&
		p.MaxJoins <= 0
}

func (p Policy) allowSet() map[string]struct{} {
	if len(p.AllowTables) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(p.AllowTables))
	for _, table := range p.AllowTables {
		table = strings.ToLower(strings.TrimSpace(table))
		if table == "" {
			continue
		}
		set[table] = struct{}{}
	}
	return set
}
