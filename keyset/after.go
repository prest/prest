package keyset

import "strings"

type Compare struct {
	Expr                          string
	Desc, Nullable, Null, NoFloor bool
}

func After(terms []Compare, nullsLargest bool, bind func(term int) string) string {
	if len(terms) == 0 {
		return "1 = 1"
	}
	var bounds, branches []string
	if first := terms[0]; !first.NoFloor && !first.Null && !first.nullsFollow(nullsLargest) {
		bounds = append(bounds, first.Expr+first.operator()+"= "+bind(0))
	}
	for i, term := range terms {
		if term.Null && nullsLargest != term.Desc {
			continue
		}
		var parts []string
		for j, before := range terms[:i] {
			parts = append(parts, before.equal(j, bind))
		}
		parts = append(parts, term.follows(i, nullsLargest, bind))
		branches = append(branches, group(" AND ", parts))
	}
	if len(branches) == 0 {
		return "1 = 0"
	}
	return group(" AND ", append(bounds, group(" OR ", branches)))
}

func (c Compare) nullsFollow(nullsLargest bool) bool {
	return c.Nullable && nullsLargest != c.Desc
}

func (c Compare) operator() string {
	if c.Desc {
		return " <"
	}
	return " >"
}

func (c Compare) equal(term int, bind func(term int) string) string {
	if c.Null {
		return c.Expr + " IS NULL"
	}
	return c.Expr + " = " + bind(term)
}

func (c Compare) follows(term int, nullsLargest bool, bind func(term int) string) string {
	if c.Null {
		return c.Expr + " IS NOT NULL"
	}
	past := c.Expr + c.operator() + " " + bind(term)
	if c.nullsFollow(nullsLargest) {
		return group(" OR ", []string{past, c.Expr + " IS NULL"})
	}
	return past
}

func group(joiner string, parts []string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	return "(" + strings.Join(parts, joiner) + ")"
}
