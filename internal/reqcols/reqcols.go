// Package reqcols lists the column names a read request references outside
// _select, so they can be checked against the field ACL (GHSA-48r9-g6f9-x3gm,
// GHSA-r67c-j9x6-j893, GHSA-4w7f-9j4w-86gp). It reads the same positions as
// the SQL builders (WhereByRequest, _or, JoinByRequest, CountByRequest,
// groupByParts, OrderByRequest); drift tests in each adapter keep the two
// aligned.
package reqcols

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/requestcolumns"
)

// Extract returns every column named by WHERE keys, _or, _join (both ON
// operands), _count, _groupby (group columns, HAVING aggregate field,
// allowlisted function arguments) and _order, as written: bare ("ssn") or
// qualified ("employee_secret.ssn"). Duplicates are removed.
//
// A filter key or function argument that is not a valid identifier is returned
// as written, for the caller to refuse: skipping it would turn every difference
// between this parser and a builder into an ACL bypass (GHSA-4w7f-9j4w-86gp).
// In the other positions the builders apply the same identifier check to the
// same text and drop or reject the clause, so an invalid entry is skipped.
func Extract(q url.Values) []string {
	var cols []string
	seen := map[string]bool{}
	addAsWritten := func(col string) {
		col = strings.TrimSpace(col)
		if col == "" || seen[col] {
			return
		}
		seen[col] = true
		cols = append(cols, col)
	}
	add := func(col string) {
		if ident.IsValid(strings.TrimSpace(col)) {
			addAsWritten(col)
		}
	}

	for key := range q {
		if !strings.HasPrefix(key, "_") {
			addAsWritten(whereColumn(key))
		}
	}
	for _, v := range q["_or"] {
		for _, part := range SplitTopLevelOrGroup(strings.TrimSpace(v)) {
			if pos := strings.Index(part, "="); pos > 0 {
				addAsWritten(whereColumn(part[:pos]))
			}
		}
	}
	for _, clause := range q["_join"] {
		for _, col := range joinColumns(clause) {
			add(col)
		}
	}
	for _, field := range strings.Split(q.Get("_count"), ",") {
		if strings.TrimSpace(field) != "*" {
			add(field)
		}
	}
	groupCols, funcArgs := groupByColumns(q.Get("_groupby"))
	for _, col := range groupCols {
		add(col)
	}
	for _, arg := range funcArgs {
		addAsWritten(arg)
	}
	for _, field := range strings.Split(q.Get("_order"), ",") {
		add(strings.TrimPrefix(field, "-"))
	}
	return cols
}

// whereColumn is the column of a filter key: "col", "t.col", "col:tsquery",
// "col$config:tsquery", "col:vecdist" or "col->>attr:jsonb". Like
// whereKeyAndValue it reads only the first suffix and ignores any after it.
func whereColumn(key string) string {
	parts := strings.Split(key, ":")
	base := parts[0]
	if len(parts) > 1 {
		switch parts[1] {
		case "jsonb":
			base, _, _ = strings.Cut(base, "->>")
		case "tsquery":
			base, _, _ = strings.Cut(base, "$")
		}
	}
	return base
}

// JoinTargets returns the table each _join clause brings into the query. A
// target with more than two parts keeps its whole name, as Postgres quotes it.
// A clause whose shape or target joinClauseSQL rejects names no table.
func JoinTargets(q url.Values) []requestcolumns.JoinTarget {
	var targets []requestcolumns.JoinTarget
	for _, clause := range q["_join"] {
		args := strings.Split(clause, ":")
		if len(args) != 5 || !ident.IsValid(args[1]) {
			continue
		}
		target := requestcolumns.JoinTarget{Table: args[1]}
		if schema, table, ok := strings.Cut(args[1], "."); ok && !strings.Contains(table, ".") {
			target = requestcolumns.JoinTarget{Schema: schema, Table: table}
		}
		targets = append(targets, target)
	}
	return targets
}

// AggregateColumn returns the column a _select aggregate reads, in the request
// form "fn:col[:alias]" or the normalized form FN("t"."col"), with either quote
// style. It returns "" for a plain field and for "*", and the field as written
// when its column cannot be read.
func AggregateColumn(field string) string {
	var col string
	if _, rest, ok := strings.Cut(field, ":"); ok {
		col, _, _ = strings.Cut(rest, ":")
	} else if _, rest, ok := strings.Cut(field, "("); ok {
		arg, _, closed := strings.Cut(rest, ")")
		if !closed {
			return field
		}
		col = strings.NewReplacer(`"`, "", "`", "").Replace(arg)
	} else {
		return ""
	}
	switch col {
	case "*":
		return ""
	case "":
		return field
	}
	return col
}

// joinColumns returns the two ON operands of a "type:table:t.col:op:u.col"
// _join clause. The comparison decides which rows come back, so an operand
// reveals its column just like a filter does. A clause whose shape or
// identifiers joinClauseSQL rejects names no column: it fails the whole request
// before any SQL runs.
func joinColumns(clause string) []string {
	args := strings.Split(clause, ":")
	if len(args) != 5 || !ident.IsValid(args[1]) {
		return nil
	}
	operands := []string{args[2], args[4]}
	for _, operand := range operands {
		if !ident.IsValid(operand) || strings.Count(operand, ".") != 1 {
			return nil
		}
	}
	return operands
}

// groupByColumns mirrors groupByParts: the group columns, the HAVING
// aggregate's field, and, apart, the column arguments of allowlisted functions.
func groupByColumns(groupQuery string) (cols, funcArgs []string) {
	if groupQuery == "" {
		return nil, nil
	}
	if strings.Contains(groupQuery, "->>having") {
		before, _, _ := strings.Cut(groupQuery, "->>having")
		cols = strings.Split(before, ",")
		if params := strings.Split(groupQuery, ":"); len(params) == 5 && params[2] != "*" {
			cols = append(cols, params[2])
		}
		return cols, nil
	}
	for _, field := range strings.Split(groupQuery, ",") {
		field = strings.TrimSpace(field)
		if strings.Contains(field, "(") && strings.Contains(field, ")") {
			funcArgs = append(funcArgs, funcArgColumns(field)...)
			continue
		}
		cols = append(cols, field)
	}
	return cols, funcArgs
}

// spacedDot is a qualifier dot with the blanks SQL allows around it.
var spacedDot = regexp.MustCompile(`\s*\.\s*`)

// funcArgColumns returns the column arguments of a function expression such
// as lower(ssn), date_trunc('day', created_at) or extract(year FROM ts):
// quoted literals and numbers are dropped, and for extract only the part
// after FROM names a column. An expression it cannot read in full is returned
// as written.
func funcArgColumns(expr string) []string {
	open, closing := strings.Index(expr, "("), strings.LastIndex(expr, ")")
	if open < 0 || closing <= open {
		return nil
	}
	args := expr[open+1 : closing]
	if strings.Count(args, "'")%2 != 0 {
		return []string{expr}
	}
	args = spacedDot.ReplaceAllString(stripQuoted(args), ".")
	tokens := strings.FieldsFunc(args, func(r rune) bool {
		return r != '_' && r != '.' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if strings.EqualFold(strings.TrimSpace(expr[:open]), "extract") {
		for i, tok := range tokens {
			if strings.EqualFold(tok, "from") {
				tokens = tokens[i+1:]
				break
			}
		}
	}
	var cols []string
	for _, tok := range tokens {
		if ident.IsValid(tok) {
			cols = append(cols, tok)
			continue
		}
		if _, err := strconv.ParseFloat(tok, 64); err != nil {
			return []string{expr}
		}
	}
	return cols
}

// stripQuoted blanks out single-quoted literals so their words are not read
// as columns.
func stripQuoted(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		if r == '\'' {
			in = !in
			b.WriteRune(' ')
			continue
		}
		if in {
			b.WriteRune(' ')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// SplitTopLevelOrGroup splits an _or value on top-level " OR " and "||"
// separators, leaving separators inside single- or double-quoted values alone.
// It is the same algorithm as the adapters' splitTopLevelOrGroup.
func SplitTopLevelOrGroup(v string) []string {
	parts := make([]string, 0)
	var current strings.Builder
	inSingle, inDouble := false, false

	flush := func() {
		if part := strings.TrimSpace(current.String()); part != "" {
			parts = append(parts, part)
		}
		current.Reset()
	}

	for i := 0; i < len(v); {
		ch := v[i]
		switch {
		case inSingle || inDouble:
			quote := byte('\'')
			if inDouble {
				quote = '"'
			}
			current.WriteByte(ch)
			if ch == quote {
				if i+1 < len(v) && v[i+1] == quote {
					current.WriteByte(v[i+1])
					i += 2
					continue
				}
				inSingle, inDouble = false, false
			}
			i++
		case i+1 < len(v) && ch == '|' && v[i+1] == '|':
			flush()
			i += 2
		case ch == '\'':
			inSingle = true
			current.WriteByte(ch)
			i++
		case ch == '"':
			inDouble = true
			current.WriteByte(ch)
			i++
		case isOrSeparator(v, i):
			flush()
			i += 2
			for i < len(v) && unicode.IsSpace(rune(v[i])) {
				i++
			}
		default:
			current.WriteByte(ch)
			i++
		}
	}
	flush()
	return parts
}

func isOrSeparator(v string, i int) bool {
	return i+2 < len(v) &&
		strings.EqualFold(v[i:i+2], "OR") &&
		(i == 0 || unicode.IsSpace(rune(v[i-1]))) &&
		unicode.IsSpace(rune(v[i+2]))
}
