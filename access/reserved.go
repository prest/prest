package access

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/prest/prest/v2/config"
)

const (
	defaultQueriesTable = "prest_queries"
	defaultAuthTable    = "prest_users"

	sequenceSuffix         = "_seq"
	truncatedSequenceMin   = 57
	truncatedTablePrefixLo = 24
)

// ErrReservedTable is returned when a data-plane request names one of pREST's
// own control-plane tables, directly or through a _join.
var ErrReservedTable = errors.New("table is reserved for pREST internal use")

var (
	systemSchemaNames    = []string{"information_schema", "mysql", "performance_schema", "sys", "timescaledb_information", "timescaledb_experimental"}
	systemSchemaPrefixes = []string{"pg_", "_timescaledb_"}
)

// ReservedTable reports whether table is one of pREST's own control-plane
// tables (stored queries, auth users). Matching is by name only, case-insensitive,
// in any schema: an unqualified _join target resolves through search_path, and
// MCP checks run against the default adapter's config, so a schema-qualified match
// could be sidestepped. These tables are never reachable from data-plane routes,
// whatever access.restrict or ignore_table say (GHSA-2x9q-r7j9-g85f).
func ReservedTable(cfg *config.Prest, table string) bool {
	if table == "" {
		return false
	}
	names := []string{defaultQueriesTable, defaultAuthTable}
	if cfg != nil {
		names = append(names, cfg.QueriesConf.Table, cfg.AuthTable)
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		if strings.EqualFold(name, table) || implicitSequenceOf(name, table) || truncatedSequenceOf(name, table) {
			return true
		}
	}
	return false
}

func SystemSchema(schema string) bool {
	for _, name := range systemSchemaNames {
		if strings.EqualFold(schema, name) {
			return true
		}
	}
	for _, prefix := range systemSchemaPrefixes {
		if len(schema) >= len(prefix) && strings.EqualFold(schema[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

func implicitSequenceOf(name, table string) bool {
	if len(table) <= len(name)+1 || table[len(name)] != '_' || !strings.EqualFold(table[:len(name)], name) {
		return false
	}
	column, ok := trimSequenceLabel(table[len(name)+1:])
	return ok && column != ""
}

func truncatedSequenceOf(name, table string) bool {
	if len(table) < truncatedSequenceMin {
		return false
	}
	if _, ok := trimSequenceLabel(table); !ok {
		return false
	}
	for m := min(len(name), truncatedTablePrefixLo); m <= len(name); m++ {
		if m < len(name) && !utf8.RuneStart(name[m]) {
			continue
		}
		if m < len(table) && table[m] == '_' && strings.EqualFold(table[:m], name[:m]) {
			return true
		}
	}
	return false
}

func trimSequenceLabel(s string) (string, bool) {
	s = strings.TrimRight(s, "0123456789")
	if len(s) < len(sequenceSuffix) || !strings.EqualFold(s[len(s)-len(sequenceSuffix):], sequenceSuffix) {
		return "", false
	}
	return s[:len(s)-len(sequenceSuffix)], true
}
