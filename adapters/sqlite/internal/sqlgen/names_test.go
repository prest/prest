package sqlgen

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInternalTable(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"sqlite_master":             true,
		"SQLite_Schema":             true,
		"main.sqlite_schema":        true,
		"PRAGMA_database_list":      true,
		"main.pragma_table_xinfo":   true,
		"json_each":                 true,
		"JSON_TREE":                 true,
		"jsonb_each":                true,
		"jsonb_tree":                true,
		"Generate_Series":           true,
		"main.generate_series":      true,
		"dbstat":                    true,
		"bytecode":                  true,
		"tables_used":               true,
		"items":                     false,
		"my_sqlite_x":               false,
		"pragmatic":                 false,
		"sqlite":                    false,
		"json_each_log":             false,
		"sqlite_archive.user_items": false,
		"":                          false,
	} {
		require.Equal(t, want, InternalTable(name), name)
	}
}

func TestLeadingKeyword(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]string{
		"SELECT 1":                                 "SELECT",
		"  \t\r\n\f with x":                        "WITH",
		";BEGIN IMMEDIATE":                         "BEGIN",
		"\ufeffBEGIN IMMEDIATE":                    "BEGIN",
		"/* a */ ; -- b\n ;\ufeff/**/begin":        "BEGIN",
		"begin;":                                   "BEGIN",
		"commit--x":                                "COMMIT",
		"end/**/":                                  "END",
		"/* ; */-- PRAGMA\nvacuum":                 "VACUUM",
		"/*/ select */ attach":                     "ATTACH",
		"explain pragma query_only=on":             "PRAGMA",
		"EXPLAIN QUERY PLAN pragma query_only=on":  "PRAGMA",
		"explain/**/query\nplan--x\n;\ufeffpragma": "PRAGMA",
		"EXPLAIN":                                  "",
		"EXPLAIN QUERY PLAN":                       "",
		"explain query":                            "QUERY",
		"explain select 1":                         "SELECT",
		"":                                         "",
		"-- only a comment":                        "",
		"/* open PRAGMA":                           "",
		"(SELECT 1)":                               "",
		"-1":                                       "",
		"/ 2":                                      "",
		"pragma_x":                                 "PRAGMA_X",
	} {
		require.Equal(t, want, LeadingKeyword(query), "%q", query)
	}
}
