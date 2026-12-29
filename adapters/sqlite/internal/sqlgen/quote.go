package sqlgen

import (
	"fmt"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
)

func (b *Builder) QuoteIdentifier(name string) (string, error) { return QuoteIdent(name) }

func (b *Builder) Placeholder(int) string { return "?" }

func QuoteIdent(name string) (string, error) {
	parts := strings.Split(name, ".")
	for i, part := range parts {
		if !ident.IsSafeSegment(part) {
			return "", invalidIdentifier(name)
		}
		parts[i] = `"` + part + `"`
	}
	return strings.Join(parts, "."), nil
}

func QuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func TableRef(schema, table string) string {
	return quoteSegment(schema) + "." + quoteSegment(table)
}

func quoteSegment(name string) string {
	if !ident.IsSafeSegment(name) {
		return `""`
	}
	return `"` + name + `"`
}

func quoteRequestName(name string) (string, error) {
	if !ident.IsValid(name) {
		return "", invalidIdentifier(name)
	}
	return QuoteIdent(name)
}

func invalidIdentifier(name string) error {
	return fmt.Errorf("%s: %w", name, errInvalidIdentifier)
}
