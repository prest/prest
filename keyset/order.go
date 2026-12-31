package keyset

import (
	"slices"
	"strings"
)

func (t Table) Order(raw, table string) (order []Term, ok bool) {
	if len(t.Key) == 0 || (raw == "" && t.Unordered) {
		return nil, false
	}
	var terms []Term
	if raw != "" {
		for field := range strings.SplitSeq(raw, ",") {
			term, valid := parseTerm(field, table)
			if !valid {
				return nil, false
			}
			terms = append(terms, term)
		}
	}
	for _, column := range t.Key {
		terms = append(terms, Term{Column: column})
	}
	for _, term := range terms {
		if _, usable := t.Columns[term.Column]; !usable {
			return nil, false
		}
		if termOf(order, term.Column) >= 0 {
			continue
		}
		if len(order) == MaxTerms {
			return nil, false
		}
		order = append(order, term)
	}
	return order, true
}

func (t Table) Positions(order []Term, p Position) bool {
	if len(t.Key) == 0 || len(p) != len(order) {
		return false
	}
	for _, column := range t.Key {
		if i := termOf(order, column); i < 0 || p[i] == nil {
			return false
		}
	}
	return true
}

func parseTerm(field, table string) (Term, bool) {
	name, desc := strings.CutPrefix(field, "-")
	if qualifier, column, qualified := strings.Cut(name, "."); qualified {
		if qualifier != table || strings.Contains(column, ".") {
			return Term{}, false
		}
		name = column
	}
	return Term{Column: name, Desc: desc}, true
}

func termOf(order []Term, column string) int {
	return slices.IndexFunc(order, func(t Term) bool { return t.Column == column })
}
