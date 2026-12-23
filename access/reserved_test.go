package access

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

// pgNameDataLen is PostgreSQL's NAMEDATALEN: identifiers hold at most
// pgNameDataLen-1 (63) bytes.
const pgNameDataLen = 64

// pgMbClipLen ports pg_mbcliplen (src/backend/utils/mb/mbutils.c) for UTF-8:
// the byte length of the longest prefix of s that is at most limit bytes and
// ends on a character boundary.
func pgMbClipLen(s string, limit int) int {
	clen := 0
	for clen < len(s) {
		_, l := utf8.DecodeRuneInString(s[clen:])
		if clen+l > limit {
			break
		}
		clen += l
		if clen == limit {
			break
		}
	}
	return clen
}

// pgSequenceName is a line-by-line port of PostgreSQL's makeObjectName
// (src/backend/commands/indexcmds.c) as ChooseRelationName calls it for the
// implicit sequence of a serial column: name1 is the table, name2 the column
// and the label is "seq", or "seq<n>" for the n-th collision.
func pgSequenceName(table, col string, n int) string {
	label := "seq"
	if n > 0 {
		label += strconv.Itoa(n)
	}
	name1chars := len(table)
	name2chars := len(col)
	overhead := 1
	overhead += len(label) + 1
	availchars := pgNameDataLen - 1 - overhead
	for name1chars+name2chars > availchars {
		if name1chars > name2chars {
			name1chars--
		} else {
			name2chars--
		}
	}
	name1chars = pgMbClipLen(table, name1chars)
	name2chars = pgMbClipLen(col, name2chars)
	return table[:name1chars] + "_" + col[:name2chars] + "_" + label
}

// long50 is a 50-byte configured auth table; col40 a 40-byte column. PostgreSQL
// shortens the pair to 29 + 29 bytes for the "seq" label.
var (
	long50     = "app_auth_users_" + strings.Repeat("x", 35)
	col40      = strings.Repeat("c", 40)
	accentName = strings.Repeat("é", 30)
	emojiCol   = strings.Repeat("😀", 15)
)

func TestPgSequenceNameMatchesPostgresTruncation(t *testing.T) {
	t.Parallel()

	require.Len(t, long50, 50)
	require.Len(t, accentName, 60)
	require.Len(t, emojiCol, 60)

	// Short names are joined unchanged.
	require.Equal(t, "prest_users_id_seq", pgSequenceName("prest_users", "id", 0))
	require.Equal(t, "prest_users_id_seq2", pgSequenceName("prest_users", "id", 2))
	// ASCII: the longer part loses bytes first, ties shorten the column.
	require.Equal(t, long50[:29]+"_"+col40[:29]+"_seq", pgSequenceName(long50, col40, 0))
	require.Equal(t, long50[:29]+"_"+col40[:28]+"_seq1", pgSequenceName(long50, col40, 1))
	// Multibyte: each part is cut back to a character boundary (29 -> 28 bytes).
	require.Equal(t, accentName[:28]+"_"+emojiCol[:28]+"_seq", pgSequenceName(accentName, emojiCol, 0))
	require.Equal(t, accentName[:28]+"_"+emojiCol[:28]+"_seq1", pgSequenceName(accentName, emojiCol, 1))
}

// S33/S36: the implicit sequence of a reserved table's serial column is a
// control-plane object too, so ReservedTable covers it, in full and in the form
// PostgreSQL truncates to 63 bytes.
func TestReservedTableCoversImplicitSequence(t *testing.T) {
	t.Parallel()

	defaults := &config.Prest{}
	accounts := &config.Prest{AuthTable: "accounts", QueriesConf: config.QueriesConf{Table: "stored_sql"}}
	longAuth := &config.Prest{AuthTable: long50}
	longQueries := &config.Prest{QueriesConf: config.QueriesConf{Table: long50}}
	accentAuth := &config.Prest{AuthTable: accentName}

	cases := []struct {
		description string
		cfg         *config.Prest
		table       string
		reserved    bool
	}{
		{"serial sequence of the auth table is reserved", defaults, "prest_users_id_seq", true},
		{"upper-case spelling of the auth sequence is reserved", defaults, "PREST_USERS_ID_SEQ", true},
		{"collision-numbered auth sequence is reserved", defaults, "prest_users_id_seq1", true},
		{"serial sequence of the queries table is reserved", defaults, "prest_queries_id_seq", true},
		{"nil config reserves the default auth sequence", nil, "prest_users_id_seq", true},
		{"sequence of a configured auth table is reserved", accounts, "accounts_id_seq", true},
		{"sequence of a configured queries table is reserved", accounts, "stored_sql_id_seq", true},
		{"no column part is not a serial sequence", defaults, "prest_users_seq", false},
		{"empty column part is not a serial sequence", defaults, "prest_users__seq", false},
		{"a name that does not end in _seq is not reserved", defaults, "prest_users_id_seq_backup", false},
		{"sequence of an ordinary table stays reachable", defaults, "test_id_seq", false},
		{"truncated sequence of a long auth table is reserved", longAuth, pgSequenceName(long50, col40, 0), true},
		{"truncated seq1 sequence of a long auth table is reserved", longAuth, pgSequenceName(long50, col40, 1), true},
		{"truncated sequence of a long queries table is reserved", longQueries, pgSequenceName(long50, col40, 0), true},
		{"upper-case truncated sequence is reserved", longAuth, strings.ToUpper(pgSequenceName(long50, col40, 0)), true},
		{"multibyte truncated sequence is reserved", accentAuth, pgSequenceName(accentName, emojiCol, 0), true},
		{"multibyte truncated seq1 sequence is reserved", accentAuth, pgSequenceName(accentName, emojiCol, 1), true},
		{"63-byte sequence sharing 23 bytes with the reserved name is not reserved", longAuth,
			long50[:23] + "_" + strings.Repeat("b", 35) + "_seq", false},
		{"long name with the reserved prefix but no _seq label is not reserved", longAuth,
			long50[:29] + "_" + strings.Repeat("c", 30), false},
		{"56-byte name with a 29-byte prefix of the reserved name is not reserved", longAuth,
			long50[:29] + "_" + strings.Repeat("c", 22) + "_seq", false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.reserved, ReservedTable(tc.cfg, tc.table), "%s (%q, %d bytes)", tc.description, tc.table, len(tc.table))
	}
	require.Len(t, long50[:23]+"_"+strings.Repeat("b", 35)+"_seq", 63)
	require.Len(t, long50[:29]+"_"+strings.Repeat("c", 22)+"_seq", 56)
}

// FuzzReservedTableSequence: any serial sequence name of a default reserved
// table, in any case and with any collision number, is reserved.
func FuzzReservedTableSequence(f *testing.F) {
	f.Add("id", uint16(0), false, false)
	f.Add("id", uint16(1), true, true)
	f.Add("user_id", uint16(42), false, true)
	f.Add("😀", uint16(0), true, false)
	f.Fuzz(func(t *testing.T, col string, digits uint16, withDigits, upper bool) {
		if col == "" {
			t.Skip()
		}
		for _, name := range []string{defaultAuthTable, defaultQueriesTable} {
			seq := name + "_" + col + "_seq"
			if withDigits {
				seq += strconv.Itoa(int(digits))
			}
			if upper {
				seq = strings.ToUpper(seq)
			}
			if !ReservedTable(nil, seq) {
				t.Fatalf("sequence %q of %q is not reserved", seq, name)
			}
		}
	})
}

// FuzzReservedTableTruncatedSequence: for any configured reserved table and
// serial column PostgreSQL accepts (1-63 bytes of UTF-8), the sequence name
// PostgreSQL chooses, truncated or not, is reserved.
func FuzzReservedTableTruncatedSequence(f *testing.F) {
	f.Add(long50, col40, uint16(0), true)
	f.Add(long50, col40, uint16(1), false)
	f.Add(accentName, emojiCol, uint16(0), true)
	f.Add(accentName, emojiCol, uint16(1), true)
	f.Add("accounts", "id", uint16(0), true)
	f.Add(strings.Repeat("t", 63), strings.Repeat("k", 63), uint16(999), false)
	f.Fuzz(func(t *testing.T, table, col string, collision uint16, auth bool) {
		if !validPgIdentifier(table) || !validPgIdentifier(col) {
			t.Skip()
		}
		cfg := &config.Prest{QueriesConf: config.QueriesConf{Table: table}}
		if auth {
			cfg = &config.Prest{AuthTable: table}
		}
		seq := pgSequenceName(table, col, int(collision%1000))
		if !ReservedTable(cfg, seq) {
			t.Fatalf("sequence %q (%d bytes) of table %q column %q is not reserved", seq, len(seq), table, col)
		}
	})
}

func validPgIdentifier(s string) bool {
	return s != "" && len(s) < pgNameDataLen && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func TestReservedTable(t *testing.T) {
	t.Parallel()
	custom := &config.Prest{
		AuthTable:   "app_users",
		QueriesConf: config.QueriesConf{Table: "stored_sql"},
	}
	defaults := &config.Prest{
		AuthTable:   "prest_users",
		QueriesConf: config.QueriesConf{Table: "prest_queries"},
	}

	cases := []struct {
		description string
		cfg         *config.Prest
		table       string
		reserved    bool
	}{
		{"default queries table is reserved", defaults, "prest_queries", true},
		{"default auth table is reserved", defaults, "prest_users", true},
		{"upper-case spelling of the queries table is reserved", defaults, "PREST_QUERIES", true},
		{"mixed-case spelling of the auth table is reserved", defaults, "Prest_Users", true},
		{"ordinary table is not reserved", defaults, "items", false},
		{"empty table name is not reserved", defaults, "", false},
		{"configured queries table name is reserved", custom, "stored_sql", true},
		{"configured auth table name is reserved", custom, "app_users", true},
		{"default names stay reserved when custom names are configured", custom, "prest_queries", true},
		{"nil config still reserves the default queries table", nil, "prest_queries", true},
		{"nil config still reserves the default auth table", nil, "prest_users", true},
		{"empty config fields fall back to the defaults", &config.Prest{}, "prest_users", true},
		{"nil config leaves ordinary tables alone", nil, "items", false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.reserved, ReservedTable(tc.cfg, tc.table), tc.description)
	}
}

// TestTableAllowed_ReservedTables guards GHSA-2x9q-r7j9-g85f: the stored-query
// and auth tables must be unreachable from data-plane routes whatever the ACL says.
func TestTableAllowed_ReservedTables(t *testing.T) {
	t.Parallel()
	open := &config.Prest{}
	granted := &config.Prest{
		AccessConf: config.AccessConf{
			Restrict:    true,
			IgnoreTable: []string{"prest_users"},
			Tables: []config.TablesConf{
				{Name: "prest_queries", Permissions: []string{"read", "write", "delete"}},
			},
			Users: []config.UsersConf{{
				Name:   "ada",
				Tables: []config.TablesConf{{Name: "prest_users", Permissions: []string{"read", "write", "delete"}}},
			}},
		},
	}

	for _, op := range []string{"read", "write", "delete"} {
		for _, table := range []string{"prest_queries", "prest_users", "PREST_QUERIES"} {
			require.False(t, TableAllowed(nil, "db", "public", table, op, ""), "nil config %s %s", op, table)
			require.False(t, TableAllowed(open, "db", "public", table, op, ""), "restrict=false %s %s", op, table)
			require.False(t, TableAllowed(open, "db", "other", table, op, ""), "other schema %s %s", op, table)
			require.False(t, TableAllowed(granted, "db", "public", table, op, ""), "table rule / ignore_table %s %s", op, table)
			require.False(t, TableAllowed(granted, "db", "public", table, op, "ada"), "user rule %s %s", op, table)
		}
	}
	require.True(t, TableAllowed(open, "db", "public", "items", "write", ""), "ordinary table stays open")
}

var reservedSchemaSpellings = []string{
	"pg_catalog", "PG_CATALOG", "pg_toast", "pg_temp", "pg_temp_3", "pg_toast_temp_12",
	"information_schema", "Information_Schema", "mysql", "MySQL", "performance_schema", "SYS",
	"_timescaledb_catalog", "_TimescaleDB_internal", "_timescaledb_functions",
	"timescaledb_information", "timescaledb_experimental",
}

// TestSystemCatalogSchemasAreReserved guards S45: the engines' own catalog
// schemas are reserved in any letter case, look-alike user schemas are not,
// and with restrict=false no relation in a reserved schema is reachable.
func TestSystemCatalogSchemasAreReserved(t *testing.T) {
	t.Parallel()
	notReserved := []string{"public", "join_api", "pg", "pgx", "sysadmin", "mysql_app", "timescaledb", "information_schema_x", ""}
	for _, schema := range reservedSchemaSpellings {
		require.True(t, SystemSchema(schema), "%q must be reserved", schema)
	}
	for _, schema := range notReserved {
		require.False(t, SystemSchema(schema), "%q must not be reserved", schema)
	}

	open := &config.Prest{AccessConf: config.AccessConf{Restrict: false}}
	for _, op := range []string{"read", "write", "delete"} {
		for _, schema := range reservedSchemaSpellings {
			require.False(t, TableAllowed(open, "db", schema, "test", op, ""), "restrict=false %s on %s.test", op, schema)
		}
		require.True(t, TableAllowed(open, "db", "public", "test", op, ""), "restrict=false %s on public.test stays open", op)
	}
}

var systemSchemaEntries = []struct {
	name   string
	prefix bool
}{
	{"information_schema", false},
	{"mysql", false},
	{"performance_schema", false},
	{"sys", false},
	{"timescaledb_information", false},
	{"timescaledb_experimental", false},
	{"pg_", true},
	{"_timescaledb_", true},
}

func flipASCIICase(s string, mask uint64) string {
	b := []byte(s)
	for i := range b {
		if mask&(1<<(uint(i)%64)) == 0 {
			continue
		}
		switch c := b[i]; {
		case c >= 'a' && c <= 'z':
			b[i] = c - 'a' + 'A'
		case c >= 'A' && c <= 'Z':
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}

// FuzzSystemSchemaFold: every reserved entry, with any ASCII letters flipped
// in case and, for a prefix entry, any suffix, is reserved.
func FuzzSystemSchemaFold(f *testing.F) {
	for i, e := range systemSchemaEntries {
		f.Add(uint8(i), uint64(0), "")
		f.Add(uint8(i), ^uint64(0), "")
		if e.prefix {
			f.Add(uint8(i), uint64(0x5), "catalog")
			f.Add(uint8(i), uint64(0xa), "temp_3")
		}
	}
	f.Fuzz(func(t *testing.T, idx uint8, mask uint64, suffix string) {
		e := systemSchemaEntries[int(idx)%len(systemSchemaEntries)]
		name := flipASCIICase(e.name, mask)
		if e.prefix {
			name += suffix
		}
		if !SystemSchema(name) {
			t.Fatalf("%q (entry %q, mask %#x) is not reserved", name, e.name, mask)
		}
	})
}
