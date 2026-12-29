package sqlgen

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
)

func (b *Builder) JoinByRequest(r *http.Request) ([]string, error) {
	return b.JoinByRequestInSchema(r, "")
}

func (b *Builder) JoinByRequestInSchema(r *http.Request, schema string) ([]string, error) {
	var joins []string
	joined := map[string]bool{}
	for _, clause := range r.URL.Query()["_join"] {
		if clause == "" {
			continue
		}
		join, table, err := joinClause(clause, schema)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(table)
		if joined[key] {
			return nil, fmt.Errorf("table %q is joined more than once: %w", table, errInvalidJoin)
		}
		joined[key] = true
		joins = append(joins, join)
	}
	return joins, nil
}

func joinClause(clause, schema string) (join, table string, err error) {
	args := strings.Split(clause, ":")
	if len(args) != 5 {
		return "", "", errJoinArgs
	}
	kind := strings.ToUpper(args[0])
	switch kind {
	case "INNER", "LEFT", "RIGHT", "FULL", "CROSS":
	default:
		return "", "", errInvalidJoin
	}
	target, table, err := joinTarget(args[1], schema)
	if err != nil {
		return "", "", err
	}
	left, err := joinOperand(args[2])
	if err != nil {
		return "", "", err
	}
	op, err := queryOperator(args[3])
	if err != nil {
		return "", "", err
	}
	if isList(op) || !takesValue(op) {
		return "", "", errInvalidJoin
	}
	right, err := joinOperand(args[4])
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf(" %s JOIN %s ON %s %s %s%s ", kind, target, left, op, right, escapeClause(op)), table, nil
}

func joinTarget(name, schema string) (target, table string, err error) {
	parts := strings.Split(name, ".")
	if len(parts) > 2 || !ident.IsValid(name) {
		return "", "", invalidIdentifier(name)
	}
	if target, err = QuoteIdent(name); err != nil {
		return "", "", err
	}
	if len(parts) == 2 || schema == "" {
		return target, parts[len(parts)-1], nil
	}
	qualifier, err := QuoteIdent(schema)
	if err != nil {
		return "", "", err
	}
	return qualifier + "." + target, name, nil
}

func joinOperand(name string) (string, error) {
	quoted, err := quoteRequestName(name)
	if err != nil {
		return "", err
	}
	if strings.Count(name, ".") != 1 {
		return "", errInvalidJoin
	}
	return quoted, nil
}
