package sqlgen

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
)

const (
	havingMarker    = "->>having"
	namePattern     = `[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*`
	numberPattern   = `[0-9]+(?:\.[0-9]+)?`
	literalPattern  = `'(?:[A-Za-z0-9_ .-]|'')*'`
	operandPattern  = `(?:` + literalPattern + `|` + numberPattern + `|` + namePattern + `)`
	argumentPattern = `-?` + operandPattern + `(?: *- *` + operandPattern + `)*`
)

var (
	groupFunctions = []string{
		"upper", "lower", "length", "coalesce", "nullif", "trim", "abs", "round", "floor", "ceil",
	}
	groupCallRe = regexp.MustCompile(`^([A-Za-z]+) *\( *(` + argumentPattern + `) *\)$`)
	operandRe   = regexp.MustCompile(operandPattern)
	gapRe       = regexp.MustCompile(` *- *`)
	aggregateRe = regexp.MustCompile(
		`^(SUM|AVG|MAX|MIN)\((\*|"[A-Za-z_]\w*"(\."[A-Za-z_]\w*")*)\)( AS "[A-Za-z_]\w*")?$`)
)

type grouping struct {
	clause    string
	aggregate string
	op        string
	value     string
}

func (b *Builder) GroupByClause(r *http.Request) string {
	g := parseGroupBy(r.URL.Query().Get("_groupby"))
	if g.aggregate == "" {
		return g.clause
	}
	operands := operandsOf(g.op, g.value)
	for i, operand := range operands {
		if isLike(g.op) {
			operands[i] = QuoteLiteral(operand)
		} else {
			operands[i] = inlineHaving(operand)
		}
	}
	having := g.clause + " HAVING " + g.aggregate + " " + g.op
	switch {
	case operands == nil:
		return having
	case isList(g.op):
		return having + " (" + strings.Join(operands, ",") + ")"
	default:
		return having + " " + operands[0] + escapeClause(g.op)
	}
}

func (b *Builder) GroupByClauseValues(r *http.Request, _ int) (string, []any) {
	g := parseGroupBy(r.URL.Query().Get("_groupby"))
	if g.aggregate == "" {
		return g.clause, nil
	}
	c := compare(g.aggregate, g.op, g.value, bindHaving)
	return g.clause + " HAVING " + c.sql, c.args
}

func parseGroupBy(query string) grouping {
	if query == "" {
		return grouping{}
	}
	names, _, having := strings.Cut(query, havingMarker)
	fields := strings.Split(names, ",")
	for i, field := range fields {
		term, err := groupTerm(field, !having)
		if err != nil {
			return grouping{}
		}
		fields[i] = term
	}
	g := grouping{clause: "GROUP BY " + strings.Join(fields, ",")}
	params := strings.Split(query, ":")
	if !having || len(params) != 5 {
		return g
	}
	aggregate, err := aggregateCall(params[1], params[2])
	if err != nil {
		return g
	}
	op, err := queryOperator(params[3])
	if err != nil {
		return g
	}
	g.aggregate, g.op, g.value = aggregate, op, params[4]
	return g
}

func groupTerm(field string, allowCall bool) (string, error) {
	if !allowCall {
		return quoteRequestName(field)
	}
	field = strings.TrimSpace(field)
	if strings.Contains(field, "(") {
		return groupCall(field)
	}
	return quoteRequestName(field)
}

func groupCall(expr string) (string, error) {
	m := groupCallRe.FindStringSubmatch(expr)
	if m == nil || strings.Contains(expr, "--") {
		return "", invalidIdentifier(expr)
	}
	function := strings.ToLower(m[1])
	if !slices.Contains(groupFunctions, function) {
		return "", errInvalidGroupFn
	}
	argument, err := quoteOperands(m[2])
	if err != nil {
		return "", err
	}
	return function + "(" + argument + ")", nil
}

func quoteOperands(argument string) (string, error) {
	var out strings.Builder
	last := 0
	for _, span := range operandRe.FindAllStringIndex(argument, -1) {
		out.WriteString(gapRe.ReplaceAllString(argument[last:span[0]], "-"))
		last = span[1]
		operand := argument[span[0]:span[1]]
		if operand[0] == '\'' || operand[0] >= '0' && operand[0] <= '9' {
			out.WriteString(operand)
			continue
		}
		quoted, err := quoteRequestName(operand)
		if err != nil {
			return "", err
		}
		out.WriteString(quoted)
	}
	return out.String(), nil
}

func selectField(field string) (string, error) {
	if field == "*" {
		return field, nil
	}
	if table, found := strings.CutSuffix(field, ".*"); found {
		quoted, err := QuoteIdent(table)
		if err != nil {
			return "", invalidIdentifier(field)
		}
		return quoted + ".*", nil
	}
	if strings.Contains(field, ":") {
		return aliasedAggregate(field)
	}
	if aggregateRe.MatchString(field) {
		return field, nil
	}
	return quoteRequestName(field)
}

func aliasedAggregate(field string) (string, error) {
	parts := strings.Split(field, ":")
	call, err := aggregateCall(parts[0], parts[1])
	if err != nil {
		return "", err
	}
	alias := strings.ToLower(parts[0])
	if len(parts) == 3 {
		alias = parts[2]
	}
	if !ident.IsValid(alias) || strings.Contains(alias, ".") {
		return "", invalidIdentifier(alias)
	}
	return fmt.Sprintf(`%s AS "%s"`, call, alias), nil
}

func aggregateCall(function, column string) (string, error) {
	function = strings.ToUpper(function)
	switch function {
	case "SUM", "AVG", "MAX", "MIN":
	default:
		return "", fmt.Errorf("%s: %w", function, errInvalidGroupFn)
	}
	if column == "*" {
		return function + "(*)", nil
	}
	quoted, err := quoteRequestName(column)
	if err != nil {
		return "", err
	}
	return function + "(" + quoted + ")", nil
}
