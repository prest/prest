package catalog

import (
	"regexp"
	"slices"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/keyset"
)

const (
	KeyColumns = `
SELECT c.name, c.type, c.pk, c."notnull", t.wr, CASE c.cid WHEN 0 THEN s.sql ELSE '' END
FROM pragma_table_list(?) AS t
JOIN pragma_table_xinfo(t.name, 'main') AS c
JOIN main.sqlite_schema AS s ON s.type = 'table' AND s.name = t.name
WHERE t.schema = 'main' AND t.type = 'table' AND t.schema = ? AND c.hidden <> 1
ORDER BY c.cid`

	affinityInteger = "INTEGER"
	affinityReal    = "REAL"

	sqlName = `(?:\w+|"[^"]+"|\x60[^\x60]+\x60|\[[^\]]+\])`
	sqlGap  = `(?:[\s\x{feff}]|--[^\n]*\n|/\*.*?\*/)`
)

var (
	rowIDAlias  = regexp.MustCompile(`(?i)^CREATE TABLE ` + sqlName + `\s*\(\s*` + sqlName + `\s+INTEGER\s+PRIMARY\s+KEY(?:\s+AUTOINCREMENT)?\s*[,)]`)
	collatedKey = regexp.MustCompile(`(?is)\bkey` + sqlGap + `*\(.*collate`)
)

type KeyColumn struct {
	Name, Type string
	KeyRank    int
	NotNull    bool
}

func KeysetTable(ddl string, withoutRowID bool, columns []KeyColumn) keyset.Table {
	parts := slices.DeleteFunc(slices.Clone(columns), func(c KeyColumn) bool { return c.KeyRank == 0 })
	slices.SortFunc(parts, func(a, b KeyColumn) int { return a.KeyRank - b.KeyRank })
	if len(parts) == 0 || !sharesCollation(ddl, parts) {
		return keyset.Table{}
	}
	alias := !withoutRowID && rowIDAlias.MatchString(ddl)
	table := keyset.Table{Columns: map[string]keyset.Column{}}
	for _, c := range columns {
		kind := affinity(c.Type)
		if kind == affinityReal || strings.Contains(strings.ToUpper(c.Type), "JSON") || !ident.IsSafeSegment(c.Name) {
			continue
		}
		table.Columns[c.Name] = keyset.Column{Kind: kind, Nullable: !c.NotNull && (!alias || c.KeyRank == 0)}
	}
	for _, c := range parts {
		if _, usable := table.Columns[c.Name]; !usable {
			return keyset.Table{}
		}
		table.Key = append(table.Key, c.Name)
	}
	return table
}

func sharesCollation(ddl string, key []KeyColumn) bool {
	if !strings.Contains(strings.ToLower(ddl), "collate") {
		return true
	}
	return !collatedKey.MatchString(ddl) &&
		!slices.ContainsFunc(key, func(c KeyColumn) bool { return affinity(c.Type) != affinityInteger })
}

func affinity(declared string) string {
	declared = strings.ToUpper(declared)
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(declared, part) })
	}
	switch {
	case has("INT"):
		return affinityInteger
	case has("CHAR", "CLOB", "TEXT"):
		return "TEXT"
	case declared == "" || has("BLOB"):
		return "BLOB"
	case has("REAL", "FLOA", "DOUB"):
		return affinityReal
	default:
		return "NUMERIC"
	}
}
