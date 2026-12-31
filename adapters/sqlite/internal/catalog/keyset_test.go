package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/keyset"
)

func TestKeysetTable(t *testing.T) {
	t.Parallel()
	id := KeyColumn{Name: "id", Type: "INTEGER", KeyRank: 1}
	text := func(name string, rank int) KeyColumn { return KeyColumn{Name: name, Type: "TEXT", KeyRank: rank} }
	integer := func(nullable bool) keyset.Column { return keyset.Column{Kind: "INTEGER", Nullable: nullable} }
	tests := map[string]struct {
		ddl          string
		withoutRowID bool
		columns      []KeyColumn
		want         keyset.Table
	}{
		"a rowid alias holds no NULL": {
			ddl:     `CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT UNIQUE, description TEXT NOT NULL)`,
			columns: []KeyColumn{id, text("name", 0), {Name: "description", Type: "TEXT", NotNull: true}},
			want: keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{
				"id": integer(false), "name": {Kind: "TEXT", Nullable: true}, "description": {Kind: "TEXT"},
			}},
		},
		"INT is not the rowid": {
			ddl:     `CREATE TABLE t(id INT PRIMARY KEY)`,
			columns: []KeyColumn{{Name: "id", Type: "INT", KeyRank: 1}},
			want:    keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{"id": integer(true)}},
		},
		"a text key can hold NULL": {
			ddl:     `CREATE TABLE t(code TEXT PRIMARY KEY)`,
			columns: []KeyColumn{text("code", 1)},
			want:    keyset.Table{Key: []string{"code"}, Columns: map[string]keyset.Column{"code": {Kind: "TEXT", Nullable: true}}},
		},
		"a WITHOUT ROWID key is declared not null": {
			ddl:          `CREATE TABLE t(code TEXT PRIMARY KEY) WITHOUT ROWID`,
			withoutRowID: true,
			columns:      []KeyColumn{{Name: "code", Type: "TEXT", KeyRank: 1, NotNull: true}},
			want:         keyset.Table{Key: []string{"code"}, Columns: map[string]keyset.Column{"code": {Kind: "TEXT"}}},
		},
		"without a rowid there is no alias": {
			withoutRowID: true,
			columns:      []KeyColumn{id},
			want:         keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{"id": integer(true)}},
		},
		"a composite key keeps the key order": {
			ddl: `CREATE TABLE t(b INTEGER, x, a INTEGER, PRIMARY KEY(a, b))`,
			columns: []KeyColumn{
				{Name: "b", Type: "INTEGER", KeyRank: 2}, {Name: "x"}, {Name: "a", Type: "INTEGER", KeyRank: 1},
			},
			want: keyset.Table{Key: []string{"a", "b"}, Columns: map[string]keyset.Column{
				"a": integer(true), "b": integer(true), "x": {Kind: "BLOB", Nullable: true},
			}},
		},
		"unusable columns are left out and the key stays": {
			ddl: `CREATE TABLE t(id INTEGER PRIMARY KEY, a REAL, b double precision, c FLOAT, d jsonb, "e.f" TEXT, g DECIMAL(10,2), h "FLOATING POINT")`,
			columns: []KeyColumn{
				id, {Name: "a", Type: "REAL"}, {Name: "b", Type: "double precision"}, {Name: "c", Type: "FLOAT"},
				{Name: "d", Type: "jsonb"}, {Name: "e.f", Type: "TEXT"}, {Name: "g", Type: "DECIMAL(10,2)"}, {Name: "h", Type: "FLOATING POINT"},
			},
			want: keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{
				"id": integer(false), "g": {Kind: "NUMERIC", Nullable: true}, "h": integer(true),
			}},
		},
		"a collation elsewhere does not matter to an integer key": {
			ddl:     `CREATE TABLE t(id INTEGER PRIMARY KEY, name TEXT collate nocase)`,
			columns: []KeyColumn{id, text("name", 0)},
			want: keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{
				"id": integer(false), "name": {Kind: "TEXT", Nullable: true},
			}},
		},
		"a collation and a text key give no key": {
			ddl:     `CREATE TABLE t(code TEXT COLLATE NOCASE, PRIMARY KEY(code COLLATE BINARY))`,
			columns: []KeyColumn{text("code", 1)},
		},
		"a collation inside the key clause gives no key": {
			ddl:     `CREATE TABLE t(code INT COLLATE NOCASE, PRIMARY KEY (code COLLATE BINARY))`,
			columns: []KeyColumn{{Name: "code", Type: "INT", KeyRank: 1}},
		},
		"a REAL key gives no key": {
			ddl:     `CREATE TABLE t(at REAL PRIMARY KEY, id INTEGER)`,
			columns: []KeyColumn{{Name: "at", Type: "REAL", KeyRank: 1}, {Name: "id", Type: "INTEGER"}},
		},
		"no primary key gives no key": {
			ddl:     `CREATE TABLE t(id INTEGER)`,
			columns: []KeyColumn{{Name: "id", Type: "INTEGER"}},
		},
		"no column gives no key": {},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, KeysetTable(tc.ddl, tc.withoutRowID, tc.columns))
		})
	}
}

// Only one written form proves the rowid alias. Every other shape is nullable:
// a wrong "nullable" is slow, a wrong "not nullable" loses the NULL rows.
func TestKeysetTableRowIDAlias(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		ddl   string
		alias bool
	}{
		"plain":                      {"CREATE TABLE t(id INTEGER PRIMARY KEY, a)", true},
		"only column":                {"CREATE TABLE t (id INTEGER PRIMARY KEY)", true},
		"other case and lines":       {"CREATE TABLE t(\n  id integer\n  primary key ,\n a)", true},
		"autoincrement":              {"CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, a)", true},
		"double quotes":              {`CREATE TABLE "my t"("id" INTEGER PRIMARY KEY, a)`, true},
		"backticks":                  {"CREATE TABLE `t`(`id` INTEGER PRIMARY KEY, a)", true},
		"brackets":                   {"CREATE TABLE [t]([id] INTEGER PRIMARY KEY, a)", true},
		"another column named so":    {"CREATE TABLE t(id INTEGER PRIMARY KEY, key TEXT, desc_ TEXT UNIQUE)", true},
		"repeated key column":        {"CREATE TABLE t(id INTEGER, PRIMARY KEY(id, id))", false},
		"repeated, other direction":  {"CREATE TABLE t(id INTEGER, PRIMARY KEY(id, id DESC))", false},
		"table constraint":           {"CREATE TABLE t(id INTEGER, PRIMARY KEY(id))", false},
		"descending":                 {"CREATE TABLE t(id INTEGER PRIMARY KEY DESC, a)", false},
		"descending after a comment": {"CREATE TABLE t(id INTEGER PRIMARY KEY/* , */ -- ,\n DESC, a)", false},
		"form inside a name":         {`CREATE TABLE t("id INTEGER PRIMARY KEY," INTEGER, id INTEGER, PRIMARY KEY(id, id))`, false},
		"form inside a table name":   {`CREATE TABLE "CREATE TABLE t(id INTEGER PRIMARY KEY,"(id INTEGER, PRIMARY KEY(id, id))`, false},
		"form inside a default":      {"CREATE TABLE t(id INTEGER DEFAULT 'CREATE TABLE t(id INTEGER PRIMARY KEY,', PRIMARY KEY(id, id))", false},
		"form inside a comment":      {"CREATE TABLE t(/*\nCREATE TABLE t(id INTEGER PRIMARY KEY,*/ id INTEGER, PRIMARY KEY(id, id))", false},
		"no text":                    {"", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := KeysetTable(tc.ddl, false, []KeyColumn{{Name: "id", Type: "INTEGER", KeyRank: 1}})
			require.Equal(t, keyset.Table{Key: []string{"id"}, Columns: map[string]keyset.Column{
				"id": {Kind: "INTEGER", Nullable: !tc.alias},
			}}, got)
		})
	}
}
