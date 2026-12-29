package sqlgen

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/internal/reqcols"
)

var operatorRe = regexp.MustCompile(`^\$([a-z]+)(?:\.|$)`)

var jsonBooleanTests = map[string]string{
	"IS TRUE":      "= 'true'",
	"IS FALSE":     "= 'false'",
	"IS NOT TRUE":  "IS NOT 'true'",
	"IS NOT FALSE": "IS NOT 'false'",
}

type condition struct {
	sql  string
	args []any
}

func (b *Builder) WhereByRequest(r *http.Request, _ int) (string, []any, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", nil, fmt.Errorf("invalid query string: %w", err)
	}
	var clauses []string
	var args []any
	for _, key := range slices.Sorted(maps.Keys(query)) {
		if strings.HasPrefix(key, "_") {
			continue
		}
		for _, value := range query[key] {
			c, err := filter(key, value)
			if err != nil {
				return "", nil, err
			}
			clauses = append(clauses, c.sql)
			args = append(args, c.args...)
		}
	}
	var alternatives []string
	for _, group := range query["_or"] {
		parts := reqcols.SplitTopLevelOrGroup(group)
		if len(parts) == 0 {
			return "", nil, errInvalidOr
		}
		for _, part := range parts {
			key, value, found := strings.Cut(part, "=")
			if !found {
				return "", nil, errInvalidOr
			}
			c, err := filter(key, value)
			if err != nil {
				return "", nil, err
			}
			alternatives = append(alternatives, c.sql)
			args = append(args, c.args...)
		}
	}
	if len(alternatives) > 0 {
		clauses = append(clauses, "("+strings.Join(alternatives, " OR ")+")")
	}
	return strings.Join(clauses, " AND "), args, nil
}

func filter(key, raw string) (condition, error) {
	if raw == "" {
		return condition{}, errInvalidOperator
	}
	rawOp, value := "$eq", raw
	if m := operatorRe.FindStringSubmatch(raw); m != nil {
		rawOp, value = "$"+m[1], raw[len(m[0]):]
	}
	if parts := strings.Split(key, ":"); len(parts) > 1 {
		return typedFilter(parts[0], parts[1], rawOp, value)
	}
	column, err := quoteRequestName(key)
	if err != nil {
		return condition{}, err
	}
	op, err := queryOperator(rawOp)
	if err != nil {
		return condition{}, err
	}
	return compare(column, op, value, bindFilter), nil
}

func typedFilter(field, suffix, rawOp, value string) (condition, error) {
	switch suffix {
	case "jsonb":
		return jsonFilter(field, rawOp, value)
	case "tsquery", "vecdist":
		return condition{}, errUnsupported
	}
	if !ident.IsValid(field) {
		return condition{}, invalidIdentifier(field)
	}
	return condition{}, fmt.Errorf("unknown type suffix: %s", suffix)
}

func jsonFilter(field, rawOp, value string) (condition, error) {
	parts := strings.Split(field, "->>")
	if len(parts) != 2 || !ident.IsValid(parts[1]) {
		return condition{}, invalidIdentifier(field)
	}
	column, err := quoteRequestName(parts[0])
	if err != nil {
		return condition{}, err
	}
	op, err := queryOperator(rawOp)
	if err != nil {
		return condition{}, err
	}
	path := "'$." + parts[1] + "'"
	extracted := column + "->>" + path
	if op == "IS NULL" || op == "IS NOT NULL" {
		return condition{sql: extracted + " " + op}, nil
	}
	text := "CASE json_type(" + column + ", " + path + ") WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST(" + extracted + " AS TEXT) END"
	if test, ok := jsonBooleanTests[op]; ok {
		return condition{sql: text + " " + test}, nil
	}
	return compare(text, op, value, bindText), nil
}

func compare(left, op, value string, bind func(string) any) condition {
	operands := operandsOf(op, value)
	if operands == nil {
		return condition{sql: left + " " + op}
	}
	if isLike(op) {
		bind = bindText
	}
	args := make([]any, len(operands))
	for i, operand := range operands {
		args[i] = bind(operand)
	}
	right := "?"
	if isList(op) {
		right = placeholders(len(operands))
	}
	return condition{sql: left + " " + op + " " + right + escapeClause(op), args: args}
}

func operandsOf(op, value string) []string {
	switch {
	case !takesValue(op):
		return nil
	case isList(op):
		return strings.Split(value, ",")
	case isLike(op):
		return []string{likePattern(value)}
	default:
		return []string{value}
	}
}

func likePattern(pattern string) string {
	unescaped := strings.TrimRight(pattern, `\`)
	if (len(pattern)-len(unescaped))%2 == 1 {
		return pattern + `\`
	}
	return pattern
}

func escapeClause(op string) string {
	if isLike(op) {
		return ` ESCAPE '\'`
	}
	return ""
}

func takesValue(op string) bool { return !strings.HasPrefix(op, "IS ") }

func isList(op string) bool { return op == "IN" || op == "NOT IN" }

func isLike(op string) bool { return op == "LIKE" || op == "NOT LIKE" }

func queryOperator(raw string) (string, error) {
	switch strings.NewReplacer("$", "", " ", "").Replace(raw) {
	case "eq":
		return "=", nil
	case "ne":
		return "!=", nil
	case "gt":
		return ">", nil
	case "gte":
		return ">=", nil
	case "lt":
		return "<", nil
	case "lte":
		return "<=", nil
	case "in", "any", "some":
		return "IN", nil
	case "nin":
		return "NOT IN", nil
	case "like", "ilike":
		return "LIKE", nil
	case "nlike", "nilike":
		return "NOT LIKE", nil
	case "null":
		return "IS NULL", nil
	case "notnull":
		return "IS NOT NULL", nil
	case "true":
		return "IS TRUE", nil
	case "nottrue":
		return "IS NOT TRUE", nil
	case "false":
		return "IS FALSE", nil
	case "notfalse":
		return "IS NOT FALSE", nil
	case "all", "contains", "tsquery", "vecdist", "ltreelanc", "ltreerdesc", "ltreematch", "ltreematchtxt":
		return "", errUnsupported
	default:
		return "", errInvalidOperator
	}
}
