package access

import (
	"testing"

	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

func TestTableAllowed(t *testing.T) {
	t.Parallel()
	cfg := &config.Prest{
		AccessConf: config.AccessConf{
			Restrict:    true,
			IgnoreTable: []string{"open"},
			Tables: []config.TablesConf{
				{Name: "items", Permissions: []string{"read"}},
				{Schema: "app", Name: "items", Permissions: []string{"read", "write"}},
				{Database: "db", Schema: "app", Name: "items", Permissions: []string{"delete"}},
			},
			Users: []config.UsersConf{{
				Name: "ada",
				Tables: []config.TablesConf{
					{Name: "items", Permissions: []string{"write"}},
				},
			}},
		},
	}

	require.True(t, TableAllowed(nil, "db", "app", "items", "read", ""))
	require.True(t, TableAllowed(cfg, "db", "app", "open", "write", ""))
	require.True(t, TableAllowed(cfg, "db", "other", "items", "read", ""))
	require.False(t, TableAllowed(cfg, "db", "app", "items", "write", ""))
	require.True(t, TableAllowed(cfg, "other", "app", "items", "write", ""))
	require.True(t, TableAllowed(cfg, "db", "app", "items", "delete", ""))
	require.False(t, TableAllowed(cfg, "db", "app", "missing", "read", ""))
	require.True(t, TableAllowed(cfg, "db", "app", "items", "write", "ada"))
	require.False(t, TableAllowed(cfg, "db", "app", "items", "delete", "ada"))
	require.False(t, TableAllowed(cfg, "db", "app", "items", "read", "ada"))
}

// S33: the serial sequence of the auth table must be denied like the table
// itself, before restrict, ignore_table or any granting rule is consulted.
func TestTableAllowedDeniesReservedSequence(t *testing.T) {
	t.Parallel()
	open := &config.Prest{AccessConf: config.AccessConf{Restrict: false}}
	granted := &config.Prest{
		AccessConf: config.AccessConf{
			Restrict:    true,
			IgnoreTable: []string{"prest_users_id_seq"},
			Tables: []config.TablesConf{
				{Name: "prest_users_id_seq", Permissions: []string{"read", "write", "delete"}},
			},
			Users: []config.UsersConf{{
				Name:   "ada",
				Tables: []config.TablesConf{{Name: "prest_users_id_seq", Permissions: []string{"read"}}},
			}},
		},
	}
	for _, op := range []string{"read", "write", "delete"} {
		require.False(t, TableAllowed(open, "db", "public", "prest_users_id_seq", op, ""), "restrict=false %s", op)
		require.False(t, TableAllowed(granted, "db", "public", "prest_users_id_seq", op, ""), "restrict=true with ignore_table and a granting rule %s", op)
		require.False(t, TableAllowed(granted, "db", "public", "prest_users_id_seq", op, "ada"), "user rule %s", op)
	}
	require.True(t, TableAllowed(open, "db", "public", "test_id_seq", "read", ""), "ordinary sequence stays open")
}

// TestTableAllowedSystemSchemaRules guards S45: under restrict=true a relation
// in a reserved schema opens only through a rule that names that schema
// exactly; schema-less rules, ignore_table and case variants do not count.
func TestTableAllowedSystemSchemaRules(t *testing.T) {
	t.Parallel()
	read := []string{"read"}
	restricted := func(ignore []string, tables []config.TablesConf, users ...config.UsersConf) *config.Prest {
		return &config.Prest{AccessConf: config.AccessConf{Restrict: true, IgnoreTable: ignore, Tables: tables, Users: users}}
	}
	cases := []struct {
		description string
		cfg         *config.Prest
		database    string
		schema      string
		table       string
		op          string
		user        string
		allowed     bool
	}{
		{"schema-less rule does not open information_schema.columns", restricted(nil, []config.TablesConf{{Name: "columns", Permissions: read}}), "db", "information_schema", "columns", "read", "", false},
		{"schema-less rule still opens public.columns", restricted(nil, []config.TablesConf{{Name: "columns", Permissions: read}}), "db", "public", "columns", "read", "", true},
		{"ignore_table does not open pg_catalog.pg_class", restricted([]string{"pg_class", "tables"}, nil), "db", "pg_catalog", "pg_class", "read", "", false},
		{"ignore_table does not open information_schema.tables", restricted([]string{"pg_class", "tables"}, nil), "db", "information_schema", "tables", "read", "", false},
		{"ignore_table still opens public.tables", restricted([]string{"pg_class", "tables"}, nil), "db", "public", "tables", "read", "", true},
		{"explicit schema rule opens read", restricted(nil, []config.TablesConf{{Schema: "information_schema", Name: "schemata", Permissions: read}}), "db", "information_schema", "schemata", "read", "", true},
		{"explicit schema rule does not open write", restricted(nil, []config.TablesConf{{Schema: "information_schema", Name: "schemata", Permissions: read}}), "db", "information_schema", "schemata", "write", "", false},
		{"explicit schema rule does not open delete", restricted(nil, []config.TablesConf{{Schema: "information_schema", Name: "schemata", Permissions: read}}), "db", "information_schema", "schemata", "delete", "", false},
		{"rule schema differing only in case does not match", restricted(nil, []config.TablesConf{{Schema: "INFORMATION_SCHEMA", Name: "schemata", Permissions: read}}), "db", "information_schema", "schemata", "read", "", false},
		{"case-variant rule beside a schema-less rule does not match", restricted(nil, []config.TablesConf{{Schema: "INFORMATION_SCHEMA", Name: "schemata", Permissions: read}, {Name: "schemata", Permissions: read}}), "db", "information_schema", "schemata", "read", "", false},
		{"database-scoped explicit rule opens its database", restricted(nil, []config.TablesConf{{Database: "db1", Schema: "pg_catalog", Name: "pg_tables", Permissions: read}}), "db1", "pg_catalog", "pg_tables", "read", "", true},
		{"database-scoped explicit rule does not open another database", restricted(nil, []config.TablesConf{{Database: "db1", Schema: "pg_catalog", Name: "pg_tables", Permissions: read}}), "db2", "pg_catalog", "pg_tables", "read", "", false},
		{"explicit user rule opens the view for that user", restricted(nil, nil, config.UsersConf{Name: "ada", Tables: []config.TablesConf{{Schema: "pg_catalog", Name: "pg_roles", Permissions: read}}}), "db", "pg_catalog", "pg_roles", "read", "ada", true},
		{"explicit user rule does not open the view for another user", restricted(nil, nil, config.UsersConf{Name: "ada", Tables: []config.TablesConf{{Schema: "pg_catalog", Name: "pg_roles", Permissions: read}}}), "db", "pg_catalog", "pg_roles", "read", "bob", false},
		{"explicit user rule does not open the view anonymously", restricted(nil, nil, config.UsersConf{Name: "ada", Tables: []config.TablesConf{{Schema: "pg_catalog", Name: "pg_roles", Permissions: read}}}), "db", "pg_catalog", "pg_roles", "read", "", false},
		{"schema-less user rule does not open the view", restricted(nil, nil, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Name: "pg_roles", Permissions: read}}}), "db", "pg_catalog", "pg_roles", "read", "eve", false},
		{"schema-less user rule lacking the op denies despite the explicit table grant", restricted(nil, []config.TablesConf{{Schema: "pg_catalog", Name: "pg_settings", Permissions: read}}, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Name: "pg_settings", Permissions: []string{}}}}), "db", "pg_catalog", "pg_settings", "read", "eve", false},
		{"schema-less user deny does not touch another user", restricted(nil, []config.TablesConf{{Schema: "pg_catalog", Name: "pg_settings", Permissions: read}}, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Name: "pg_settings", Permissions: []string{}}}}), "db", "pg_catalog", "pg_settings", "read", "bob", true},
		{"schema-less user rule lacking the op denies despite an explicit user grant", restricted(nil, nil, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Name: "pg_settings", Permissions: []string{"write"}}, {Schema: "pg_catalog", Name: "pg_settings", Permissions: read}}}), "db", "pg_catalog", "pg_settings", "read", "eve", false},
		{"schema-less user rule holding the op leaves the explicit table grant", restricted(nil, []config.TablesConf{{Schema: "pg_catalog", Name: "pg_settings", Permissions: read}}, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Name: "pg_settings", Permissions: read}}}), "db", "pg_catalog", "pg_settings", "read", "eve", true},
		{"schema-less user rule for the same database denies", restricted(nil, []config.TablesConf{{Schema: "pg_catalog", Name: "pg_settings", Permissions: read}}, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Database: "db", Name: "pg_settings", Permissions: []string{}}}}), "db", "pg_catalog", "pg_settings", "read", "eve", false},
		{"schema-less user rule for another database does not deny", restricted(nil, []config.TablesConf{{Schema: "pg_catalog", Name: "pg_settings", Permissions: read}}, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Database: "other", Name: "pg_settings", Permissions: []string{}}}}), "db", "pg_catalog", "pg_settings", "read", "eve", true},
		{"schema-less user rule for another table does not deny", restricted(nil, []config.TablesConf{{Schema: "pg_catalog", Name: "pg_settings", Permissions: read}}, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Name: "pg_roles", Permissions: []string{}}}}), "db", "pg_catalog", "pg_settings", "read", "eve", true},
		{"schema-less user deny still narrows on a public table", restricted(nil, []config.TablesConf{{Schema: "public", Name: "items", Permissions: read}}, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Name: "items", Permissions: []string{}}}}), "db", "public", "items", "read", "eve", false},
		{"explicit user rule replaces the explicit table rule", restricted(nil, []config.TablesConf{{Schema: "pg_catalog", Name: "pg_settings", Permissions: read}}, config.UsersConf{Name: "eve", Tables: []config.TablesConf{{Schema: "pg_catalog", Name: "pg_settings", Permissions: []string{"write"}}}}), "db", "pg_catalog", "pg_settings", "read", "eve", false},
	}
	for _, tc := range cases {
		got := TableAllowed(tc.cfg, tc.database, tc.schema, tc.table, tc.op, tc.user)
		require.Equal(t, tc.allowed, got, tc.description)
	}
}

// TestTableAllowedSystemSchemaUnderExpose guards S46: a reserved-schema
// relation opens only when restrict=true, an explicit rule names it and the
// expose section allows table listing.
func TestTableAllowedSystemSchemaUnderExpose(t *testing.T) {
	t.Parallel()
	build := func(restrict bool, expose config.ExposeConf) *config.Prest {
		return &config.Prest{
			AccessConf: config.AccessConf{
				Restrict: restrict,
				Tables:   []config.TablesConf{{Schema: "pg_catalog", Name: "pg_class", Permissions: []string{"read"}}},
			},
			ExposeConf: expose,
		}
	}
	hidden := config.ExposeConf{Enabled: true, TableListing: false}
	listed := config.ExposeConf{Enabled: true, TableListing: true}
	disabled := config.ExposeConf{Enabled: false}

	require.False(t, TableAllowed(build(true, hidden), "db", "pg_catalog", "pg_class", "read", ""), "expose hides tables")
	require.True(t, TableAllowed(build(true, listed), "db", "pg_catalog", "pg_class", "read", ""), "expose lists tables")
	require.True(t, TableAllowed(build(true, disabled), "db", "pg_catalog", "pg_class", "read", ""), "expose disabled")
	for _, expose := range []config.ExposeConf{hidden, listed, disabled} {
		require.False(t, TableAllowed(build(false, expose), "db", "pg_catalog", "pg_class", "read", ""), "restrict=false under %+v", expose)
	}
	require.False(t, TableAllowed(nil, "db", "pg_catalog", "pg_class", "read", ""), "nil cfg denies a reserved schema")
	require.True(t, TableAllowed(nil, "db", "public", "test", "read", ""), "nil cfg leaves public.test open")
}

func TestFieldsFor(t *testing.T) {
	t.Parallel()
	cfg := &config.Prest{
		AccessConf: config.AccessConf{
			Tables: []config.TablesConf{
				{Name: "items", Permissions: []string{"read"}, Fields: []string{"id"}},
			},
			Users: []config.UsersConf{{
				Name: "ada",
				Tables: []config.TablesConf{
					{Name: "items", Permissions: []string{"read"}, Fields: []string{"name"}},
				},
			}},
		},
	}
	require.Equal(t, []string{"*"}, FieldsFor(nil, "", "", "t", "read", ""))
	require.Equal(t, []string{"*"}, FieldsFor(cfg, "", "", "other", "read", ""))
	require.Equal(t, []string{"id"}, FieldsFor(cfg, "", "", "items", "read", ""))
	require.Equal(t, []string{"name"}, FieldsFor(cfg, "", "", "items", "read", "ada"))
}

// TestFieldsForSystemSchema guards S1 (security r4): for a reserved schema the
// column list comes only from rules that name the schema; a schema-less rule
// never widens it. Non-reserved schemas keep the schema-less fallback.
func TestFieldsForSystemSchema(t *testing.T) {
	t.Parallel()
	read := []string{"read"}
	cfg := &config.Prest{
		AccessConf: config.AccessConf{
			Restrict: true,
			Tables: []config.TablesConf{
				{Schema: "information_schema", Name: "schemata", Permissions: read, Fields: []string{"schema_name"}},
				{Name: "schemata", Permissions: read, Fields: []string{"schema_name", "schema_owner"}},
				{Name: "columns", Permissions: read, Fields: []string{"table_name"}},
			},
			Users: []config.UsersConf{
				{Name: "ada", Tables: []config.TablesConf{{Name: "schemata", Permissions: read, Fields: []string{"*"}}}},
				{Name: "bob", Tables: []config.TablesConf{{Schema: "information_schema", Name: "schemata", Permissions: read, Fields: []string{"catalog_name"}}}},
				{Name: "cy", Tables: []config.TablesConf{
					{Schema: "information_schema", Name: "schemata", Permissions: read, Fields: []string{"catalog_name"}},
					{Name: "schemata", Permissions: read, Fields: []string{"*"}},
				}},
			},
		},
	}
	cases := []struct {
		description string
		schema      string
		table       string
		user        string
		fields      []string
	}{
		{"explicit table rule wins over the schema-less table rule", "information_schema", "schemata", "", []string{"schema_name"}},
		{"schema-less user rule does not widen the explicit table rule", "information_schema", "schemata", "ada", []string{"schema_name"}},
		{"explicit user rule replaces the explicit table rule", "information_schema", "schemata", "bob", []string{"catalog_name"}},
		{"schema-less user rule beside an explicit one is ignored", "information_schema", "schemata", "cy", []string{"catalog_name"}},
		{"schema-less table rule does not supply columns", "information_schema", "columns", "", []string{"*"}},
		{"non-reserved schema keeps the schema-less table rule", "public", "schemata", "", []string{"schema_name", "schema_owner"}},
		{"non-reserved schema keeps the schema-less user rule", "public", "schemata", "ada", []string{"*"}},
		{"non-reserved schema keeps the schema-less columns rule", "public", "columns", "", []string{"table_name"}},
	}
	for _, tc := range cases {
		require.Equal(t, tc.fields, FieldsFor(cfg, "db", tc.schema, tc.table, "read", tc.user), tc.description)
	}
}

func TestScriptAllowed(t *testing.T) {
	t.Parallel()
	cfg := &config.Prest{
		QueriesConf: config.QueriesConf{
			Restrict: true,
			Scripts: []config.ScriptConf{
				{Location: "reports", Name: "daily", Permissions: []string{"read"}},
				{Database: "db", Location: "reports", Name: "daily", Permissions: []string{"write"}},
			},
			Users: []config.QueryUsersConf{{
				Name: "ada",
				Scripts: []config.ScriptConf{
					{Location: "*", Name: "*", Permissions: []string{"read"}},
				},
			}},
		},
	}
	require.True(t, ScriptAllowed(nil, "db", "reports", "daily", "read", ""))
	require.True(t, ScriptAllowed(cfg, "", "reports", "daily", "read", ""))
	require.True(t, ScriptAllowed(cfg, "db", "reports", "daily", "write", ""))
	require.False(t, ScriptAllowed(cfg, "db", "reports", "other", "read", ""))
	require.True(t, ScriptAllowed(cfg, "db", "reports", "other", "read", "ada"))
	require.False(t, ScriptAllowed(cfg, "db", "reports", "other", "write", "ada"))
}
