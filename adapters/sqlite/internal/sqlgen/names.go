package sqlgen

import (
	"slices"
	"strings"
)

var tableFunctions = []string{
	"json_each", "json_tree", "jsonb_each", "jsonb_tree",
	"generate_series", "dbstat", "bytecode", "tables_used",
}

const byteOrderMark = "\ufeff"

func InternalTable(name string) bool {
	name = strings.ToLower(name[strings.LastIndexByte(name, '.')+1:])
	return strings.HasPrefix(name, "sqlite_") ||
		strings.HasPrefix(name, "pragma_") ||
		slices.Contains(tableFunctions, name)
}

func LeadingKeyword(query string) string {
	word, rest := nextWord(query)
	if word != "EXPLAIN" {
		return word
	}
	word, rest = nextWord(rest)
	if word != "QUERY" {
		return word
	}
	if plan, after := nextWord(rest); plan == "PLAN" {
		word, _ = nextWord(after)
	}
	return word
}

func nextWord(s string) (word, rest string) {
	s = skipGaps(s)
	end := 0
	for end < len(s) && isWordByte(s[end]) {
		end++
	}
	return strings.ToUpper(s[:end]), s[end:]
}

func isWordByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func skipGaps(s string) string {
	for {
		trimmed := strings.TrimLeft(s, " \t\n\v\f\r;"+byteOrderMark)
		switch {
		case strings.HasPrefix(trimmed, "--"):
			_, trimmed, _ = strings.Cut(trimmed, "\n")
		case strings.HasPrefix(trimmed, "/*"):
			_, trimmed, _ = strings.Cut(trimmed[2:], "*/")
		default:
			return trimmed
		}
		s = trimmed
	}
}
