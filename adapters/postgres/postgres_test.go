package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/prest/prest/v2/access"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/postgres/internal/connection"
	"github.com/prest/prest/v2/adapters/postgres/statements"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/rowbudget"
	"github.com/prest/prest/v2/template"
	"github.com/stretchr/testify/require"
)

const (
	defaultMockDB = "default-db"
	contextMockDB = "ctx-db"
)

func testAdapter(cfg ...*config.Prest) *postgres {
	c := defaultTestConf()
	if len(cfg) > 0 && cfg[0] != nil {
		c = cfg[0]
	}
	return New(c).(*postgres)
}

func defaultTestConf() *config.Prest {
	return &config.Prest{
		PGDatabase:  defaultMockDB,
		JSONAggType: "json_agg",
		PGCache:     false,
		PGHost:      "localhost",
		PGPort:      5432,
		PGUser:      "u",
		PGSSLMode:   "disable",
	}
}

// withFailingDBConnect stubs sqlx.Connect via a package-level hook. Callers must
// not use t.Parallel(); see Parallelism in .agents/rules/testing.md.
func withFailingDBConnect(t *testing.T, msg string) *postgres {
	t.Helper()
	restore := connection.SetDBConnectForTest(func(_, _ string) (*sqlx.DB, error) {
		return nil, errors.New(msg)
	})
	t.Cleanup(restore)
	return New(defaultTestConf()).(*postgres)
}

func withSQLMock(t *testing.T) (*postgres, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	cfg := defaultTestConf()
	pg := New(cfg).(*postgres)
	pg.conn.SetDatabase(defaultMockDB)
	pg.conn.InjectDBForTest(pg.conn.GetURI(defaultMockDB), sqlxDB)
	t.Cleanup(func() { pg.conn.ResetPoolForTest() })
	pg.ClearStmt()
	t.Cleanup(pg.ClearStmt)

	return pg, mock
}

func withSQLMocks(t *testing.T) (*postgres, sqlmock.Sqlmock, sqlmock.Sqlmock) {
	t.Helper()
	defaultDB, defaultMock, err := sqlmock.New()
	require.NoError(t, err)
	ctxDB, ctxMock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = defaultDB.Close()
		_ = ctxDB.Close()
	})

	cfg := defaultTestConf()
	pg := New(cfg).(*postgres)
	pg.conn.SetDatabase(defaultMockDB)
	pg.conn.InjectDBForTest(pg.conn.GetURI(defaultMockDB), sqlx.NewDb(defaultDB, "sqlmock"))
	pg.conn.InjectDBForTest(pg.conn.GetURI(contextMockDB), sqlx.NewDb(ctxDB, "sqlmock"))
	t.Cleanup(func() { pg.conn.ResetPoolForTest() })
	pg.ClearStmt()
	t.Cleanup(pg.ClearStmt)

	return pg, defaultMock, ctxMock
}

func withSQLMockPing(t *testing.T) (*postgres, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	cfg := defaultTestConf()
	pg := New(cfg).(*postgres)
	pg.conn.SetDatabase(defaultMockDB)
	pg.conn.InjectDBForTest(pg.conn.GetURI(defaultMockDB), sqlxDB)
	t.Cleanup(func() { pg.conn.ResetPoolForTest() })
	pg.ClearStmt()
	t.Cleanup(pg.ClearStmt)

	return pg, mock
}

func registryTestConf(aliases ...string) *config.Prest {
	cfg := defaultTestConf()
	for _, alias := range aliases {
		cfg.Databases = append(cfg.Databases, config.DatabaseConf{
			Alias:    alias,
			Database: alias + "_db",
		})
	}
	return cfg
}

type errRowsAffectedResult struct{}

func (errRowsAffectedResult) LastInsertId() (int64, error) { return 0, nil }
func (errRowsAffectedResult) RowsAffected() (int64, error) {
	return 0, errors.New("rows affected failed")
}

func permissionTestConf() *config.Prest {
	cfg := defaultTestConf()
	cfg.AccessConf = config.AccessConf{
		Restrict:    true,
		IgnoreTable: []string{"ignored_table"},
		Tables: []config.TablesConf{
			{Name: "test_readonly_access", Permissions: []string{"read"}, Fields: []string{"*"}},
			{Name: "test_write_and_delete_access", Permissions: []string{"write", "delete"}, Fields: []string{"name", "surname"}},
			{Name: "test_fields_access", Permissions: []string{"read"}, Fields: []string{"name", "surname"}},
			{Name: "test_permission_does_not_exist", Permissions: []string{}, Fields: []string{"*"}},
		},
		Users: []config.UsersConf{
			{
				Name: "foo_read",
				Tables: []config.TablesConf{
					{Name: "no_user_write_table", Permissions: []string{"write"}, Fields: []string{"name"}},
					{Name: "no_user_delete_table", Permissions: []string{"delete"}, Fields: []string{"id"}},
				},
			},
		},
	}
	return cfg
}

func TestGetQueryOperator(t *testing.T) {

	t.Parallel()

	testCases := []struct {
		in  string
		out string
	}{
		{"$eq", "="},
		{"$ne", "!="},
		{"$gt", ">"},
		{"$gte", ">="},
		{"$lt", "<"},
		{"$lte", "<="},
		{"$in", "IN"},
		{"$nin", "NOT IN"},
		{"$any", "ANY"},
		{"$some", "SOME"},
		{"$all", "ALL"},
		{"$contains", "CONTAINS"},
		{"$notnull", "IS NOT NULL"},
		{"$null", "IS NULL"},
		{"$true", "IS TRUE"},
		{"$nottrue", "IS NOT TRUE"},
		{"$false", "IS FALSE"},
		{"$notfalse", "IS NOT FALSE"},
		{"$like", "LIKE"},
		{"$ilike", "ILIKE"},
		{"$nlike", "NOT LIKE"},
		{"$nilike", "NOT ILIKE"},
		{"$ltreelanc", "@>"},
		{"$ltreerdesc", "<@"},
		{"$ltreematch", "~"},
		{"$ltreematchtxt", "@"},
	}

	for _, tc := range testCases {
		t.Run(tc.in, func(t *testing.T) {
			op, err := GetQueryOperator(tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.out, op)
		})
	}

	op, err := GetQueryOperator("!lol")
	require.Error(t, err)
	require.Empty(t, op)
	require.ErrorIs(t, err, ErrInvalidOperator)
}

func TestChkInvalidIdentifier(t *testing.T) {

	t.Parallel()

	testCases := []struct {
		in  string
		out bool
	}{
		{"fildName", false},
		{"_9fildName", false},
		{"_fild.Name", false},
		{"0fildName", true},
		{"fild'Name", true},
		{"fild\"Name", true},
		{"fild;Name", true},
		{"SUM(test)", false},
		{`SUM("test")`, false},
		{"_123456789_123456789_123456789_123456789_123456789_123456789_12345", true},
		{"not_invalid_table.with_not_invalid_column", false},
	}

	for _, tc := range testCases {
		t.Run(tc.in, func(t *testing.T) {
			require.Equal(t, tc.out, chkInvalidIdentifier(tc.in))
		})
	}
}

func TestNormalizeGroupFunction(t *testing.T) {

	t.Parallel()

	testCases := []struct {
		urlValue    string
		expectedSQL string
	}{
		{"avg:age", `AVG("age")`},
		{"sum:age", `SUM("age")`},
		{"max:age", `MAX("age")`},
		{"min:age", `MIN("age")`},
		{"stddev:age", `STDDEV("age")`},
		{"variance:age", `VARIANCE("age")`},
		{"avg:age:colname", `AVG("age") AS "colname"`},
	}

	for _, tc := range testCases {
		t.Run(tc.urlValue, func(t *testing.T) {
			sql, err := NormalizeGroupFunction(tc.urlValue)
			require.NoError(t, err)
			require.Equal(t, tc.expectedSQL, sql)
		})
	}

	_, err := NormalizeGroupFunction("invalid:age")
	require.Error(t, err)
}

func TestWhereByRequest(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	testCases := []struct {
		name           string
		url            string
		expectedSQL    []string
		expectedValues []string
		expectNoWhere  bool
		expectNoValues bool
		err            error
	}{
		{
			name:           "basic equality",
			url:            "/databases?dbname=$eq.prest&test=$eq.cool",
			expectedSQL:    []string{`"dbname" = $`, `"test" = $`, " AND "},
			expectedValues: []string{"prest", "cool"},
		},
		{
			name:           "with alias",
			url:            "/databases?dbname=$eq.prest&c.test=$eq.cool",
			expectedSQL:    []string{`"dbname" = $`, `"c".`, `"test" = $`, " AND "},
			expectedValues: []string{"prest", "cool"},
		},
		{
			name:           "with like",
			url:            "/public/test5?name=$like.%25val%25&phonenumber=123456",
			expectedSQL:    []string{`"name" LIKE $`, `"phonenumber" = $`, " AND "},
			expectedValues: []string{"%val%", "123456"},
		},
		{
			name:           "with ilike",
			url:            "/public/test5?name=$ilike.%25vAl%25&phonenumber=123456",
			expectedSQL:    []string{`"name" ILIKE $`, `"phonenumber" = $`, " AND "},
			expectedValues: []string{"%vAl%", "123456"},
		},
		{
			name:           "with jsonb field",
			url:            "/public/test_jsonb?name=$eq.goku&data->>description:jsonb=$eq.testing",
			expectedSQL:    []string{`"name" = $`, `"data"->>'description' = $`, " AND "},
			expectedValues: []string{"goku", "testing"},
		},
		{
			name:           "with _or",
			url:            "/public/test5?_or=name=$eq.prest||phoneNumber=$eq.123",
			expectedSQL:    []string{`("name" = $`, ` OR "phoneNumber" = $`, `)`},
			expectedValues: []string{"prest", "123"},
		},
		{
			name:           "with _or using $in",
			url:            "/public/test5?_or=name=$in.foo,bar||phoneNumber=$eq.123",
			expectedSQL:    []string{`("name" IN (`, ` OR "phoneNumber" = $`, `)`},
			expectedValues: []string{"foo", "bar", "123"},
		},
		{
			name:           "with ltree left acendent",
			url:            "/public/test5?path=$ltreelanc.Top.*",
			expectedSQL:    []string{`"path" @> $`},
			expectedValues: []string{`Top.*`},
		},
		{
			name:           "with ltree match lquery",
			url:            "/public/test5?path=$ltreematch.Top.*",
			expectedSQL:    []string{`"path" ~ $`},
			expectedValues: []string{`Top.*`},
		},
		{
			name:           "malformed _or",
			url:            "/public/test5?_or=namevalue",
			expectNoWhere:  true,
			expectNoValues: true,
		},
		{
			name:           "empty _or",
			url:            "/public/test5?_or=",
			expectNoWhere:  true,
			expectNoValues: true,
		},
		{
			name:           "invalid _or rhs",
			url:            "/public/test5?_or=name=",
			expectNoWhere:  true,
			expectNoValues: true,
			err:            ErrInvalidOperator,
		},
		{
			name:           "tsquery between plain filters binds its value",
			url:            "/public/test5?a=$eq.1&name:tsquery=tsval&b=$eq.2",
			expectedSQL:    []string{`"a" = $`, `"name" @@ to_tsquery($`, `"b" = $`, " AND "},
			expectedValues: []string{"1", "tsval", "2"},
		},
		{
			name:           "tsquery inside _or binds its value",
			url:            "/public/test5?_or=name:tsquery=tsval||id=$eq.5&b=$eq.2",
			expectedSQL:    []string{`("name" @@ to_tsquery($`, ` OR "id" = $`, `"b" = $`, " AND "},
			expectedValues: []string{"tsval", "5", "2"},
		},
		{
			name:           "tsquery with config inside _or binds config and value",
			url:            "/public/test5?_or=name$english:tsquery=tsval||id=$eq.5&b=$eq.2",
			expectedSQL:    []string{`("name" @@ to_tsquery($`, `::regconfig, $`, ` OR "id" = $`, `"b" = $`},
			expectedValues: []string{"english", "tsval", "5", "2"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			require.NoError(t, err)

			where, values, err := adapter.WhereByRequest(req, 1)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}

			if tc.expectNoWhere {
				require.Empty(t, where)
			} else {
				for _, fragment := range tc.expectedSQL {
					require.Contains(t, where, fragment)
				}
			}

			if tc.expectNoValues {
				require.Empty(t, values)
			} else {
				require.Len(t, values, len(tc.expectedValues))
				expected := strings.Join(tc.expectedValues, " ")
				for _, value := range values {
					require.Contains(t, expected, value.(string))
				}
			}
		})
	}
}

// TestWhereByRequest_TsqueryPlaceholders checks that every $k in the WHERE
// string points at the value of its own clause when a tsquery filter is mixed
// with other filters. Query keys come from a map, so the clause order is
// random: each URL is repeated to cover many orders, with two initial ids.
func TestWhereByRequest_TsqueryPlaceholders(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()
	payload := `\') OR 1=1--`

	cases := []struct {
		name    string
		url     string
		tsValue string
		wantLen int
	}{
		{
			name:    "plain filters around tsquery",
			url:     "/public/test5?a=$eq.1&name:tsquery=tsval&b=$eq.2",
			tsValue: "tsval",
			wantLen: 3,
		},
		{
			name:    "plain filters around tsquery with config",
			url:     "/public/test5?a=$eq.1&name$english:tsquery=tsval&b=$eq.2",
			tsValue: "tsval",
			wantLen: 4,
		},
		{
			name:    "tsquery inside _or with a plain filter",
			url:     "/public/test5?_or=name:tsquery=tsval||id=$eq.5&b=$eq.2",
			tsValue: "tsval",
			wantLen: 3,
		},
		{
			name:    "tsquery with config inside _or with plain filters",
			url:     "/public/test5?_or=name$english:tsquery=tsval||id=$eq.5&a=$eq.1&b=$eq.2",
			tsValue: "tsval",
			wantLen: 5,
		},
		{
			name:    "advisory payload between plain filters",
			url:     "/public/test5?a=$eq.1&name:tsquery=" + url.QueryEscape(payload) + "&b=$eq.2",
			tsValue: payload,
			wantLen: 3,
		},
	}

	clauseRe := regexp.MustCompile(`"a" = \$(\d+)|"b" = \$(\d+)|"id" = \$(\d+)|to_tsquery\(\$(\d+)\)|to_tsquery\(\$(\d+)::regconfig, \$(\d+)\)`)
	anyRe := regexp.MustCompile(`\$(\d+)`)

	for _, tc := range cases {
		for _, initial := range []int{1, 4} {
			t.Run(fmt.Sprintf("%s/initial=%d", tc.name, initial), func(t *testing.T) {
				t.Parallel()
				for rep := 0; rep < 50; rep++ {
					req, err := http.NewRequest(http.MethodGet, tc.url, nil)
					require.NoError(t, err)

					where, values, err := adapter.WhereByRequest(req, initial)
					require.NoError(t, err)
					require.Len(t, values, tc.wantLen, where)
					require.NotContains(t, where, tc.tsValue)
					require.NotContains(t, where, "1=1")

					want := map[int]string{}
					for _, m := range clauseRe.FindAllStringSubmatch(where, -1) {
						for group, expected := range map[int]string{1: "1", 2: "2", 3: "5", 4: tc.tsValue, 5: "english", 6: tc.tsValue} {
							if m[group] == "" {
								continue
							}
							id, convErr := strconv.Atoi(m[group])
							require.NoError(t, convErr)
							_, dup := want[id]
							require.False(t, dup, "placeholder $%d repeated in %q", id, where)
							want[id] = expected
						}
					}

					require.Len(t, anyRe.FindAllString(where, -1), len(want), "unrecognised placeholder in %q", where)
					require.Len(t, want, len(values), where)
					for id := initial; id < initial+len(values); id++ {
						expected, ok := want[id]
						require.True(t, ok, "missing $%d in %q", id, where)
						require.Equal(t, expected, values[id-initial], "$%d in %q", id, where)
					}
				}
			})
		}
	}
}

func TestSetByRequest(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	m := map[string]interface{}{"name": "prest"}
	mc := map[string]interface{}{"test": "prest", "dbname": "prest"}

	testCases := []struct {
		name           string
		body           map[string]interface{}
		expectedSQL    []string
		expectedValues []string
		err            error
	}{
		{
			name:           "multiple fields",
			body:           mc,
			expectedSQL:    []string{`"dbname"=$`, `"test"=$`, ", "},
			expectedValues: []string{"prest", "prest"},
		},
		{
			name:           "single field",
			body:           m,
			expectedSQL:    []string{`"name"=$`},
			expectedValues: []string{"prest"},
		},
		{
			name: "empty body",
			body: nil,
			err:  ErrBodyEmpty,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(tc.body)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
			require.NoError(t, err)

			setSyntax, values, err := adapter.SetByRequest(req, 1)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			for _, fragment := range tc.expectedSQL {
				require.Contains(t, setSyntax, fragment)
			}
			expected := strings.Join(tc.expectedValues, " ")
			for _, value := range values {
				require.Contains(t, expected, value.(string))
			}
		})
	}
}

func TestSetByRequest_ValueTypes(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	t.Run("slice value", func(t *testing.T) {
		body, err := json.Marshal(map[string]interface{}{"tags": []interface{}{"a", "b"}})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
		require.NoError(t, err)

		setSyntax, values, err := adapter.SetByRequest(req, 1)
		require.NoError(t, err)
		require.Contains(t, setSyntax, `"tags"=$1`)
		require.Equal(t, `["a", "b"]`, values[0])
	})

	t.Run("map value", func(t *testing.T) {
		body, err := json.Marshal(map[string]interface{}{"meta": map[string]interface{}{"k": "v"}})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
		require.NoError(t, err)

		_, values, err := adapter.SetByRequest(req, 1)
		require.NoError(t, err)
		require.JSONEq(t, `{"k":"v"}`, values[0].(string))
	})

	t.Run("invalid identifier", func(t *testing.T) {
		body, err := json.Marshal(map[string]interface{}{"0bad": "x"})
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
		require.NoError(t, err)

		_, _, err = adapter.SetByRequest(req, 1)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrInvalidIdentifier)
	})

	t.Run("invalid json", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPut, "/", bytes.NewReader([]byte("{")))
		require.NoError(t, err)

		_, _, err = adapter.SetByRequest(req, 1)
		require.Error(t, err)
	})
}

func TestParseInsertRequest(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	m := map[string]interface{}{"name": "prest"}
	mc := map[string]interface{}{"test": "prest", "dbname": "prest"}

	testCases := []struct {
		name             string
		body             map[string]interface{}
		expectedColNames []string
		expectedValues   []string
		err              error
	}{
		{
			name:             "multiple fields",
			body:             mc,
			expectedColNames: []string{"dbname", "test"},
			expectedValues:   []string{"prest", "prest"},
		},
		{
			name:             "single field",
			body:             m,
			expectedColNames: []string{"name"},
			expectedValues:   []string{"prest"},
		},
		{
			name: "empty body",
			body: nil,
			err:  ErrBodyEmpty,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(tc.body)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
			require.NoError(t, err)

			colsNames, _, values, err := adapter.ParseInsertRequest(req)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			for _, col := range tc.expectedColNames {
				require.Contains(t, colsNames, col)
			}
			expected := strings.Join(tc.expectedValues, " ")
			for _, value := range values {
				require.Contains(t, expected, value.(string))
			}
		})
	}
}

func TestParseBatchInsertRequest(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	body := []map[string]interface{}{
		{"name": "a", "age": 1},
		{"name": "b", "age": 2},
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
	require.NoError(t, err)

	colsName, placeholders, values, err := adapter.ParseBatchInsertRequest(req)
	require.NoError(t, err)
	require.Contains(t, colsName, "name")
	require.Contains(t, colsName, "age")
	require.NotEmpty(t, placeholders)
	require.Len(t, values, 4)
}

func TestReturningByRequest(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodPost, "/?_returning=id&_returning=name", nil)
	require.NoError(t, err)

	ret, err := adapter.ReturningByRequest(req)
	require.NoError(t, err)
	require.Contains(t, ret, `"id"`)
	require.Contains(t, ret, `"name"`)

	req, err = http.NewRequest(http.MethodPost, "/", nil)
	require.NoError(t, err)
	ret, err = adapter.ReturningByRequest(req)
	require.NoError(t, err)
	require.Empty(t, ret)
}

func TestReturningByRequest_Branches(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodPost, "/?_returning=*", nil)
	require.NoError(t, err)
	ret, err := adapter.ReturningByRequest(req)
	require.NoError(t, err)
	require.Equal(t, "*", ret)

	req, err = http.NewRequest(http.MethodPost, "/?_returning=0bad", nil)
	require.NoError(t, err)
	_, err = adapter.ReturningByRequest(req)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrInvalidIdentifier)
}

func TestReturningByRequestDedup(t *testing.T) {
	t.Parallel()

	many := strings.Repeat("_returning=j&", 1664)
	cases := []struct {
		name  string
		query string
		want  string
		bad   bool
	}{
		{"same column three times", "_returning=j&_returning=j&_returning=j", `"j"`, false},
		{"dotted repeat", "_returning=j&_returning=t.j", `"j"`, false},
		{"star first", "_returning=*&_returning=j", "*", false},
		{"star last", "_returning=j&_returning=*", "*", false},
		{"first occurrence order", "_returning=a&_returning=b&_returning=a", `"a", "b"`, false},
		{"case sensitive", "_returning=J&_returning=j", `"J", "j"`, false},
		{"many repeats", many, `"j"`, false},
		{"invalid after star", "_returning=*&_returning=0bad", "", true},
		{"invalid dotted duplicate", "_returning=j&_returning=0bad.j", "", true},
		{"invalid spaced duplicate", "_returning=j&_returning=a+b.j", "", true},
		{"empty value", "_returning=", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequest(http.MethodPatch, "/?"+tc.query, nil)
			require.NoError(t, err)
			ret, err := testAdapter().ReturningByRequest(req)
			if tc.bad {
				require.ErrorIs(t, err, ErrInvalidIdentifier)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, ret)
		})
	}
}

func TestDistinctClause(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/?_distinct=true", nil)
	require.NoError(t, err)
	clause, err := adapter.DistinctClause(req)
	require.NoError(t, err)
	require.Equal(t, "SELECT DISTINCT", clause)

	req, err = http.NewRequest(http.MethodGet, "/", nil)
	require.NoError(t, err)
	clause, err = adapter.DistinctClause(req)
	require.NoError(t, err)
	require.Empty(t, clause)
}

func TestGroupByClause(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	testCases := []struct {
		name     string
		url      string
		contains []string
		empty    bool
	}{
		{
			name:     "simple columns",
			url:      "/?_groupby=name,age",
			contains: []string{"GROUP BY", `"name"`, `"age"`},
		},
		{
			name:  "empty _groupby",
			url:   "/",
			empty: true,
		},
		{
			name:  "invalid identifier",
			url:   "/?_groupby=0name",
			empty: true,
		},
		{
			name:     "having with numeric value",
			url:      "/?_groupby=status->>having:avg:age:$gt:18",
			contains: []string{"GROUP BY", "HAVING", "AVG", "> 18"},
		},
		{
			name:     "having with string value",
			url:      "/?_groupby=status->>having:avg:age:$gt:o'brien",
			contains: []string{"GROUP BY", "HAVING", "AVG", "> 'o''brien'"},
		},
		{
			name:     "safe function expression",
			url:      "/?_groupby=upper(name)",
			contains: []string{"GROUP BY", "upper(name)"},
		},
		{
			name:     "safe function expression with regular column",
			url:      "/?_groupby=upper(name),status",
			contains: []string{"GROUP BY", "upper(name)", `"status"`},
		},
		{
			name:  "unsafe function expression with semicolon rejected",
			url:   "/?_groupby=upper(name);drop",
			empty: true,
		},
		{
			name:  "unsafe function expression with equals rejected",
			url:   "/?_groupby=upper(name=1)",
			empty: true,
		},
		{
			name:  "unbalanced parentheses in function expression rejected",
			url:   "/?_groupby=upper((name)",
			empty: true,
		},
		{
			name:  "sql line comment in function expression rejected",
			url:   "/?_groupby=upper(name)--x",
			empty: true,
		},
		{
			name:  "pg_ function expression rejected",
			url:   "/?_groupby=pg_sleep(1)",
			empty: true,
		},
		{
			// GHSA-p3g9-5vc2-f2f9 variant 1: two fields with an odd quote count
			// rejoin into one literal plus a predicate on a hidden column.
			name: "split quote across two function fields rejected",
			url: "/?_groupby=coalesce(%27a),coalesce(%27%20IS%20NOT%20NULL%20AND%20id%20BETWEEN%201%20AND%202" +
				"%20AND%20ssn%20BETWEEN%20%27123%27%20AND%20%27124%27)",
			empty: true,
		},
		{
			name:  "unbalanced quote in function expression rejected",
			url:   "/?_groupby=coalesce(%27a)",
			empty: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			require.NoError(t, err)
			clause := adapter.GroupByClause(req)
			if tc.empty {
				require.Empty(t, clause)
				return
			}
			for _, fragment := range tc.contains {
				require.Contains(t, clause, fragment)
			}
		})
	}
}

func TestGroupByClause_HavingBranches(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	tests := []struct {
		name     string
		url      string
		contains []string
		empty    bool
	}{
		{
			name:     "having with string value",
			url:      "/?_groupby=status->>having:avg:age:$gt:o'brien",
			contains: []string{"GROUP BY", "HAVING", "AVG", "> 'o''brien'"},
		},
		{
			name:     "having invalid group function falls back to group by",
			url:      "/?_groupby=status->>having:bad:age:$gt:1",
			contains: []string{"GROUP BY", `"status"`},
		},
		{
			name:     "having invalid operator falls back to group by",
			url:      "/?_groupby=status->>having:avg:age:$bad:1",
			contains: []string{"GROUP BY", `"status"`},
		},
		{
			name:     "having wrong param count falls back to group by",
			url:      "/?_groupby=status->>having:avg:age",
			contains: []string{"GROUP BY", `"status"`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tt.url, nil)
			require.NoError(t, err)
			clause := adapter.GroupByClause(req)
			if tt.empty {
				require.Empty(t, clause)
				return
			}
			for _, fragment := range tt.contains {
				require.Contains(t, clause, fragment)
			}
		})
	}
}

func TestGroupByClauseValues(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/?_groupby=status->>having:avg:age:$gt:o'brien", nil)
	require.NoError(t, err)
	clause, values := adapter.GroupByClauseValues(req, 3)
	require.Contains(t, clause, "HAVING")
	require.Contains(t, clause, "$3")
	require.NotContains(t, clause, "o'brien")
	require.Equal(t, []any{"o'brien"}, values)

	req, err = http.NewRequest(http.MethodGet, "/?_groupby=status->>having:avg:age:$gt:18", nil)
	require.NoError(t, err)
	clause, values = adapter.GroupByClauseValues(req, 4)
	require.Contains(t, clause, "$4")
	require.NotContains(t, clause, "18")
	require.Equal(t, []any{"18"}, values)

	req, err = http.NewRequest(http.MethodGet, "/?_groupby=name", nil)
	require.NoError(t, err)
	clause, values = adapter.GroupByClauseValues(req, 1)
	require.Contains(t, clause, `"name"`)
	require.NotContains(t, clause, "HAVING")
	require.Nil(t, values)
}

func TestJoinByRequest(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/public/test?_join=inner:test2:test2.name:$eq:test.name", nil)
	require.NoError(t, err)
	joins, err := adapter.JoinByRequest(req)
	require.NoError(t, err)
	require.Len(t, joins, 1)
	require.Contains(t, joins[0], "INNER JOIN")
	require.Contains(t, joins[0], `"test2"."name" = "test"."name"`)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_join=weird:test2:test2.name:$eq:test.name", nil)
	require.NoError(t, err)
	_, err = adapter.JoinByRequest(req)
	require.Error(t, err)
}

// TestJoinByRequest_Repeated pins that a request may carry more than one
// _join: each clause becomes its own JOIN, in request order, and one invalid
// clause rejects the whole request rather than yielding a partial join list.
func TestJoinByRequest_Repeated(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet,
		"/public/test?_join=inner:test2:test2.name:$eq:test.name"+
			"&_join=left:test3:test3.name:$eq:test.name", nil)
	require.NoError(t, err)
	joins, err := adapter.JoinByRequest(req)
	require.NoError(t, err)
	require.Len(t, joins, 2)
	require.Contains(t, joins[0], "INNER JOIN")
	require.Contains(t, joins[0], `"test2"."name" = "test"."name"`)
	require.Contains(t, joins[1], "LEFT JOIN")
	require.Contains(t, joins[1], `"test3"."name" = "test"."name"`)

	// A second clause that does not parse must not leave the first one standing.
	req, err = http.NewRequest(http.MethodGet,
		"/public/test?_join=inner:test2:test2.name:$eq:test.name"+
			"&_join=weird:test3:test3.name:$eq:test.name", nil)
	require.NoError(t, err)
	joins, err = adapter.JoinByRequest(req)
	require.ErrorIs(t, err, ErrInvalidJoinClause)
	require.Nil(t, joins)

	// The same table joined twice would build a statement Postgres refuses
	// ("table name %q specified more than once"), so it is rejected here.
	req, err = http.NewRequest(http.MethodGet,
		"/public/test?_join=inner:test2:test2.name:$eq:test.name"+
			"&_join=left:test2:test2.name:$eq:test.name", nil)
	require.NoError(t, err)
	joins, err = adapter.JoinByRequest(req)
	require.ErrorIs(t, err, ErrInvalidJoinClause)
	require.Contains(t, err.Error(), `table "test2" is joined more than once`)
	require.Nil(t, joins)

	// The same table under two schemas still exposes one name in the statement.
	req, err = http.NewRequest(http.MethodGet,
		"/public/test?_join=inner:test2:test2.name:$eq:test.name"+
			"&_join=left:public.test2:test2.name:$eq:test.name", nil)
	require.NoError(t, err)
	joins, err = adapter.JoinByRequest(req)
	require.ErrorIs(t, err, ErrInvalidJoinClause)
	require.Nil(t, joins)

	// An empty clause is skipped, as it always was when it was the only one.
	req, err = http.NewRequest(http.MethodGet,
		"/public/test?_join=&_join=inner:test2:test2.name:$eq:test.name", nil)
	require.NoError(t, err)
	joins, err = adapter.JoinByRequest(req)
	require.NoError(t, err)
	require.Len(t, joins, 1)
	require.Contains(t, joins[0], "INNER JOIN")
}

// TestJoinByRequestInSchema pins that a bare target is read from the routed
// schema, the one the ACL checks, and never through search_path
// (GHSA-69h6-wm35-gwfh).
func TestJoinByRequestInSchema(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		schema string
		query  string
		want   []string
		err    error
	}{
		{"bare target takes the routed schema", "api",
			"_join=inner:customers:customers.id:$eq:orders.customer_id",
			[]string{` INNER JOIN "api"."customers" ON "customers"."id" = "orders"."customer_id" `}, nil},
		{"qualified target keeps its own schema", "api",
			"_join=inner:other.customers:customers.id:$eq:orders.customer_id",
			[]string{` INNER JOIN "other"."customers" ON "customers"."id" = "orders"."customer_id" `}, nil},
		{"routed schema with a hyphen", "my-api",
			"_join=left:customers:customers.id:$eq:orders.customer_id",
			[]string{` LEFT JOIN "my-api"."customers" ON "customers"."id" = "orders"."customer_id" `}, nil},
		{"every clause is qualified", "api",
			"_join=inner:customers:customers.id:$eq:orders.customer_id&_join=left:items:items.id:$eq:orders.item_id",
			[]string{
				` INNER JOIN "api"."customers" ON "customers"."id" = "orders"."customer_id" `,
				` LEFT JOIN "api"."items" ON "items"."id" = "orders"."item_id" `,
			}, nil},
		{"bare and qualified spellings of one table collide", "api",
			"_join=inner:customers:customers.id:$eq:orders.customer_id&_join=left:api.customers:customers.id:$eq:orders.customer_id",
			nil, ErrInvalidJoinClause},
		{"a dotted target is refused, not quoted as one bare name", "api",
			"_join=inner:a.b.c:customers.id:$eq:orders.customer_id",
			nil, ErrInvalidIdentifier},
		{"unsafe schema is refused", `api"."x`,
			"_join=inner:customers:customers.id:$eq:orders.customer_id",
			nil, ErrInvalidIdentifier},
		{"no join", "api", "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req, err := http.NewRequest(http.MethodGet, "/db/api/orders?"+tc.query, nil)
			require.NoError(t, err)
			joins, err := testAdapter().JoinByRequestInSchema(req, tc.schema)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, joins)
		})
	}
}

func TestJoinByRequest_Branches(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/public/test", nil)
	require.NoError(t, err)
	joins, err := adapter.JoinByRequest(req)
	require.NoError(t, err)
	require.Nil(t, joins)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_join=left:test2:test2.name:$eq:test.name", nil)
	require.NoError(t, err)
	joins, err = adapter.JoinByRequest(req)
	require.NoError(t, err)
	require.Len(t, joins, 1)
	require.Contains(t, joins[0], "LEFT JOIN")

	req, err = http.NewRequest(http.MethodGet, "/public/test?_join=inner:t:onlyone:$eq:a.c", nil)
	require.NoError(t, err)
	_, err = adapter.JoinByRequest(req)
	require.Error(t, err)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_join=inner:t:t.c:$bad:a.c", nil)
	require.NoError(t, err)
	_, err = adapter.JoinByRequest(req)
	require.Error(t, err)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_join=inner", nil)
	require.NoError(t, err)
	_, err = adapter.JoinByRequest(req)
	require.ErrorIs(t, err, ErrJoinInvalidNumberOfArgs)
}

func TestOrderByRequest(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/public/test?_order=name,-number", nil)
	require.NoError(t, err)
	order, err := adapter.OrderByRequest(req)
	require.NoError(t, err)
	require.Contains(t, order, "ORDER BY")
	require.Contains(t, order, `"name"`)
	require.Contains(t, order, `"number" DESC`)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_order=0name", nil)
	require.NoError(t, err)
	_, err = adapter.OrderByRequest(req)
	require.Error(t, err)
}

func TestOrderByRequest_KNN(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	// _korder alone: nearest-neighbor ordering by L2 distance
	req, err := http.NewRequest(http.MethodGet, "/public/test?_korder=embedding:l2:[1,2,3]", nil)
	require.NoError(t, err)
	order, err := adapter.OrderByRequest(req)
	require.NoError(t, err)
	require.Contains(t, order, "ORDER BY")
	require.Contains(t, order, `"embedding" <-> '[1,2,3]'::vector`)

	// _order and _korder combine into a single ORDER BY, with the KNN distance
	// term LEADING so pgvector can use an ANN index (a preceding regular _order
	// term would force an exact sort).
	req, err = http.NewRequest(http.MethodGet, "/public/test?_order=name&_korder=embedding:cosine:[0.1,0.2]", nil)
	require.NoError(t, err)
	order, err = adapter.OrderByRequest(req)
	require.NoError(t, err)
	require.Contains(t, order, `"name"`)
	require.Contains(t, order, `"embedding" <=> '[0.1,0.2]'::vector`)
	require.Less(t,
		strings.Index(order, `"embedding" <=>`), strings.Index(order, `"name"`),
		"KNN term must lead the ORDER BY, before the regular _order term")

	// invalid metric surfaces an error and empty order
	req, err = http.NewRequest(http.MethodGet, "/public/test?_korder=embedding:bogus:[1,2]", nil)
	require.NoError(t, err)
	order, err = adapter.OrderByRequest(req)
	require.Error(t, err)
	require.Empty(t, order)

	// a non-numeric / malformed vector is rejected (no bytes reach SQL)
	req, err = http.NewRequest(http.MethodGet, "/public/test?_korder=embedding:l2:notavector", nil)
	require.NoError(t, err)
	order, err = adapter.OrderByRequest(req)
	require.Error(t, err)
	require.Empty(t, order)
}

func TestSelectFields(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	sql, err := adapter.SelectFields([]string{"name", "age"})
	require.NoError(t, err)
	require.Contains(t, sql, `"name"`)
	require.Contains(t, sql, `"age"`)

	_, err = adapter.SelectFields(nil)
	require.Error(t, err)
}

func TestSelectFields_Branches(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	sql, err := adapter.SelectFields([]string{"*", "avg:age"})
	require.NoError(t, err)
	require.Contains(t, sql, `*`)
	require.Contains(t, sql, `AVG("age")`)

	// Pre-quoted aggregates produced by the _groupby normalization path must
	// still be accepted verbatim.
	sql, err = adapter.SelectFields([]string{`SUM("salary")`})
	require.NoError(t, err)
	require.Contains(t, sql, `SUM("salary")`)

	sql, err = adapter.SelectFields([]string{`MAX("age")`})
	require.NoError(t, err)
	require.Contains(t, sql, `MAX("age")`)

	sql, err = adapter.SelectFields([]string{`AVG("age") AS "avg_age"`})
	require.NoError(t, err)
	require.Contains(t, sql, `AVG("age") AS "avg_age"`)

	// Plain identifiers are quoted.
	sql, err = adapter.SelectFields([]string{"name"})
	require.NoError(t, err)
	require.Contains(t, sql, `"name"`)

	_, err = adapter.SelectFields([]string{"0bad"})
	require.Error(t, err)
}

// TestSelectFields_Injection guards GHSA-qvx3-q8vx-9q3c: the double-quoted-substring
// fast-path let any _select field carrying a quoted alias reach raw SQL. Each payload
// must now be rejected instead of concatenated.
func TestSelectFields_Injection(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	payloads := []string{
		`(SELECT rolpassword FROM pg_authid WHERE rolname='postgres' LIMIT 1)"h"`,
		`(SELECT pg_read_file('/etc/passwd'))"f"`,
		`(SELECT version())"v"`,
		`pg_sleep(5)"s"`,
		// Subquery-close-and-comment: closes the wrapping subquery early and
		// comments out the real FROM clause, redirecting the SELECT to an
		// arbitrary table (e.g. "id" FROM "public"."secret") s --).
		`"id" FROM "public"."secret") s --`,
	}
	for _, p := range payloads {
		_, err := adapter.SelectFields([]string{p})
		require.ErrorIs(t, err, ErrInvalidIdentifier, "payload must be rejected: %s", p)
	}
}

// Test_sanitizeSelectField exercises the shared validation gate directly.
func Test_sanitizeSelectField(t *testing.T) {
	t.Parallel()

	tests := []struct {
		description string
		field       string
		want        string
		wantErr     bool
	}{
		{"asterisk passes through", "*", "*", false},
		{"table qualified asterisk is quoted", "employee.*", `"employee".*`, false},
		{"schema qualified asterisk is quoted per segment", "public.employee.*", `"public"."employee".*`, false},
		{"invalid table qualified asterisk is rejected", "0bad.*", "", true},
		{"plain identifier is quoted", "name", `"name"`, false},
		{"dotted identifier is quoted per segment", "public.age", `"public"."age"`, false},
		{"colon-syntax aggregate is normalized", "avg:age", `AVG("age")`, false},
		{"bare aggregate keyword is a plain field", "sum", `"sum"`, false},
		{"pre-quoted aggregate is accepted", `SUM("salary")`, `SUM("salary")`, false},
		{"pre-quoted aggregate with alias is accepted", `MAX("age") AS "m"`, `MAX("age") AS "m"`, false},
		{"invalid identifier is rejected", "0bad", "", true},
		{"aliased subselect injection is rejected", `(SELECT version())"v"`, "", true},
		{"non-aggregate function is rejected", `pg_read_file('/etc/passwd')"f"`, "", true},
		{"non-whitelisted quoted func is rejected", `pg_sleep("x")`, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			got, err := sanitizeSelectField(tc.field)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidIdentifier)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestCountByRequest(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/public/test?_count=true", nil)
	require.NoError(t, err)
	count, err := adapter.CountByRequest(req)
	require.NoError(t, err)
	require.Contains(t, count, "COUNT")
}

func TestCountByRequest_WithSelect(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/public/test?_count=name&_select=age", nil)
	require.NoError(t, err)
	count, err := adapter.CountByRequest(req)
	require.NoError(t, err)
	require.Contains(t, count, `COUNT("name")`)
	// _select value is now validated and quoted, not concatenated raw.
	require.Contains(t, count, `, "age"`)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_count=0bad", nil)
	require.NoError(t, err)
	_, err = adapter.CountByRequest(req)
	require.Error(t, err)
}

// TestCountByRequest_Injection guards the second sink: _select interpolated into
// SELECT COUNT(...)%s FROM. Crafted projections from GHSA-qvx3-q8vx-9q3c must be
// rejected, not executed.
func TestCountByRequest_Injection(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	payloads := []string{
		`(SELECT rolpassword FROM pg_authid WHERE rolname='postgres' LIMIT 1)"h"`,
		`(SELECT pg_read_file('/etc/passwd'))"f"`,
		`(SELECT version())"v"`,
		`pg_sleep(5)"s"`,
		`celphone,(SELECT 1)"x"`,
		`pg_sleep("x")`,
		// Comment-based FROM-clause hijack: `* FROM pg_stat_activity--` etc.
		`* FROM pg_stat_activity--`,
		`* FROM pg_shadow--`,
		`table_name FROM information_schema.tables--`,
	}
	for _, p := range payloads {
		req, err := http.NewRequest(http.MethodGet,
			"/public/test?_count=*&_select="+url.QueryEscape(p), nil)
		require.NoError(t, err)
		_, err = adapter.CountByRequest(req)
		require.ErrorIs(t, err, ErrInvalidIdentifier, "payload must be rejected: %s", p)
	}
}

func TestPaginateIfPossible(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	testCases := []struct {
		name      string
		url       string
		expectErr bool
		contains  []string
	}{
		{
			name:     "valid page and size",
			url:      "/public/test?_page=1&_page_size=10",
			contains: []string{"LIMIT", "OFFSET"},
		},
		{
			name:      "invalid page number",
			url:       "/public/test?_page=abc",
			expectErr: true,
		},
		{
			name:      "invalid page size",
			url:       "/public/test?_page=1&_page_size=abc",
			expectErr: true,
		},
		{
			name:     "default page size",
			url:      "/public/test?_page=2",
			contains: []string{"LIMIT 10", "OFFSET"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			require.NoError(t, err)

			page, err := adapter.PaginateIfPossible(req)
			if tc.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			for _, fragment := range tc.contains {
				require.Contains(t, page, fragment)
			}
		})
	}
}

func paginate(t *testing.T, adapter *postgres, rawURL string) (string, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	return adapter.PaginateIfPossible(req)
}

// An unpaged read is no longer unbounded: without _page the adapter still
// emits a LIMIT equal to the configured maximum (10000 when unset).
func TestPaginateDefaultLimit(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	page, err := paginate(t, adapter, "/public/test")
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10000 OFFSET 0", page)

	page, err = paginate(t, adapter, "/public/test?_page_size=10")
	require.NoError(t, err)
	require.Contains(t, page, "OFFSET 0")
}

// The cap follows http.max_rows, and paged requests keep their window.
func TestPaginateIfPossibleMaxRows(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConf()
	cfg.HTTPMaxRows = 50
	adapter := testAdapter(cfg)

	page, err := paginate(t, adapter, "/public/test")
	require.NoError(t, err)
	require.Equal(t, "LIMIT 50 OFFSET 0", page)

	page, err = paginate(t, adapter, "/public/test?_page=3&_page_size=20")
	require.NoError(t, err)
	require.Equal(t, "LIMIT 20 OFFSET 40", page)

	page, err = paginate(t, adapter, "/public/test?_page=2")
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10 OFFSET 10", page)
}

// Paging the adapter cannot honour within the cap is refused instead of being
// coerced or wrapped around.
func TestPaginateRefusesOversizePage(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	testCases := []struct {
		description string
		url         string
	}{
		{description: "non-numeric page size", url: "/public/test?_page_size=x"},
		{description: "offset that overflows int", url: "/public/test?_page=" + strconv.Itoa(int(^uint(0)>>1)) + "&_page_size=10"},
		{description: "repeated page size", url: "/public/test?_page_size=10&_page_size=10001"},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			page, err := paginate(t, adapter, tc.url)
			require.Error(t, err)
			require.Empty(t, page)
		})
	}
}

func TestCatalogSQLBuilders(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	testCases := []struct {
		name string
		got  string
		want string
	}{
		{
			name: "DatabaseWhere empty",
			got:  adapter.DatabaseWhere(""),
			want: statements.DatabasesWhere + " AND datname IN ('" + defaultMockDB + "')",
		},
		{
			name: "DatabaseWhere with request",
			got:  adapter.DatabaseWhere("extra = 1"),
			want: statements.DatabasesWhere + " AND datname IN ('" + defaultMockDB + "') AND extra = 1",
		},
		{
			name: "DatabaseOrderBy explicit",
			got:  adapter.DatabaseOrderBy("ORDER BY x", true),
			want: "ORDER BY x",
		},
		{
			name: "DatabaseOrderBy empty with count",
			got:  adapter.DatabaseOrderBy("", true),
			want: "",
		},
		{
			name: "DatabaseOrderBy empty without count",
			got:  adapter.DatabaseOrderBy("", false),
			want: fmt.Sprintf("\nORDER BY\n\t%s ASC", statements.FieldDatabaseName),
		},
		{
			name: "SchemaOrderBy explicit",
			got:  adapter.SchemaOrderBy("ORDER BY y", true),
			want: "ORDER BY y",
		},
		{
			name: "SchemaOrderBy empty with count",
			got:  adapter.SchemaOrderBy("", true),
			want: "",
		},
		{
			name: "SchemaOrderBy empty without count",
			got:  adapter.SchemaOrderBy("", false),
			want: fmt.Sprintf("\nORDER BY\n\t%s ASC", statements.FieldSchemaName),
		},
		{
			name: "TableClause",
			got:  adapter.TableClause(),
			want: statements.TablesSelect,
		},
		{
			name: "TableWhere empty",
			got:  adapter.TableWhere(""),
			want: statements.TablesWhere,
		},
		{
			name: "TableWhere with request",
			got:  adapter.TableWhere("requestWhere"),
			want: fmt.Sprintf("%v AND requestWhere", statements.TablesWhere),
		},
		{
			name: "TableOrderBy explicit",
			got:  adapter.TableOrderBy("ORDER BY z"),
			want: "ORDER BY z",
		},
		{
			name: "TableOrderBy empty",
			got:  adapter.TableOrderBy(""),
			want: statements.TablesOrderBy,
		},
		{
			name: "SchemaTablesClause",
			got:  adapter.SchemaTablesClause(),
			want: statements.SchemaTablesSelect,
		},
		{
			name: "SchemaTablesWhere empty",
			got:  adapter.SchemaTablesWhere(""),
			want: statements.SchemaTablesWhere,
		},
		{
			name: "SchemaTablesWhere with request",
			got:  adapter.SchemaTablesWhere("requestWhere"),
			want: fmt.Sprintf("%v AND requestWhere", statements.SchemaTablesWhere),
		},
		{
			name: "SchemaTablesOrderBy explicit",
			got:  adapter.SchemaTablesOrderBy("ORDER BY t"),
			want: "ORDER BY t",
		},
		{
			name: "SchemaTablesOrderBy empty",
			got:  adapter.SchemaTablesOrderBy(""),
			want: statements.SchemaTablesOrderBy,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.got)
		})
	}
}

func TestNormalizeColumn(t *testing.T) {
	t.Parallel()

	got, err := normalizeColumn("name")
	require.NoError(t, err)
	require.Equal(t, "name", got)

	got, err = normalizeColumn("avg:age")
	require.NoError(t, err)
	require.Equal(t, `AVG("age")`, got)

	_, err = normalizeColumn("invalid:age")
	require.Error(t, err)
}

func TestNormalizeAll(t *testing.T) {
	t.Parallel()

	cols, err := normalizeAll([]string{"name", "max:age"})
	require.NoError(t, err)
	require.Equal(t, []string{"name", `MAX("age")`}, cols)

	_, err = normalizeAll([]string{"bad:col"})
	require.Error(t, err)
}

func TestDatabaseClause(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/databases", nil)
	require.NoError(t, err)
	query, hasCount := adapter.DatabaseClause(req)
	require.False(t, hasCount)
	require.Contains(t, query, "datname")

	req, err = http.NewRequest(http.MethodGet, "/databases?_count=true", nil)
	require.NoError(t, err)
	_, hasCount = adapter.DatabaseClause(req)
	require.True(t, hasCount)
}

func TestSchemaClause(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/schemas", nil)
	require.NoError(t, err)
	query, hasCount := adapter.SchemaClause(req)
	require.False(t, hasCount)
	require.Contains(t, query, "schema_name")

	req, err = http.NewRequest(http.MethodGet, "/schemas?_count=true", nil)
	require.NoError(t, err)
	_, hasCount = adapter.SchemaClause(req)
	require.True(t, hasCount)
}

func TestSelectInsertDeleteUpdateSQL(t *testing.T) {

	t.Parallel()

	adapter := testAdapter()

	selectSQL := adapter.SelectSQL("SELECT", "db", "public", "users")
	require.Contains(t, selectSQL, `"db"."public"."users"`)

	insertSQL := adapter.InsertSQL("db", "public", "users", "name", "$1")
	require.Contains(t, insertSQL, "INSERT INTO")
	require.Contains(t, insertSQL, "users")

	deleteSQL := adapter.DeleteSQL("db", "public", "users")
	require.Contains(t, deleteSQL, "DELETE FROM")

	updateSQL := adapter.UpdateSQL("db", "public", "users", `"name"=$1`)
	require.Contains(t, updateSQL, "UPDATE")
	require.Contains(t, updateSQL, `"name"=$1`)
}

func TestPhysicalNameWithRegistry(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(&config.Prest{
		PGDatabase: "legacy-db",
		Databases: []config.DatabaseConf{
			{Alias: "tenant-a", Database: "app_a"},
			{Alias: "tenant-b", Database: "app_b", URL: "postgres://u:p@host:5432/app_b"},
		},
	})

	require.Equal(t, "app_a", adapter.PhysicalName("tenant-a"))
	require.Equal(t, "app_b", adapter.PhysicalName("tenant-b"))
	require.Equal(t, "legacy-db", adapter.PhysicalName(""))
	require.Equal(t, "legacy-db", adapter.PhysicalName("legacy-db"))
}

func TestSelectSQLUsesPhysicalName(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(&config.Prest{
		Databases: []config.DatabaseConf{
			{Alias: "tenant-a", Database: "app_a"},
		},
	})
	sql := adapter.SelectSQL("SELECT", "tenant-a", "public", "users")
	require.Contains(t, sql, `"public"."users"`)
	require.NotContains(t, sql, `"app_a"`)
}

func TestIsRegistered(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(&config.Prest{
		Databases: []config.DatabaseConf{{Alias: "tenant-a", Database: "app_a"}},
	})
	require.True(t, adapter.IsRegistered("tenant-a"))
	require.False(t, adapter.IsRegistered("unknown"))

	// Without a registry only pg.database and pg.allowed_databases are
	// reachable; any other name would open a new pool on the host.
	legacyCfg := defaultTestConf()
	legacyCfg.AllowedDatabases = []string{"analytics"}
	legacyAdapter := testAdapter(legacyCfg)
	require.True(t, legacyAdapter.IsRegistered(legacyCfg.PGDatabase))
	require.True(t, legacyAdapter.IsRegistered("analytics"))
	require.False(t, legacyAdapter.IsRegistered("anything"))
	require.False(t, legacyAdapter.IsRegistered(""))
}

func TestTablePermissionsTenantPrecedence(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(&config.Prest{
		AccessConf: config.AccessConf{
			Restrict: true,
			Tables: []config.TablesConf{
				{Name: "users", Permissions: []string{"read"}, Fields: []string{"id"}},
				{Schema: "public", Name: "users", Permissions: []string{"write"}, Fields: []string{"name"}},
				{Database: "tenant-a", Schema: "public", Name: "users", Permissions: []string{"delete"}, Fields: []string{"email"}},
			},
		},
	})

	require.True(t, adapter.TablePermissions("tenant-a", "public", "users", "delete", ""))
	require.False(t, adapter.TablePermissions("tenant-a", "public", "users", "read", ""))
	require.True(t, adapter.TablePermissions("tenant-b", "public", "users", "write", ""))
	require.True(t, adapter.TablePermissions("tenant-b", "other", "users", "read", ""))
}

func TestTablePermissions(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(permissionTestConf())

	testCases := []struct {
		name       string
		table      string
		permission string
		userName   string
		want       bool
	}{
		{"read allowed", "test_readonly_access", "read", "", true},
		{"read denied", "test_write_and_delete_access", "read", "", false},
		{"write allowed", "test_write_and_delete_access", "write", "", true},
		{"write denied", "test_readonly_access", "write", "", false},
		{"ignored table", "ignored_table", "write", "", true},
		{"missing table", "test_permission_does_not_exist", "read", "", false},
		{"user write override", "no_user_write_table", "write", "foo_read", true},
		{"user read denied on write-only", "no_user_write_table", "read", "foo_read", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := adapter.TablePermissions("", "", tc.table, tc.permission, tc.userName)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestTablePermissionsUnrestrict(t *testing.T) {
	t.Parallel()

	cfg := permissionTestConf()
	cfg.AccessConf.Restrict = false
	adapter := testAdapter(cfg)

	got := adapter.TablePermissions("", "", "any_table", "read", "")
	require.True(t, got)
}

func TestFieldsPermissions(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(permissionTestConf())

	req, err := http.NewRequest(http.MethodGet, "/public/test?_select=name,surname", nil)
	require.NoError(t, err)
	fields, err := adapter.FieldsPermissions(req, "", "public", "test_fields_access", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"name", "surname"}, fields)

	req, err = http.NewRequest(http.MethodGet, "/public/test", nil)
	require.NoError(t, err)
	fields, err = adapter.FieldsPermissions(req, "", "public", "test_fields_access", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"name", "surname"}, fields)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_select=name,surname", nil)
	require.NoError(t, err)
	fields, err = adapter.FieldsPermissions(req, "", "public", "test_fields_access", "delete", "")
	require.NoError(t, err)
	require.Equal(t, []string{"name", "surname"}, fields)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_select=name", nil)
	require.NoError(t, err)
	fields, err = adapter.FieldsPermissions(req, "", "public", "test_readonly_access", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"name"}, fields)

	req, err = http.NewRequest(http.MethodGet, "/public/test", nil)
	require.NoError(t, err)
	fields, err = adapter.FieldsPermissions(req, "", "public", "test_readonly_access", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"*"}, fields)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_select=max:age&_groupby=status", nil)
	require.NoError(t, err)
	fields, err = adapter.FieldsPermissions(req, "", "public", "test_readonly_access", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{`MAX("age")`}, fields)

	req, err = http.NewRequest(http.MethodGet, "/public/test", nil)
	require.NoError(t, err)
	fields, err = adapter.FieldsPermissions(req, "", "public", "no_user_write_table", "write", "foo_read")
	require.NoError(t, err)
	require.Equal(t, []string{"name"}, fields)
}

func TestFieldsPermissions_RestrictBranches(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(permissionTestConf())

	req, err := http.NewRequest(http.MethodGet, "/public/test?_select=name", nil)
	require.NoError(t, err)
	fields, err := adapter.FieldsPermissions(req, "", "public", "test_readonly_access", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"name"}, fields)

	req, err = http.NewRequest(http.MethodGet, "/public/test?_select=invalid:field&_groupby=status", nil)
	require.NoError(t, err)
	_, err = adapter.FieldsPermissions(req, "", "public", "test_readonly_access", "read", "")
	require.Error(t, err)
}

// The configured list limits "delete" too, so the controller can check the
// columns a DELETE filters by (GHSA-85q4-xhmq-ghr6).
func TestFieldsPermissions_DeleteUsesConfiguredFields(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(permissionTestConf())
	req, err := http.NewRequest(http.MethodDelete, "/public/test", nil)
	require.NoError(t, err)

	fields, err := adapter.FieldsPermissions(req, "", "public", "test_write_and_delete_access", "delete", "")
	require.NoError(t, err)
	require.Equal(t, []string{"name", "surname"}, fields)

	// A rule that does not grant delete says nothing about its columns.
	fields, err = adapter.FieldsPermissions(req, "", "public", "test_fields_access", "delete", "")
	require.NoError(t, err)
	require.Equal(t, []string{"*"}, fields)

	adapter.cfg.AccessConf.Restrict = false
	fields, err = adapter.FieldsPermissions(req, "", "public", "test_write_and_delete_access", "delete", "")
	require.NoError(t, err)
	require.Equal(t, []string{"*"}, fields)
}

func TestFieldsByPermission(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(permissionTestConf())

	fields := adapter.fieldsByPermission("", "public", "test_fields_access", "read", "")
	require.Equal(t, []string{"name", "surname"}, fields)

	fields = adapter.fieldsByPermission("", "public", "test_write_and_delete_access", "read", "foo_read")
	require.Equal(t, []string{"*"}, fields)

	fields = adapter.fieldsByPermission("", "public", "no_user_write_table", "write", "foo_read")
	require.Equal(t, []string{"name"}, fields)
}

func TestCheckField(t *testing.T) {
	t.Parallel()

	fields := []string{"name", "age"}
	require.Equal(t, "name", checkField("name", fields))
	require.Equal(t, `SUM("age")`, checkField(`SUM("age")`, fields))
	require.Empty(t, checkField("missing", fields))
}

func Test_isTopLevelOrSeparator(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		v    string
		i    int
		want bool
	}{
		{
			name: "top level OR with spaces",
			v:    "name=$eq.a OR phone=$eq.b",
			i:    11,
			want: true,
		},
		{
			name: "case insensitive or",
			v:    "name=$eq.a or phone=$eq.b",
			i:    11,
			want: true,
		},
		{
			name: "OR at start with trailing space",
			v:    "OR name=$eq.a",
			i:    0,
			want: true,
		},
		{
			name: "legacy pipe separator not OR",
			v:    "name=$eq.a||phone=$eq.b",
			i:    11,
			want: false,
		},
		{
			name: "OR inside word",
			v:    "color=$eq.red",
			i:    1,
			want: false,
		},
		{
			name: "OR without leading whitespace",
			v:    "aOR b",
			i:    1,
			want: false,
		},
		{
			name: "OR without trailing whitespace",
			v:    "a ORb",
			i:    2,
			want: false,
		},
		{
			name: "OR at end of string",
			v:    "a OR",
			i:    2,
			want: false,
		},
		{
			name: "index past string",
			v:    "a OR b",
			i:    10,
			want: false,
		},
		{
			name: "single character string",
			v:    "O",
			i:    0,
			want: false,
		},
		{
			name: "index on space before OR",
			v:    `title=$eq."foo OR bar"`,
			i:    14,
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isTopLevelOrSeparator(tt.v, tt.i)
			require.Equal(t, tt.want, got)
		})
	}
}

func Test_splitTopLevelOrGroup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		v    string
		want []string
	}{
		{
			name: "explicit OR separator",
			v:    "name=$eq.prest OR phoneNumber=$eq.123",
			want: []string{"name=$eq.prest", "phoneNumber=$eq.123"},
		},
		{
			name: "case insensitive or",
			v:    "name=$ilike.%25val%25 or phoneNumber=$eq.123",
			want: []string{"name=$ilike.%25val%25", "phoneNumber=$eq.123"},
		},
		{
			name: "legacy pipe separator",
			v:    "name=$eq.prest||phoneNumber=$eq.123",
			want: []string{"name=$eq.prest", "phoneNumber=$eq.123"},
		},
		{
			name: "three parts",
			v:    "a=$eq.1 OR b=$eq.2 OR c=$eq.3",
			want: []string{"a=$eq.1", "b=$eq.2", "c=$eq.3"},
		},
		{
			name: "single part without separator",
			v:    "name=$eq.prest",
			want: []string{"name=$eq.prest"},
		},
		{
			name: "OR inside double quoted value",
			v:    `title=$eq."foo OR bar" OR phoneNumber=$eq.123`,
			want: []string{`title=$eq."foo OR bar"`, "phoneNumber=$eq.123"},
		},
		{
			name: "OR inside single quoted value",
			v:    "title=$eq.'foo OR bar' OR phoneNumber=$eq.123",
			want: []string{"title=$eq.'foo OR bar'", "phoneNumber=$eq.123"},
		},
		{
			name: "escaped double quote inside value",
			v:    `name=$eq."foo""bar" OR age=$gt.18`,
			want: []string{`name=$eq."foo""bar"`, "age=$gt.18"},
		},
		{
			name: "OR inside word not split",
			v:    "color=$eq.red",
			want: []string{"color=$eq.red"},
		},
		{
			name: "empty string",
			v:    "",
			want: []string{},
		},
		{
			name: "trims surrounding whitespace",
			v:    "  name=$eq.a   OR   phone=$eq.b  ",
			want: []string{"name=$eq.a", "phone=$eq.b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitTopLevelOrGroup(tt.v)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestSplitTopLevelOrGroup_EscapedSingleQuote(t *testing.T) {
	t.Parallel()

	got := splitTopLevelOrGroup("name=$eq.'foo''bar' OR age=$gt.18")
	require.Equal(t, []string{"name=$eq.'foo''bar'", "age=$gt.18"}, got)
}

func Test_postgres_whereKeyAndValue(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	tests := []struct {
		name     string
		rawKey   string
		v        string
		wantKey  string
		wantVals []interface{}
		wantErr  error
		errMsg   string
	}{
		{
			name:     "explicit equality",
			rawKey:   "name",
			v:        "$eq.prest",
			wantKey:  `"name" = $1`,
			wantVals: []interface{}{"prest"},
		},
		{
			name:     "implicit equality",
			rawKey:   "name",
			v:        "prest",
			wantKey:  `"name" = $1`,
			wantVals: []interface{}{"prest"},
		},
		{
			name:     "table alias",
			rawKey:   "c.test",
			v:        "$eq.cool",
			wantKey:  `"c"."test" = $1`,
			wantVals: []interface{}{"cool"},
		},
		{
			name:     "like operator",
			rawKey:   "name",
			v:        "$like.%25val%25",
			wantKey:  `"name" LIKE $1`,
			wantVals: []interface{}{"%25val%25"},
		},
		{
			name:     "in operator",
			rawKey:   "name",
			v:        "$in.foo,bar",
			wantKey:  `"name" IN ($1,$2)`,
			wantVals: []interface{}{"foo", "bar"},
		},
		{
			name:     "not in operator",
			rawKey:   "name",
			v:        "$nin.foo,bar",
			wantKey:  `"name" NOT IN ($1,$2)`,
			wantVals: []interface{}{"foo", "bar"},
		},
		{
			name:     "any operator",
			rawKey:   "name",
			v:        "$any.foo,bar",
			wantKey:  `"name" = ANY ($1)`,
			wantVals: []interface{}{`{"foo","bar"}`},
		},
		{
			name:     "some operator",
			rawKey:   "name",
			v:        "$some.foo,bar",
			wantKey:  `"name" = SOME ($1)`,
			wantVals: []interface{}{`{"foo","bar"}`},
		},
		{
			name:     "all operator",
			rawKey:   "name",
			v:        "$all.foo,bar",
			wantKey:  `"name" = ALL ($1)`,
			wantVals: []interface{}{`{"foo","bar"}`},
		},
		{
			name:     "contains operator with one element",
			rawKey:   "tags",
			v:        "$contains.foo",
			wantKey:  `"tags" @> $1`,
			wantVals: []interface{}{`{"foo"}`},
		},
		{
			name:     "contains operator with several elements",
			rawKey:   "tags",
			v:        "$contains.foo,bar",
			wantKey:  `"tags" @> $1`,
			wantVals: []interface{}{`{"foo","bar"}`},
		},
		{
			name:     "contains operator escapes array syntax in elements",
			rawKey:   "tags",
			v:        `$contains.a"b\c`,
			wantKey:  `"tags" @> $1`,
			wantVals: []interface{}{`{"a\"b\\c"}`},
		},
		{
			name:    "contains operator rejected on a jsonb text field",
			rawKey:  "data->>tags:jsonb",
			v:       "$contains.foo",
			wantErr: ErrInvalidOperator,
		},
		{
			name:    "is null operator",
			rawKey:  "name",
			v:       "$null.",
			wantKey: `"name" IS NULL`,
		},
		{
			name:    "is not null operator",
			rawKey:  "name",
			v:       "$notnull.",
			wantKey: `"name" IS NOT NULL`,
		},
		{
			name:    "is true operator",
			rawKey:  "name",
			v:       "$true.",
			wantKey: `"name" IS TRUE`,
		},
		{
			name:    "is not true operator",
			rawKey:  "name",
			v:       "$nottrue.",
			wantKey: `"name" IS NOT TRUE`,
		},
		{
			name:    "is false operator",
			rawKey:  "name",
			v:       "$false.",
			wantKey: `"name" IS FALSE`,
		},
		{
			name:    "is not false operator",
			rawKey:  "name",
			v:       "$notfalse.",
			wantKey: `"name" IS NOT FALSE`,
		},
		{
			name:     "jsonb not in operator",
			rawKey:   "data->>status:jsonb",
			v:        "$nin.open,closed",
			wantKey:  `"data"->>'status' NOT IN ($1,$2)`,
			wantVals: []interface{}{"open", "closed"},
		},
		{
			name:     "jsonb any operator",
			rawKey:   "data->>status:jsonb",
			v:        "$any.open,closed",
			wantKey:  `"data"->>'status' = ANY ($1)`,
			wantVals: []interface{}{`{"open","closed"}`},
		},
		{
			name:    "jsonb is not null operator",
			rawKey:  "data->>status:jsonb",
			v:       "$notnull.",
			wantKey: `"data"->>'status' IS NOT NULL`,
		},
		{
			name:     "jsonb field",
			rawKey:   "data->>description:jsonb",
			v:        "$eq.testing",
			wantKey:  `"data"->>'description' = $1`,
			wantVals: []interface{}{"testing"},
		},
		{
			name:     "tsquery field",
			rawKey:   "name:tsquery",
			v:        "prest",
			wantKey:  `"name" @@ to_tsquery($1)`,
			wantVals: []interface{}{"prest"},
		},
		{
			// Unquoted, Postgres reads current_user as the connected role.
			name:     "tsquery keyword is a column name",
			rawKey:   "current_user:tsquery",
			v:        "postgres",
			wantKey:  `"current_user" @@ to_tsquery($1)`,
			wantVals: []interface{}{"postgres"},
		},
		{
			name:     "tsquery qualified column",
			rawKey:   "docs.name:tsquery",
			v:        "prest",
			wantKey:  `"docs"."name" @@ to_tsquery($1)`,
			wantVals: []interface{}{"prest"},
		},
		{
			name:     "tsquery field with config",
			rawKey:   "name$english:tsquery",
			v:        "prest",
			wantKey:  `"name" @@ to_tsquery($1::regconfig, $2)`,
			wantVals: []interface{}{"english", "prest"},
		},
		{
			// GHSA-cjh5-49mf-7224: a backslash before the quote breaks
			// quote-doubling under standard_conforming_strings=off, so the
			// value must only ever travel as a bound parameter.
			name:     "tsquery backslash quote payload is bound",
			rawKey:   "name:tsquery",
			v:        `\' OR 1=1--`,
			wantKey:  `"name" @@ to_tsquery($1)`,
			wantVals: []interface{}{`\' OR 1=1--`},
		},
		{
			name:     "tsquery backslash quote paren payload is bound",
			rawKey:   "name:tsquery",
			v:        `\') OR 1=1--`,
			wantKey:  `"name" @@ to_tsquery($1)`,
			wantVals: []interface{}{`\') OR 1=1--`},
		},
		{
			name:     "tsquery payload with config is bound",
			rawKey:   "name$simple:tsquery",
			v:        `\') OR 1=1--`,
			wantKey:  `"name" @@ to_tsquery($1::regconfig, $2)`,
			wantVals: []interface{}{"simple", `\') OR 1=1--`},
		},
		{
			name:    "tsquery invalid config identifier",
			rawKey:  "name$eng'lish:tsquery",
			v:       "prest",
			wantErr: ErrInvalidIdentifier,
		},
		{
			name:    "tsquery invalid column identifier",
			rawKey:  "na'me:tsquery",
			v:       "prest",
			wantErr: ErrInvalidIdentifier,
		},
		{
			name:     "ltree left ancestor",
			rawKey:   "path",
			v:        "$ltreelanc.Top.*",
			wantKey:  `"path" @> $1`,
			wantVals: []interface{}{"Top.*"},
		},
		{
			name:     "value keeps an operator-like sequence after the operator",
			rawKey:   "name",
			v:        "$eq.a$bc.d",
			wantKey:  `"name" = $1`,
			wantVals: []interface{}{"a$bc.d"},
		},
		{
			name:     "value with an operator-like suffix and no operator",
			rawKey:   "name",
			v:        "cost$usd",
			wantKey:  `"name" = $1`,
			wantVals: []interface{}{"cost$usd"},
		},
		{
			name:     "value starting with an operator can be escaped with $eq",
			rawKey:   "name",
			v:        "$eq.$gt.5",
			wantKey:  `"name" = $1`,
			wantVals: []interface{}{"$gt.5"},
		},
		{
			name:     "list items keep operator-like sequences",
			rawKey:   "name",
			v:        "$in.a$bc.d,e$fg.h",
			wantKey:  `"name" IN ($1,$2)`,
			wantVals: []interface{}{"a$bc.d", "e$fg.h"},
		},
		{
			name:     "jsonb value keeps an operator-like sequence",
			rawKey:   "data->>name:jsonb",
			v:        "$eq.a$bc.d",
			wantKey:  `"data"->>'name' = $1`,
			wantVals: []interface{}{"a$bc.d"},
		},
		{
			name:     "space still separates an operator from its value",
			rawKey:   "age",
			v:        "$gt 18",
			wantKey:  `"age" > $1`,
			wantVals: []interface{}{"18"},
		},
		{
			name:     "dollar amount is a value",
			rawKey:   "price",
			v:        "$100",
			wantKey:  `"price" = $1`,
			wantVals: []interface{}{"$100"},
		},
		{
			name:    "empty value",
			rawKey:  "name",
			v:       "",
			wantErr: ErrInvalidOperator,
		},
		{
			name:    "invalid operator",
			rawKey:  "name",
			v:       "$bad.value",
			wantErr: ErrInvalidOperator,
		},
		{
			name:    "invalid identifier",
			rawKey:  "0name",
			v:       "$eq.x",
			wantErr: ErrInvalidIdentifier,
		},
		{
			name:   "unknown type suffix",
			rawKey: "name:unknown",
			v:      "$eq.x",
			errMsg: "unknown type suffix",
		},
		{
			name:     "vecdist l2 less-than threshold",
			rawKey:   "embedding:vecdist",
			v:        "l2:lt:[1,2,3]:0.5",
			wantKey:  `("embedding" <-> $1::vector) < $2`,
			wantVals: []interface{}{"[1,2,3]", 0.5},
		},
		{
			name:     "vecdist cosine less-than-equal on aliased column",
			rawKey:   "d.embedding:vecdist",
			v:        "cosine:lte:[0.1,0.2]:0.25",
			wantKey:  `("d"."embedding" <=> $1::vector) <= $2`,
			wantVals: []interface{}{"[0.1,0.2]", 0.25},
		},
		{
			name:    "vecdist missing threshold",
			rawKey:  "embedding:vecdist",
			v:       "l2:lt:[1,2,3]",
			wantErr: ErrInvalidVectorFilter,
		},
		{
			name:    "vecdist invalid metric",
			rawKey:  "embedding:vecdist",
			v:       "bogus:lt:[1,2,3]:0.5",
			wantErr: ErrInvalidVectorMetric,
		},
		{
			name:    "vecdist non-comparison operator rejected",
			rawKey:  "embedding:vecdist",
			v:       "l2:like:[1,2,3]:0.5",
			wantErr: ErrInvalidOperator,
		},
		{
			name:    "vecdist invalid vector",
			rawKey:  "embedding:vecdist",
			v:       "l2:lt:[a,b]:0.5",
			wantErr: ErrInvalidVector,
		},
		{
			name:    "vecdist non-numeric threshold",
			rawKey:  "embedding:vecdist",
			v:       "l2:lt:[1,2,3]:notanumber",
			wantErr: ErrInvalidVectorThreshold,
		},
		{
			name:    "vecdist invalid column identifier",
			rawKey:  "0col:vecdist",
			v:       "l2:lt:[1,2,3]:0.5",
			wantErr: ErrInvalidIdentifier,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pid := 1
			gotKey, gotVals, err := adapter.whereKeyAndValue(tt.rawKey, tt.v, &pid)

			if tt.errMsg != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.errMsg)
				return
			}

			if tt.wantErr != nil {
				require.Error(t, err)
				require.ErrorIs(t, err, tt.wantErr)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.wantKey, gotKey)
			require.Equal(t, tt.wantVals, gotVals)
		})
	}
}

func Test_postgres_whereKeyAndValue_tsqueryPlaceholderIDs(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()

	tests := []struct {
		name     string
		rawKey   string
		startPID int
		wantKey  string
		wantVals []interface{}
		wantErr  error
	}{
		{
			name:     "value numbered from pid 1",
			rawKey:   "name:tsquery",
			startPID: 1,
			wantKey:  `"name" @@ to_tsquery($1)`,
			wantVals: []interface{}{"prest"},
		},
		{
			name:     "value numbered from pid 7",
			rawKey:   "name:tsquery",
			startPID: 7,
			wantKey:  `"name" @@ to_tsquery($7)`,
			wantVals: []interface{}{"prest"},
		},
		{
			name:     "config and value numbered from pid 7",
			rawKey:   "name$english:tsquery",
			startPID: 7,
			wantKey:  `"name" @@ to_tsquery($7::regconfig, $8)`,
			wantVals: []interface{}{"english", "prest"},
		},
		{
			name:     "invalid config leaves pid unchanged",
			rawKey:   "name$eng'lish:tsquery",
			startPID: 7,
			wantErr:  ErrInvalidIdentifier,
		},
		{
			name:     "invalid column leaves pid unchanged",
			rawKey:   "na'me$english:tsquery",
			startPID: 7,
			wantErr:  ErrInvalidIdentifier,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pid := tt.startPID
			gotKey, gotVals, err := adapter.whereKeyAndValue(tt.rawKey, "prest", &pid)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.Empty(t, gotKey)
				require.Nil(t, gotVals)
				require.Equal(t, tt.startPID, pid, "pid must not move on error")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantKey, gotKey)
			require.Equal(t, tt.wantVals, gotVals)
			require.Equal(t, tt.startPID+len(gotVals), pid, "pid must advance by the number of bound values")
		})
	}
}

func Test_sliceToJSONList(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		ifaceSlice interface{}
		want       string
		wantErr    error
	}{
		{
			name:       "nil slice",
			ifaceSlice: nil,
			want:       "[]",
			wantErr:    ErrEmptyOrInvalidSlice,
		},
		{
			name:       "empty string slice",
			ifaceSlice: []string{},
			want:       "[]",
		},
		{
			name:       "string values quoted",
			ifaceSlice: []string{"a", "b"},
			want:       `["a", "b"]`,
		},
		{
			name:       "int values unquoted",
			ifaceSlice: []int{1, 2, 3},
			want:       `[1, 2, 3]`,
		},
		{
			name:       "float64 values unquoted",
			ifaceSlice: []float64{1.5, 2},
			want:       `[1.5, 2]`,
		},
		{
			name:       "mixed interface slice",
			ifaceSlice: []interface{}{1, "two", 3.5},
			want:       `[1, "two", 3.5]`,
		},
		{
			name:       "single string element",
			ifaceSlice: []string{"only"},
			want:       `["only"]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sliceToJSONList(tt.ifaceSlice, nil)

			if tt.wantErr != nil {
				require.Error(t, err)
				require.ErrorIs(t, err, tt.wantErr)
				require.Equal(t, tt.want, got)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func Test_postgres_BatchInsertCopy(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) *postgres
		dbname  string
		schema  string
		table   string
		keys    []string
		values  []interface{}
		wantErr string
	}{
		{
			name: "connection error",
			setup: func(t *testing.T) *postgres {
				return withFailingDBConnect(t, "connect failed")
			},
			dbname:  defaultMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{"name"},
			values:  []interface{}{"alice"},
			wantErr: "connect",
		},
		{
			name: "begin error",
			setup: func(t *testing.T) *postgres {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin().WillReturnError(errors.New("begin failed"))
				return adapter
			},
			dbname:  defaultMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{"name"},
			values:  []interface{}{"alice"},
			wantErr: "begin failed",
		},
		{
			name: "invalid quoted key",
			setup: func(t *testing.T) *postgres {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				mock.ExpectRollback()
				return adapter
			},
			dbname:  defaultMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{`"unclosed`},
			values:  []interface{}{"alice"},
			wantErr: "invalid syntax",
		},
		{
			name: "prepare error",
			setup: func(t *testing.T) *postgres {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				mock.ExpectPrepare(`COPY "public"."users"`).WillReturnError(errors.New("prepare failed"))
				mock.ExpectRollback()
				return adapter
			},
			dbname:  defaultMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{"name"},
			values:  []interface{}{"alice"},
			wantErr: "prepare failed",
		},
		{
			name: "exec error",
			setup: func(t *testing.T) *postgres {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				prep := mock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("alice").WillReturnError(errors.New("exec failed"))
				mock.ExpectRollback()
				return adapter
			},
			dbname:  defaultMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{"name"},
			values:  []interface{}{"alice"},
			wantErr: "exec failed",
		},
		{
			name: "success single row",
			setup: func(t *testing.T) *postgres {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				prep := mock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("alice").WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectCommit()
				return adapter
			},
			dbname: defaultMockDB,
			schema: "public",
			table:  "users",
			keys:   []string{"name"},
			values: []interface{}{"alice"},
		},
		{
			name: "success quoted keys",
			setup: func(t *testing.T) *postgres {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				prep := mock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("a", 1).WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectCommit()
				return adapter
			},
			dbname: defaultMockDB,
			schema: "public",
			table:  "users",
			keys:   []string{`"name"`, `"age"`},
			values: []interface{}{"a", 1},
		},
		{
			name: "success two rows",
			setup: func(t *testing.T) *postgres {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				prep := mock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("a", 1).WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WithArgs("b", 2).WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectCommit()
				return adapter
			},
			dbname: defaultMockDB,
			schema: "public",
			table:  "users",
			keys:   []string{"name", "age"},
			values: []interface{}{"a", 1, "b", 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter := New(defaultTestConf()).(*postgres)
			if tt.setup != nil {
				adapter = tt.setup(t)
			}

			sc := adapter.BatchInsertCopy(tt.dbname, tt.schema, tt.table, tt.keys, tt.values...)
			if tt.wantErr != "" {
				require.Error(t, sc.Err())
				require.Contains(t, sc.Err().Error(), tt.wantErr)
				return
			}
			require.NoError(t, sc.Err())
		})
	}
}

func Test_postgres_BatchInsertCopyCtx(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) (*postgres, context.Context)
		dbname  string
		schema  string
		table   string
		keys    []string
		values  []interface{}
		wantErr string
	}{
		{
			name: "connection error for context database",
			setup: func(t *testing.T) (*postgres, context.Context) {
				adapter := withFailingDBConnect(t, "connect failed")
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				return adapter, ctx
			},
			dbname:  contextMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{"name"},
			values:  []interface{}{"alice"},
			wantErr: "connect",
		},
		{
			name: "begin error",
			setup: func(t *testing.T) (*postgres, context.Context) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectBegin().WillReturnError(errors.New("begin failed"))
				return adapter, ctx
			},
			dbname:  contextMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{"name"},
			values:  []interface{}{"alice"},
			wantErr: "begin failed",
		},
		{
			name: "invalid quoted key",
			setup: func(t *testing.T) (*postgres, context.Context) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectBegin()
				ctxMock.ExpectRollback()
				return adapter, ctx
			},
			dbname:  contextMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{`"unclosed`},
			values:  []interface{}{"alice"},
			wantErr: "invalid syntax",
		},
		{
			name: "prepare error",
			setup: func(t *testing.T) (*postgres, context.Context) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectBegin()
				ctxMock.ExpectPrepare(`COPY "public"."users"`).WillReturnError(errors.New("prepare failed"))
				ctxMock.ExpectRollback()
				return adapter, ctx
			},
			dbname:  contextMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{"name"},
			values:  []interface{}{"alice"},
			wantErr: "prepare failed",
		},
		{
			name: "exec error",
			setup: func(t *testing.T) (*postgres, context.Context) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectBegin()
				prep := ctxMock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("alice").WillReturnError(errors.New("exec failed"))
				ctxMock.ExpectRollback()
				return adapter, ctx
			},
			dbname:  contextMockDB,
			schema:  "public",
			table:   "users",
			keys:    []string{"name"},
			values:  []interface{}{"alice"},
			wantErr: "exec failed",
		},
		{
			name: "success single row",
			setup: func(t *testing.T) (*postgres, context.Context) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectBegin()
				prep := ctxMock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("alice").WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
				ctxMock.ExpectCommit()
				return adapter, ctx
			},
			dbname: contextMockDB,
			schema: "public",
			table:  "users",
			keys:   []string{"name"},
			values: []interface{}{"alice"},
		},
		{
			name: "success quoted keys",
			setup: func(t *testing.T) (*postgres, context.Context) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectBegin()
				prep := ctxMock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("a", 1).WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
				ctxMock.ExpectCommit()
				return adapter, ctx
			},
			dbname: contextMockDB,
			schema: "public",
			table:  "users",
			keys:   []string{`"name"`, `"age"`},
			values: []interface{}{"a", 1},
		},
		{
			name: "success two rows",
			setup: func(t *testing.T) (*postgres, context.Context) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectBegin()
				prep := ctxMock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("a", 1).WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WithArgs("b", 2).WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
				ctxMock.ExpectCommit()
				return adapter, ctx
			},
			dbname: contextMockDB,
			schema: "public",
			table:  "users",
			keys:   []string{"name", "age"},
			values: []interface{}{"a", 1, "b", 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter, ctx := New(defaultTestConf()).(*postgres), context.Background()
			if tt.setup != nil {
				adapter, ctx = tt.setup(t)
			}

			sc := adapter.BatchInsertCopyCtx(ctx, tt.dbname, tt.schema, tt.table, tt.keys, tt.values...)
			if tt.wantErr != "" {
				require.Error(t, sc.Err())
				require.Contains(t, sc.Err().Error(), tt.wantErr)
				return
			}
			require.NoError(t, sc.Err())
		})
	}
}

func Test_postgres_delete(t *testing.T) {
	t.Parallel()

	const deleteSQL = `DELETE FROM "test"."public"."users" WHERE "id"=$1`

	tests := []struct {
		name     string
		setup    func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx)
		sql      string
		params   []interface{}
		wantJSON string
		wantErr  string
	}{
		{
			name: "prepare error via db",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectPrepare(`DELETE FROM`).WillReturnError(errors.New("prepare failed"))
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:     deleteSQL,
			params:  []interface{}{1},
			wantErr: "prepare failed",
		},
		{
			name: "exec error via db",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectPrepare(`DELETE FROM`).
					ExpectExec().
					WithArgs(1).
					WillReturnError(errors.New("exec failed"))
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:     deleteSQL,
			params:  []interface{}{1},
			wantErr: "exec failed",
		},
		{
			name: "success rows affected",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectPrepare(`DELETE FROM`).
					ExpectExec().
					WithArgs(1).
					WillReturnResult(sqlmock.NewResult(0, 1))
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:      deleteSQL,
			params:   []interface{}{1},
			wantJSON: `{"rows_affected":1}`,
		},
		{
			name: "success with context",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectPrepare(`DELETE FROM`).
					ExpectExec().
					WithArgs(2).
					WillReturnResult(sqlmock.NewResult(0, 2))
				db, err := adapter.conn.GetFromPool(contextMockDB)
				require.NoError(t, err)
				return adapter, ctx, db, nil
			},
			sql:      deleteSQL,
			params:   []interface{}{2},
			wantJSON: `{"rows_affected":2}`,
		},
		{
			name: "prepare error via transaction",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				mock.ExpectPrepare(`DELETE FROM`).WillReturnError(errors.New("prepare failed"))
				tx, err := adapter.GetTransaction()
				require.NoError(t, err)
				return adapter, context.Background(), nil, tx
			},
			sql:     deleteSQL,
			params:  []interface{}{1},
			wantErr: "prepare failed",
		},
		{
			name: "success via transaction",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				mock.ExpectPrepare(`DELETE FROM`).
					ExpectExec().
					WithArgs(1).
					WillReturnResult(sqlmock.NewResult(0, 1))
				tx, err := adapter.GetTransaction()
				require.NoError(t, err)
				return adapter, context.Background(), nil, tx
			},
			sql:      deleteSQL,
			params:   []interface{}{1},
			wantJSON: `{"rows_affected":1}`,
		},
		{
			name: "returning rows",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				mock.ExpectPrepare(`DELETE FROM`).
					ExpectQuery().
					WithArgs(1).
					WillReturnRows(sqlmock.NewRows([]string{"n", "id", "name"}).AddRow(int64(1), int64(1), "alice"))
				mock.ExpectCommit()
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:      `DELETE FROM "test"."public"."users" WHERE "id"=$1 RETURNING "id","name"`,
			params:   []interface{}{1},
			wantJSON: `[{"id":1,"name":"alice"}]`,
		},
		{
			name: "rows affected error",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectPrepare(`DELETE FROM`).
					ExpectExec().
					WithArgs(1).
					WillReturnResult(errRowsAffectedResult{})
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:     deleteSQL,
			params:  []interface{}{1},
			wantErr: "rows affected failed",
		},
		{
			name: "success with context and transaction",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				mock.ExpectBegin()
				mock.ExpectPrepare(`DELETE FROM`).
					ExpectExec().
					WithArgs(3).
					WillReturnResult(sqlmock.NewResult(0, 1))
				tx, err := adapter.GetTransaction()
				require.NoError(t, err)
				return adapter, ctx, nil, tx
			},
			sql:      deleteSQL,
			params:   []interface{}{3},
			wantJSON: `{"rows_affected":1}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter, ctx, db, tx := New(defaultTestConf()).(*postgres), context.Background(), (*sqlx.DB)(nil), (*sql.Tx)(nil)
			if tt.setup != nil {
				adapter, ctx, db, tx = tt.setup(t)
			}

			sc := adapter.delete(ctx, db, tx, tt.sql, tt.params...)
			if tt.wantErr != "" {
				require.Error(t, sc.Err())
				require.Contains(t, sc.Err().Error(), tt.wantErr)
				return
			}
			require.NoError(t, sc.Err())
			require.JSONEq(t, tt.wantJSON, string(sc.Bytes()))
		})
	}
}

func Test_postgres_update(t *testing.T) {
	t.Parallel()

	const updateSQL = `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2`

	tests := []struct {
		name     string
		setup    func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx)
		sql      string
		params   []interface{}
		wantJSON string
		wantErr  string
	}{
		{
			name: "prepare error via db",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectPrepare(`UPDATE "test"."public"."users"`).WillReturnError(errors.New("prepare failed"))
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:     updateSQL,
			params:  []interface{}{"bob", 1},
			wantErr: "prepare failed",
		},
		{
			name: "exec error via db",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
					ExpectExec().
					WithArgs("bob", 1).
					WillReturnError(errors.New("exec failed"))
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:     updateSQL,
			params:  []interface{}{"bob", 1},
			wantErr: "exec failed",
		},
		{
			name: "success rows affected",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
					ExpectExec().
					WithArgs("bob", 1).
					WillReturnResult(sqlmock.NewResult(0, 1))
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:      updateSQL,
			params:   []interface{}{"bob", 1},
			wantJSON: `{"rows_affected":1}`,
		},
		{
			name: "success with context",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, _, ctxMock := withSQLMocks(t)
				ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
				ctxMock.ExpectPrepare(`UPDATE "test"."public"."users"`).
					ExpectExec().
					WithArgs("carol", 2).
					WillReturnResult(sqlmock.NewResult(0, 2))
				db, err := adapter.conn.GetFromPool(contextMockDB)
				require.NoError(t, err)
				return adapter, ctx, db, nil
			},
			sql:      updateSQL,
			params:   []interface{}{"carol", 2},
			wantJSON: `{"rows_affected":2}`,
		},
		{
			name: "prepare error via transaction",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				mock.ExpectPrepare(`UPDATE "test"."public"."users"`).WillReturnError(errors.New("prepare failed"))
				tx, err := adapter.GetTransaction()
				require.NoError(t, err)
				return adapter, context.Background(), nil, tx
			},
			sql:     updateSQL,
			params:  []interface{}{"bob", 1},
			wantErr: "prepare failed",
		},
		{
			name: "success via transaction",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
					ExpectExec().
					WithArgs("bob", 1).
					WillReturnResult(sqlmock.NewResult(0, 1))
				tx, err := adapter.GetTransaction()
				require.NoError(t, err)
				return adapter, context.Background(), nil, tx
			},
			sql:      updateSQL,
			params:   []interface{}{"bob", 1},
			wantJSON: `{"rows_affected":1}`,
		},
		{
			name: "returning rows",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectBegin()
				mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
					ExpectQuery().
					WithArgs("bob", 1).
					WillReturnRows(sqlmock.NewRows([]string{"n", "id", "name"}).AddRow(int64(1), int64(1), "bob"))
				mock.ExpectCommit()
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:      `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2 RETURNING "id","name"`,
			params:   []interface{}{"bob", 1},
			wantJSON: `[{"id":1,"name":"bob"}]`,
		},
		{
			name: "rows affected error",
			setup: func(t *testing.T) (*postgres, context.Context, *sqlx.DB, *sql.Tx) {
				adapter, mock := withSQLMock(t)
				mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
					ExpectExec().
					WithArgs("bob", 1).
					WillReturnResult(errRowsAffectedResult{})
				db, err := adapter.DB()
				require.NoError(t, err)
				return adapter, context.Background(), db, nil
			},
			sql:     updateSQL,
			params:  []interface{}{"bob", 1},
			wantErr: "rows affected failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter, ctx, db, tx := New(defaultTestConf()).(*postgres), context.Background(), (*sqlx.DB)(nil), (*sql.Tx)(nil)
			if tt.setup != nil {
				adapter, ctx, db, tx = tt.setup(t)
			}

			sc := adapter.update(ctx, db, tx, tt.sql, tt.params...)
			if tt.wantErr != "" {
				require.Error(t, sc.Err())
				require.Contains(t, sc.Err().Error(), tt.wantErr)
				return
			}
			require.NoError(t, sc.Err())
			require.JSONEq(t, tt.wantJSON, string(sc.Bytes()))
		})
	}
}
func TestConnect_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMockPing(t)

	mock.ExpectPing()
	err := adapter.Connect()
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestConnect_GetError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")

	err := adapter.Connect()
	require.Error(t, err)
	require.Contains(t, err.Error(), "connect")
}

func TestPing_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMockPing(t)

	mock.ExpectPing()
	err := adapter.Ping(context.Background())
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPing_Error(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMockPing(t)

	mock.ExpectPing().WillReturnError(errors.New("ping failed"))
	err := adapter.Ping(context.Background())
	require.Error(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPing_GetError(t *testing.T) {
	adapter := withFailingDBConnect(t, "get failed")

	err := adapter.Ping(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "get failed")
}

func TestGetTransaction_GetError(t *testing.T) {
	adapter := withFailingDBConnect(t, "get failed")

	tx, err := adapter.GetTransaction()
	require.Error(t, err)
	require.Nil(t, tx)
}

func TestDB_ReturnsInjectedConnection(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	db, err := adapter.DB()
	require.NoError(t, err)
	require.NotNil(t, db)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestStmt_Prepare_CacheHit(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		PGDatabase:  defaultMockDB,
		JSONAggType: "json_agg",
		PGCache:     true,
		PGHost:      "localhost",
		PGPort:      5432,
		PGUser:      "u",
		PGSSLMode:   "disable",
	}

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	adapter := New(cfg).(*postgres)
	adapter.conn.SetDatabase(defaultMockDB)
	adapter.conn.InjectDBForTest(adapter.conn.GetURI(defaultMockDB), sqlxDB)
	t.Cleanup(func() { adapter.conn.ResetPoolForTest() })
	adapter.ClearStmt()
	t.Cleanup(adapter.ClearStmt)

	sql := `SELECT 1`
	mock.ExpectPrepare(sql)
	stmt1, err := adapter.Prepare(sqlxDB, sql)
	require.NoError(t, err)
	stmt2, err := adapter.Prepare(sqlxDB, sql)
	require.NoError(t, err)
	require.Same(t, stmt1, stmt2)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestStmt_PrepareContext_CacheHit(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		PGDatabase:  defaultMockDB,
		JSONAggType: "json_agg",
		PGCache:     true,
		PGHost:      "localhost",
		PGPort:      5432,
		PGUser:      "u",
		PGSSLMode:   "disable",
	}

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	adapter := New(cfg).(*postgres)
	adapter.conn.SetDatabase(defaultMockDB)
	adapter.conn.InjectDBForTest(adapter.conn.GetURI(defaultMockDB), sqlxDB)
	t.Cleanup(func() { adapter.conn.ResetPoolForTest() })
	adapter.ClearStmt()
	t.Cleanup(adapter.ClearStmt)

	ctx := context.Background()
	sql := `SELECT 1`
	mock.ExpectPrepare(sql)
	stmt1, err := adapter.PrepareContext(ctx, sqlxDB, sql)
	require.NoError(t, err)
	stmt2, err := adapter.PrepareContext(ctx, sqlxDB, sql)
	require.NoError(t, err)
	require.Same(t, stmt1, stmt2)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAliases(t *testing.T) {
	t.Parallel()

	adapter := testAdapter()
	require.Equal(t, []string{defaultMockDB}, adapter.Aliases())

	cfg := registryTestConf("tenant-a", "tenant-b")
	adapter = testAdapter(cfg)
	require.Equal(t, []string{"tenant-a", "tenant-b"}, adapter.Aliases())

	cfg = registryTestConf("tenant-a")
	cfg.PGDatabase = ""
	adapter = testAdapter(cfg)
	require.Equal(t, []string{"tenant-a"}, adapter.Aliases())
}

func TestGetDatabase(t *testing.T) {
	t.Parallel()

	adapter, _ := withSQLMock(t)
	adapter.conn.SetDatabase("my-db")
	require.Equal(t, "my-db", adapter.GetDatabase())
}

func TestGetStmt(t *testing.T) {
	adapter := testAdapter()
	adapter.ClearStmt()
	stmt := adapter.GetStmt()
	require.NotNil(t, stmt)
	require.NotNil(t, stmt.Mtx)
	require.NotNil(t, stmt.PrepareMap)
	require.Empty(t, stmt.PrepareMap)

	// The snapshot lists exactly this adapter's cached texts, at most capacity
	// of them, and editing it never reaches the cache.
	withProcessCapacity(t, 2)
	pg, mock, _ := withStmtSQLMock(t, true)
	other, otherMock, _ := withStmtSQLMock(t, true)
	expectRead(otherMock, "SELECT 0").ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[]`)))
	require.NoError(t, other.QueryCtx(context.Background(), "SELECT 0").Err())
	for _, q := range []string{"SELECT 1", "SELECT 2", "SELECT 3"} {
		expectRead(mock, q).ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[]`)))
		require.NoError(t, pg.QueryCtx(context.Background(), q).Err())
	}

	snap := pg.GetStmt().PrepareMap
	require.Len(t, snap, 1)
	var texts []string
	for _, byText := range snap {
		for text := range byText {
			texts = append(texts, text)
		}
		delete(byText, aggSQL("SELECT 3"))
	}
	require.ElementsMatch(t, []string{aggSQL("SELECT 2"), aggSQL("SELECT 3")}, texts)
	snap["extra"] = map[string]*sql.Stmt{}
	require.Equal(t, 2, processStmts.len())
	require.Equal(t, 2, snapshotLen(pg))
	require.NoError(t, mock.ExpectationsWereMet())
	require.NoError(t, otherMock.ExpectationsWereMet())
}

func TestPingAll(t *testing.T) {
	t.Parallel()

	t.Run("default only", func(t *testing.T) {
		t.Parallel()

		adapter, mock := withSQLMockPing(t)
		mock.ExpectPing()
		require.NoError(t, adapter.PingAll(context.Background()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("default ping fails", func(t *testing.T) {
		t.Parallel()

		adapter, mock := withSQLMockPing(t)
		mock.ExpectPing().WillReturnError(errors.New("ping failed"))
		err := adapter.PingAll(context.Background())
		require.Error(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("registry pings all aliases", func(t *testing.T) {
		t.Parallel()

		cfg := registryTestConf("tenant-a")
		defaultDB, defaultMock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		tenantDB, tenantMock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = defaultDB.Close()
			_ = tenantDB.Close()
		})

		adapter := New(cfg).(*postgres)
		adapter.conn.SetDatabase(defaultMockDB)
		adapter.conn.InjectDBForTest(adapter.conn.GetURI(defaultMockDB), sqlx.NewDb(defaultDB, "sqlmock"))
		adapter.conn.InjectDBForTest(adapter.conn.GetURI("tenant-a"), sqlx.NewDb(tenantDB, "sqlmock"))
		t.Cleanup(func() { adapter.conn.ResetPoolForTest() })

		defaultMock.ExpectPing()
		tenantMock.ExpectPing()
		require.NoError(t, adapter.PingAll(context.Background()))
		require.NoError(t, defaultMock.ExpectationsWereMet())
		require.NoError(t, tenantMock.ExpectationsWereMet())
	})

	t.Run("registry alias ping fails", func(t *testing.T) {
		t.Parallel()

		cfg := registryTestConf("tenant-a")
		defaultDB, defaultMock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		tenantDB, tenantMock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = defaultDB.Close()
			_ = tenantDB.Close()
		})

		adapter := New(cfg).(*postgres)
		adapter.conn.SetDatabase(defaultMockDB)
		adapter.conn.InjectDBForTest(adapter.conn.GetURI(defaultMockDB), sqlx.NewDb(defaultDB, "sqlmock"))
		adapter.conn.InjectDBForTest(adapter.conn.GetURI("tenant-a"), sqlx.NewDb(tenantDB, "sqlmock"))
		t.Cleanup(func() { adapter.conn.ResetPoolForTest() })

		defaultMock.ExpectPing()
		tenantMock.ExpectPing().WillReturnError(errors.New("tenant ping failed"))
		err = adapter.PingAll(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), "tenant ping failed")
	})
}

func TestPrepareTxContext(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	mock.ExpectBegin()
	mock.ExpectPrepare(`SELECT 1`)

	tx, err := adapter.GetTransaction()
	require.NoError(t, err)

	stmt, err := adapter.PrepareTxContext(context.Background(), tx, `SELECT 1`)
	require.NoError(t, err)
	require.NotNil(t, stmt)
	require.NoError(t, mock.ExpectationsWereMet())
}
func TestQuery_SuccessEmpty(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	expectBare(mock, "SELECT 1")
	mock.ExpectPrepare(`SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT 1\) s`).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte{}))

	sc := adapter.Query("SELECT 1")
	require.NoError(t, sc.Err())
	require.Equal(t, "[]", string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuery_SuccessWithData(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	expectBare(mock, "SELECT * FROM users")
	mock.ExpectPrepare(`SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT \* FROM users\) s`).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"id":1}]`)))

	sc := adapter.Query("SELECT * FROM users")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"id":1}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuery_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	expectBare(mock, "SELECT 1")
	mock.ExpectPrepare(`SELECT json_agg`).WillReturnError(errors.New("prepare failed"))

	sc := adapter.Query("SELECT 1")
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "prepare failed")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuery_ScanError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	expectBare(mock, "SELECT 1")
	mock.ExpectPrepare(`SELECT json_agg`).
		ExpectQuery().
		WillReturnError(errors.New("scan failed"))

	sc := adapter.Query("SELECT 1")
	require.Error(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryCtx_WithDBNameKey(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	expectBare(ctxMock, "SELECT 1")
	ctxMock.ExpectPrepare(`SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT 1\) s`).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

	sc := adapter.QueryCtx(ctx, "SELECT 1")
	require.NoError(t, sc.Err())
	require.Equal(t, "[1]", string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestInsert_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("alice").
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(1), []byte(`{"name":"alice"}`)))
	mock.ExpectCommit()

	sc := adapter.Insert(sql, "alice")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"name":"alice"}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestInsert_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO`).WillReturnError(errors.New("prepare failed"))
	mock.ExpectRollback()

	sc := adapter.Insert(sql, "alice")
	require.Error(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestInsert_InvalidSQL(t *testing.T) {
	t.Parallel()

	adapter, _ := withSQLMock(t)

	sc := adapter.Insert("INVALID SQL", "alice")
	require.Error(t, sc.Err())
	require.ErrorIs(t, sc.Err(), ErrNoTableName)
}

func TestDelete_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1`
	mock.ExpectPrepare(`DELETE FROM`).
		ExpectExec().
		WithArgs(1).
		WillReturnResult(sqlmock.NewResult(0, 1))

	sc := adapter.Delete(sql, 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDelete_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1`
	mock.ExpectPrepare(`DELETE FROM`).WillReturnError(errors.New("prepare failed"))

	sc := adapter.Delete(sql, 1)
	require.Error(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDelete_ExecError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1`
	mock.ExpectPrepare(`DELETE FROM`).
		ExpectExec().
		WithArgs(1).
		WillReturnError(errors.New("exec failed"))

	sc := adapter.Delete(sql, 1)
	require.Error(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdate_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2`
	mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
		ExpectExec().
		WithArgs("bob", 1).
		WillReturnResult(sqlmock.NewResult(0, 1))

	sc := adapter.Update(sql, "bob", 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdate_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2`
	mock.ExpectPrepare(`UPDATE`).WillReturnError(errors.New("prepare failed"))

	sc := adapter.Update(sql, "bob", 1)
	require.Error(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestShowTable_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	mock.ExpectPrepare(`^SELECT table_schema`)
	mock.ExpectPrepare(`SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT table_schema`).
		ExpectQuery().
		WithArgs("users", "public").
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"column_name":"id"}]`)))

	sc := adapter.ShowTable("public", "users")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"column_name":"id"}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuery_WithStatementCache(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{
		PGDatabase:  defaultMockDB,
		JSONAggType: "json_agg",
		PGCache:     true,
		PGHost:      "localhost",
		PGPort:      5432,
		PGUser:      "u",
		PGSSLMode:   "disable",
	}

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	adapter := New(cfg).(*postgres)
	adapter.conn.SetDatabase(defaultMockDB)
	adapter.conn.InjectDBForTest(adapter.conn.GetURI(defaultMockDB), sqlxDB)
	t.Cleanup(func() { adapter.conn.ResetPoolForTest() })
	adapter.ClearStmt()
	t.Cleanup(adapter.ClearStmt)
	// The bare guard and the wrap are each prepared once; the second call
	// finds both in the statement cache.
	expectBare(mock, "SELECT 1")
	prep := mock.ExpectPrepare(`SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT 1\) s`)
	prep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))
	prep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

	sc := adapter.Query("SELECT 1")
	require.NoError(t, sc.Err())

	sc = adapter.Query("SELECT 1")
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuery_WithStatementCachePerDatabase(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)
	adapter.getStmts().pgCache = true

	sql := `SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT 1\) s`
	expectBare(defaultMock, "SELECT 1")
	defaultPrep := defaultMock.ExpectPrepare(sql)
	defaultPrep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))
	expectBare(ctxMock, "SELECT 1")
	ctxPrep := ctxMock.ExpectPrepare(sql)
	ctxPrep.ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[2]`)))

	sc := adapter.Query("SELECT 1")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[1]`, string(sc.Bytes()))

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sc = adapter.QueryCtx(ctx, "SELECT 1")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[2]`, string(sc.Bytes()))
	require.NoError(t, defaultMock.ExpectationsWereMet())
	require.NoError(t, ctxMock.ExpectationsWereMet())
}

func TestInsertCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sql := `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	ctxMock.ExpectBegin()
	ctxMock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("alice").
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(1), []byte(`{"name":"alice"}`)))
	ctxMock.ExpectCommit()

	sc := adapter.InsertCtx(ctx, sql, "alice")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"name":"alice"}`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestDeleteCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1`
	ctxMock.ExpectPrepare(`DELETE FROM`).
		ExpectExec().
		WithArgs(1).
		WillReturnResult(sqlmock.NewResult(0, 1))

	sc := adapter.DeleteCtx(ctx, sql, 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestUpdateCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sql := `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2`
	ctxMock.ExpectPrepare(`UPDATE "test"."public"."users"`).
		ExpectExec().
		WithArgs("bob", 1).
		WillReturnResult(sqlmock.NewResult(0, 1))

	sc := adapter.UpdateCtx(ctx, sql, "bob", 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestQueryCount_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	mock.ExpectPrepare(`SELECT COUNT\(\*\) FROM users`).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(42)))

	sc := adapter.QueryCount(`SELECT COUNT(*) FROM users`)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"count":42}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryCountCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	ctxMock.ExpectPrepare(`SELECT COUNT\(\*\) FROM users`).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(7)))

	sc := adapter.QueryCountCtx(ctx, `SELECT COUNT(*) FROM users`)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"count":7}`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestShowTableCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	ctxMock.ExpectPrepare(`^SELECT table_schema`)
	ctxMock.ExpectPrepare(`SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT table_schema`).
		ExpectQuery().
		WithArgs("users", "public").
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"column_name":"id"}]`)))

	sc := adapter.ShowTableCtx(ctx, "public", "users")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"column_name":"id"}]`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestShowColumnsCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	ctxMock.ExpectPrepare(`^SELECT table_schema`)
	ctxMock.ExpectPrepare(`SELECT json_agg\(s\.\*\) FROM \(SELECT \* FROM \(SELECT table_schema`).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"table_schema":"public","table_name":"users","column_name":"id"}]`)))

	sc := adapter.ShowColumnsCtx(ctx)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"table_schema":"public","table_name":"users","column_name":"id"}]`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestGetTransaction_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	mock.ExpectBegin()
	tx, err := adapter.GetTransaction()
	require.NoError(t, err)
	require.NotNil(t, tx)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetTransactionCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	ctxMock.ExpectBegin()
	tx, err := adapter.GetTransactionCtx(ctx)
	require.NoError(t, err)
	require.NotNil(t, tx)
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestInsertWithTransaction_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("alice").
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(1), []byte(`{"name":"alice"}`)))

	tx, err := adapter.GetTransaction()
	require.NoError(t, err)
	sc := adapter.InsertWithTransaction(tx, sql, "alice")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"name":"alice"}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDeleteWithTransaction_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1`
	mock.ExpectBegin()
	mock.ExpectPrepare(`DELETE FROM`).
		ExpectExec().
		WithArgs(1).
		WillReturnResult(sqlmock.NewResult(0, 1))

	tx, err := adapter.GetTransaction()
	require.NoError(t, err)
	sc := adapter.DeleteWithTransaction(tx, sql, 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateWithTransaction_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2`
	mock.ExpectBegin()
	mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
		ExpectExec().
		WithArgs("bob", 1).
		WillReturnResult(sqlmock.NewResult(0, 1))

	tx, err := adapter.GetTransaction()
	require.NoError(t, err)
	sc := adapter.UpdateWithTransaction(tx, sql, "bob", 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `{"rows_affected":1}`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBatchInsertValues_Success(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)

	sql := `INSERT INTO "test"."public"."users"("name","age") VALUES($1,$2),($3,$4)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("a", 1, "b", 2).
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).
			AddRow(int64(2), []byte(`{"name":"a"}`)).
			AddRow(int64(2), []byte(`{"name":"b"}`)))
	mock.ExpectCommit()

	sc := adapter.BatchInsertValues(sql, "a", 1, "b", 2)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"name":"a"},{"name":"b"}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBatchInsertValuesCtx_Success(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)

	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sql := `INSERT INTO "test"."public"."users"("name","age") VALUES($1,$2),($3,$4)`
	ctxMock.ExpectBegin()
	ctxMock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("a", 1, "b", 2).
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).
			AddRow(int64(2), []byte(`{"name":"a"}`)).
			AddRow(int64(2), []byte(`{"name":"b"}`)))
	ctxMock.ExpectCommit()

	sc := adapter.BatchInsertValuesCtx(ctx, sql, "a", 1, "b", 2)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"name":"a"},{"name":"b"}]`, string(sc.Bytes()))
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestBatchInsertCopy_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")

	sc := adapter.BatchInsertCopy(defaultMockDB, "public", "users", []string{"name"}, "alice")
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "connect")
}

func TestBatchInsertCopyCtx_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)

	sc := adapter.BatchInsertCopyCtx(ctx, contextMockDB, "public", "users", []string{"name"}, "alice")
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "connect")
}

func TestQuery_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	sc := adapter.Query("SELECT 1")
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "connect")
}

func TestQueryCtx_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	expectBare(mock, "SELECT 1")
	mock.ExpectPrepare(`SELECT json_agg`).WillReturnError(errors.New("prepare failed"))

	sc := adapter.QueryCtx(context.Background(), "SELECT 1")
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "prepare failed")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryCtx_ScanError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	expectBare(mock, "SELECT 1")
	mock.ExpectPrepare(`SELECT json_agg`).
		ExpectQuery().
		WillReturnError(errors.New("scan failed"))

	sc := adapter.QueryCtx(context.Background(), "SELECT 1")
	require.Error(t, sc.Err())
}

func TestQueryCount_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	mock.ExpectPrepare(`SELECT COUNT`).WillReturnError(errors.New("prepare failed"))

	sc := adapter.QueryCount(`SELECT COUNT(*) FROM users`)
	require.Error(t, sc.Err())
}

func TestQueryCount_ScanError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	mock.ExpectPrepare(`SELECT COUNT`).
		ExpectQuery().
		WillReturnError(errors.New("scan failed"))

	sc := adapter.QueryCount(`SELECT COUNT(*) FROM users`)
	require.Error(t, sc.Err())
}

func TestQueryCountCtx_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, defaultMock, ctxMock := withSQLMocks(t)
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	ctxMock.ExpectPrepare(`SELECT COUNT`).WillReturnError(errors.New("prepare failed"))

	sc := adapter.QueryCountCtx(ctx, `SELECT COUNT(*) FROM users`)
	require.Error(t, sc.Err())
	require.NoError(t, ctxMock.ExpectationsWereMet())
	require.NoError(t, defaultMock.ExpectationsWereMet())
}

func TestInsert_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	sc := adapter.Insert(`INSERT INTO "test"."public"."users"("name") VALUES($1)`, "alice")
	require.Error(t, sc.Err())
}

func TestInsertCtx_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sc := adapter.InsertCtx(ctx, `INSERT INTO "test"."public"."users"("name") VALUES($1)`, "alice")
	require.Error(t, sc.Err())
}

func TestDelete_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	sc := adapter.Delete(`DELETE FROM "test"."public"."users" WHERE "id"=$1`, 1)
	require.Error(t, sc.Err())
}

func TestDeleteCtx_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sc := adapter.DeleteCtx(ctx, `DELETE FROM "test"."public"."users" WHERE "id"=$1`, 1)
	require.Error(t, sc.Err())
}

func TestUpdate_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	sc := adapter.Update(`UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2`, "bob", 1)
	require.Error(t, sc.Err())
}

func TestUpdateCtx_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sc := adapter.UpdateCtx(ctx, `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2`, "bob", 1)
	require.Error(t, sc.Err())
}

func TestGetTransactionCtx_GetError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	tx, err := adapter.GetTransactionCtx(ctx)
	require.Error(t, err)
	require.Nil(t, tx)
}

func TestBatchInsertValues_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	sc := adapter.BatchInsertValues(`INSERT INTO "test"."public"."users"("name") VALUES($1)`, "alice")
	require.Error(t, sc.Err())
}

func TestBatchInsertValues_PrepareError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).WillReturnError(errors.New("prepare failed"))
	mock.ExpectRollback()

	sc := adapter.BatchInsertValues(sql, "alice")
	require.EqualError(t, sc.Err(), "prepare failed")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBatchInsertValues_QueryError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("alice").
		WillReturnError(errors.New("query failed"))
	mock.ExpectRollback()

	sc := adapter.BatchInsertValues(sql, "alice")
	require.EqualError(t, sc.Err(), "query failed")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBatchInsertValues_ScanError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("alice").
		WillReturnRows(sqlmock.NewRows([]string{"n", "j", "extra_col"}).AddRow(int64(1), []byte(`{"name":"alice"}`), "x"))
	mock.ExpectRollback()

	sc := adapter.BatchInsertValues(sql, "alice")
	require.Error(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

// A driver error while the capped rows are read is returned and the insert
// rolls back.
func TestBatchInsertValues_RowError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	mock.ExpectBegin()
	mock.ExpectPrepare(`INSERT INTO "test"."public"."users"`).
		ExpectQuery().
		WithArgs("alice").
		WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).
			AddRow(int64(1), []byte(`{"name":"alice"}`)).
			RowError(0, errors.New("connection reset")))
	mock.ExpectRollback()

	sc := adapter.BatchInsertValues(sql, "alice")
	require.EqualError(t, sc.Err(), "connection reset")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBatchInsertValuesCtx_ConnectionError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, contextMockDB)
	sc := adapter.BatchInsertValuesCtx(ctx, `INSERT INTO "test"."public"."users"("name") VALUES($1)`, "alice")
	require.Error(t, sc.Err())
}

func TestDelete_RowsAffectedError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1`
	mock.ExpectPrepare(`DELETE FROM`).
		ExpectExec().
		WithArgs(1).
		WillReturnResult(errRowsAffectedResult{})

	sc := adapter.Delete(sql, 1)
	require.Error(t, sc.Err())
}

func TestUpdate_RowsAffectedError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2`
	mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
		ExpectExec().
		WithArgs("bob", 1).
		WillReturnResult(errRowsAffectedResult{})

	sc := adapter.Update(sql, "bob", 1)
	require.Error(t, sc.Err())
}

func TestDelete_ReturningByteColumn(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1 RETURNING "name"`
	mock.ExpectBegin()
	mock.ExpectPrepare(`DELETE FROM`).
		ExpectQuery().
		WithArgs(1).
		WillReturnRows(sqlmock.NewRows([]string{"n", "name"}).AddRow(int64(1), []byte("alice")))
	mock.ExpectCommit()

	sc := adapter.Delete(sql, 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"name":"alice"}]`, string(sc.Bytes()))
}

// A RETURNING statement that fails when it runs (a constraint violation, a
// filter value of the wrong type) must come back as an error. The error used
// to be dropped and the nil *sql.Rows dereferenced, so the request panicked.
func TestDelete_ReturningQueryError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1 RETURNING "id"`
	queryErr := errors.New(`invalid input syntax for type integer: "abc"`)
	mock.ExpectBegin()
	mock.ExpectPrepare(`DELETE FROM`).
		ExpectQuery().
		WithArgs("abc").
		WillReturnError(queryErr)
	mock.ExpectRollback()

	sc := adapter.Delete(sql, "abc")
	require.ErrorIs(t, sc.Err(), queryErr)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdate_ReturningQueryError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `UPDATE "test"."public"."users" SET "name"=$1 WHERE "id"=$2 RETURNING *`
	queryErr := errors.New(`duplicate key value violates unique constraint "users_name_key"`)
	mock.ExpectBegin()
	mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
		ExpectQuery().
		WithArgs("alice", 2).
		WillReturnError(queryErr)
	mock.ExpectRollback()

	sc := adapter.UpdateCtx(context.Background(), sql, "alice", 2)
	require.ErrorIs(t, sc.Err(), queryErr)
	require.NoError(t, mock.ExpectationsWereMet())
}

// An error raised while the returned rows are read, such as a constraint
// violation on a later row of a multi-row UPDATE, must not be answered with
// the rows read before it as if the statement had succeeded.
func TestUpdate_ReturningRowError(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `UPDATE "test"."public"."users" SET "name"=$1 RETURNING "id"`
	rowErr := errors.New(`duplicate key value violates unique constraint "users_name_key"`)
	mock.ExpectBegin()
	mock.ExpectPrepare(`UPDATE "test"."public"."users"`).
		ExpectQuery().
		WithArgs("alice").
		WillReturnRows(sqlmock.NewRows([]string{"n", "id"}).AddRow(int64(2), 1).AddRow(int64(2), 2).RowError(1, rowErr)).
		RowsWillBeClosed()
	mock.ExpectRollback()

	sc := adapter.Update(sql, "alice")
	require.ErrorIs(t, sc.Err(), rowErr)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDelete_ReturningRows(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	sql := `DELETE FROM "test"."public"."users" WHERE "id"=$1 RETURNING "id", "name"`
	mock.ExpectBegin()
	mock.ExpectPrepare(`DELETE FROM`).
		ExpectQuery().
		WithArgs(1).
		WillReturnRows(sqlmock.NewRows([]string{"n", "id", "name"}).AddRow(int64(1), 1, "alice")).
		RowsWillBeClosed()
	mock.ExpectCommit()

	sc := adapter.DeleteCtx(context.Background(), sql, 1)
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[{"id":1,"name":"alice"}]`, string(sc.Bytes()))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDbFromCtx_AddDatabaseToPoolFailure(t *testing.T) {
	adapter := withFailingDBConnect(t, "pool add failed")
	ctx := context.WithValue(context.Background(), pctx.DBNameKey, "missing-db")

	sc := adapter.QueryCtx(ctx, "SELECT 1")
	require.Error(t, sc.Err())
	require.Contains(t, sc.Err().Error(), "pool add failed")
}

// joinPermissionTestConf mirrors the ACL of issue #364: two tables the caller
// may read, one it may only write to, one ignored by the ACL entirely, and one
// that grants every column.
func joinPermissionTestConf() *config.Prest {
	cfg := defaultTestConf()
	cfg.AccessConf = config.AccessConf{
		Restrict:    true,
		IgnoreTable: []string{"ignored_table"},
		Tables: []config.TablesConf{
			{Name: "department", Permissions: []string{"read"}, Fields: []string{"d_id", "dept", "emp_id"}},
			{Name: "employee", Permissions: []string{"read"}, Fields: []string{"id", "name"}},
			{Name: "employee_secret", Permissions: []string{"write"}, Fields: []string{"emp_id", "ssn"}},
			{Name: "open_table", Permissions: []string{"read"}, Fields: []string{"*"}},
		},
	}
	return cfg
}

// TestFieldsPermissions_Join covers issue #364: with access.restrict = true the
// select list was built from the queried table's permitted fields only, so a
// _join returned no column of the joined table even when the config granted
// read access to it.
func TestFieldsPermissions_Join(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(joinPermissionTestConf())

	testCases := []struct {
		description string
		table       string
		url         string
		want        []string
	}{
		{
			"issue #364: the joined table's permitted columns join the select list",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id",
			[]string{"department.d_id", "department.dept", "department.emp_id", "employee.id", "employee.name"},
		},
		{
			"a schema qualified join target resolves that schema's permissions",
			"department",
			"/public/department?_join=inner:public.employee:department.emp_id:$eq:employee.id",
			[]string{"department.d_id", "department.dept", "department.emp_id", "employee.id", "employee.name"},
		},
		{
			"a joined table without read permission contributes no column",
			"department",
			"/public/department?_join=inner:employee_secret:department.emp_id:$eq:employee_secret.emp_id",
			[]string{"department.d_id", "department.dept", "department.emp_id"},
		},
		{
			"an ignored joined table contributes every column as table.*",
			"department",
			"/public/department?_join=inner:ignored_table:department.d_id:$eq:ignored_table.d_id",
			[]string{"department.d_id", "department.dept", "department.emp_id", "ignored_table.*"},
		},
		{
			"a table allowed * is narrowed to table.* so the joined table keeps its own restrictions",
			"open_table",
			"/public/open_table?_join=inner:employee_secret:open_table.id:$eq:employee_secret.emp_id",
			[]string{"open_table.*"},
		},
		{
			"_select accepts a qualified column of either side of the join",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id&_select=dept,employee.name",
			[]string{"department.dept", "employee.name"},
		},
		{
			"_select of a joined column without read permission is dropped",
			"department",
			"/public/department?_join=inner:employee_secret:department.emp_id:$eq:employee_secret.emp_id&_select=dept,employee_secret.ssn",
			[]string{"department.dept"},
		},
		{
			"_select of a column qualified with neither table is dropped",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id&_select=dept,other.name",
			[]string{"department.dept"},
		},
		{
			"_select of table.* does not expand a table pinned to a field list",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id&_select=employee.*",
			nil,
		},
		{
			"_select of table.* does not expand a table without read permission",
			"department",
			"/public/department?_join=inner:employee_secret:department.emp_id:$eq:employee_secret.emp_id&_select=employee_secret.*",
			nil,
		},
		{
			"_select of table.* does not expand the queried table past its field list",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id&_select=department.*",
			nil,
		},
		{
			"_select of table.* does expand a table allowed every column",
			"department",
			"/public/department?_join=inner:ignored_table:department.d_id:$eq:ignored_table.d_id&_select=dept,ignored_table.*",
			[]string{"department.dept", "ignored_table.*"},
		},
		{
			"an unreadable column cannot be reached by dropping its qualifier",
			"department",
			"/public/department?_join=inner:employee_secret:department.emp_id:$eq:employee_secret.emp_id&_select=dept,ssn",
			[]string{"department.dept"},
		},
		{
			"GHSA-vcmj-hc24-8wfw: schema.table.column of an unreadable joined table is dropped",
			"open_table",
			"/public/open_table?_join=inner:employee_secret:open_table.id:$eq:employee_secret.emp_id&_select=id,public.employee_secret.ssn",
			[]string{"open_table.id"},
		},
		{
			"schema.table.* of an unreadable joined table is dropped",
			"open_table",
			"/public/open_table?_join=inner:employee_secret:open_table.id:$eq:employee_secret.emp_id&_select=public.employee_secret.*",
			nil,
		},
		{
			"a four part column is dropped",
			"open_table",
			"/public/open_table?_join=inner:employee_secret:open_table.id:$eq:employee_secret.emp_id&_select=id,db.public.employee_secret.ssn",
			[]string{"open_table.id"},
		},
		{
			"an aggregate of a schema.table.column is dropped",
			"open_table",
			"/public/open_table?_join=inner:employee_secret:open_table.id:$eq:employee_secret.emp_id&_select=id,max:public.employee_secret.ssn",
			[]string{"open_table.id"},
		},
		{
			"a normalized aggregate of a schema.table.column is dropped",
			"open_table",
			"/public/open_table?_join=inner:employee_secret:open_table.id:$eq:employee_secret.emp_id&_select=id,max:public.employee_secret.ssn&_groupby=id",
			[]string{"open_table.id"},
		},
		{
			"schema.table.column is checked against the joined table's field list",
			"open_table",
			"/public/open_table?_join=inner:employee:open_table.id:$eq:employee.id&_select=public.employee.name,public.employee.salary",
			[]string{"public.employee.name"},
		},
		{
			"schema.table.column of the queried table follows its own rule",
			"open_table",
			"/public/open_table?_join=inner:employee:open_table.id:$eq:employee.id&_select=public.open_table.id,public.open_table.*",
			[]string{"public.open_table.id", "public.open_table.*"},
		},
		{
			"schema.table.column under another schema is dropped",
			"open_table",
			"/public/open_table?_join=inner:employee:open_table.id:$eq:employee.id&_select=id,other.employee.name",
			[]string{"open_table.id"},
		},
		{
			"_select=* expands to the permitted columns of both tables, never a bare *",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id&_select=*",
			[]string{"department.d_id", "department.dept", "department.emp_id", "employee.id", "employee.name"},
		},
		{
			"an aggregate over a table allowed * is kept unqualified",
			"open_table",
			"/public/open_table?_join=inner:employee:open_table.id:$eq:employee.id&_select=max:id",
			[]string{"max:id"},
		},
		{
			"every repeated _join contributes its own permitted columns",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:ignored_table:department.d_id:$eq:ignored_table.d_id",
			[]string{"department.d_id", "department.dept", "department.emp_id", "employee.id", "employee.name", "ignored_table.*"},
		},
		{
			"a repeated _join that is not readable still contributes nothing",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:employee_secret:department.emp_id:$eq:employee_secret.emp_id",
			[]string{"department.d_id", "department.dept", "department.emp_id", "employee.id", "employee.name"},
		},
		{
			"_select resolves a qualified column against any of the joined tables",
			"department",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:employee_secret:department.emp_id:$eq:employee_secret.emp_id" +
				"&_select=dept,employee.name,employee_secret.ssn",
			[]string{"department.dept", "employee.name"},
		},
		{
			"a malformed join leaves the queried table's fields untouched",
			"department",
			"/public/department?_join=inner:employee",
			[]string{"d_id", "dept", "emp_id"},
		},
		{
			"a join target with more than two identifier segments is not resolved",
			"department",
			"/public/department?_join=inner:db.public.employee:department.emp_id:$eq:employee.id",
			[]string{"d_id", "dept", "emp_id"},
		},
		{
			"a join target that is not a valid identifier is not resolved",
			"department",
			"/public/department?_join=inner:0bad:department.emp_id:$eq:employee.id",
			[]string{"d_id", "dept", "emp_id"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()

			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			require.NoError(t, err)

			fields, err := adapter.FieldsPermissions(req, "", "public", tc.table, "read", "")
			require.NoError(t, err)
			require.Equal(t, tc.want, fields)
		})
	}
}

// TestFieldsPermissions_JoinDuplicateTable: a _join carries no alias, so the
// same table joined twice is a statement Postgres refuses. FieldsPermissions
// is the first thing a select request runs, so it rejects the request there
// rather than resolving columns for a query that can never be built.
func TestFieldsPermissions_JoinDuplicateTable(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(joinPermissionTestConf())

	req, err := http.NewRequest(http.MethodGet,
		"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id"+
			"&_join=left:employee:department.d_id:$eq:employee.id", nil)
	require.NoError(t, err)

	fields, err := adapter.FieldsPermissions(req, "", "public", "department", "read", "")
	require.ErrorIs(t, err, ErrInvalidJoinClause)
	require.Nil(t, fields)
}

// TestFieldsPermissions_JoinSelfJoin: the statement already names the queried
// table, so joining it to itself would name the same relation twice. It is
// rejected exactly like a table joined twice.
func TestFieldsPermissions_JoinSelfJoin(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(joinPermissionTestConf())

	req, err := http.NewRequest(http.MethodGet,
		"/public/department?_join=inner:department:department.emp_id:$eq:department.d_id", nil)
	require.NoError(t, err)

	fields, err := adapter.FieldsPermissions(req, "", "public", "department", "read", "")
	require.ErrorIs(t, err, ErrInvalidJoinClause)
	require.Nil(t, fields)
}

// TestFieldsPermissions_JoinCollisionReachesBothRestrictModes is the guard for
// where the collision check sits. Resolving the join targets happens *above* the
// restrict check, so a join the query builder could never honour is refused the
// same way whether or not access.restrict is on. Move that resolution back below
// the early return and the unrestricted half of this table goes green in the
// wrong way: the request reaches Postgres and the caller gets the driver's
// "table name %q specified more than once" instead.
func TestFieldsPermissions_JoinCollisionReachesBothRestrictModes(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		restrict    bool
		op          string
		url         string
		wantErr     bool
	}{
		{
			"restricted: the queried table joined to itself is refused",
			true, "read",
			"/public/department?_join=inner:department:department.emp_id:$eq:department.d_id",
			true,
		},
		{
			"unrestricted: the queried table joined to itself is refused just the same",
			false, "read",
			"/public/department?_join=inner:department:department.emp_id:$eq:department.d_id",
			true,
		},
		{
			"restricted: one table joined twice is refused",
			true, "read",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:employee:department.d_id:$eq:employee.id",
			true,
		},
		{
			"unrestricted: one table joined twice is refused just the same",
			false, "read",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:employee:department.d_id:$eq:employee.id",
			true,
		},
		{
			"unrestricted: naming a schema does not make it a different relation",
			false, "read",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:public.employee:department.d_id:$eq:employee.id",
			true,
		},
		{
			"unrestricted: the queried table under its schema is still the queried table",
			false, "read",
			"/public/department?_join=inner:public.department:department.emp_id:$eq:department.d_id",
			true,
		},
		{
			"delete: the collision check applies as well",
			true, "delete",
			"/public/department?_join=inner:department:department.emp_id:$eq:department.d_id",
			true,
		},
		{
			"unrestricted: distinct tables are not a collision",
			false, "read",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:employee_badge:department.emp_id:$eq:employee_badge.emp_id",
			false,
		},
		{
			"restricted: distinct tables are not a collision",
			true, "read",
			"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id" +
				"&_join=left:ignored_table:department.d_id:$eq:ignored_table.d_id",
			false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()

			cfg := joinPermissionTestConf()
			cfg.AccessConf.Restrict = tc.restrict
			adapter := testAdapter(cfg)

			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			require.NoError(t, err)

			fields, err := adapter.FieldsPermissions(req, "", "public", "department", tc.op, "")
			if !tc.wantErr {
				require.NoError(t, err)
				require.NotEmpty(t, fields)
				return
			}
			require.ErrorIs(t, err, ErrInvalidJoinClause)
			require.Contains(t, err.Error(), "is joined more than once")
			require.Nil(t, fields)
		})
	}
}

// TestFieldsPermissions_JoinCollisionDoesNotMaskColumnErrors: the join targets
// resolve after the _select columns are parsed, so a request that is malformed
// in both ways still reports the column error. Swapping the two would change
// which error a caller sees for an unrelated mistake.
func TestFieldsPermissions_JoinCollisionDoesNotMaskColumnErrors(t *testing.T) {
	t.Parallel()

	adapter := testAdapter(joinPermissionTestConf())

	req, err := http.NewRequest(http.MethodGet,
		"/public/department?_select=invalid:field&_groupby=dept"+
			"&_join=inner:department:department.emp_id:$eq:department.d_id", nil)
	require.NoError(t, err)

	fields, err := adapter.FieldsPermissions(req, "", "public", "department", "read", "")
	require.ErrorContains(t, err, "error on parse columns from request")
	require.NotErrorIs(t, err, ErrInvalidJoinClause)
	require.Nil(t, fields)
}

// TestFieldsPermissions_JoinUnrestricted asserts the join branch stays inert
// when access.restrict is off: the request alone decides the select list.
func TestFieldsPermissions_JoinUnrestricted(t *testing.T) {
	t.Parallel()

	cfg := joinPermissionTestConf()
	cfg.AccessConf.Restrict = false
	adapter := testAdapter(cfg)

	req, err := http.NewRequest(http.MethodGet,
		"/public/department?_join=inner:employee:department.emp_id:$eq:employee.id", nil)
	require.NoError(t, err)

	fields, err := adapter.FieldsPermissions(req, "", "public", "department", "read", "")
	require.NoError(t, err)
	require.Equal(t, []string{"*"}, fields)
}

func Test_joinTargetsByRequest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		joins       []string
		want        []joinTarget
		wantErr     bool
	}{
		{"bare table inherits the request schema",
			[]string{"inner:employee:a.b:$eq:c.d"},
			[]joinTarget{{"public", "employee"}}, false},
		{"schema qualified table keeps its own schema",
			[]string{"inner:other.employee:a.b:$eq:c.d"},
			[]joinTarget{{"other", "employee"}}, false},
		{"every repeated clause contributes a target, in request order",
			[]string{"inner:employee:a.b:$eq:c.d", "left:employee_secret:c.d:$eq:e.f"},
			[]joinTarget{{"public", "employee"}, {"public", "employee_secret"}}, false},
		{"a table joined twice is rejected",
			[]string{"inner:employee:a.b:$eq:c.d", "left:employee:c.d:$eq:e.f"},
			nil, true},
		{"the queried table joined to itself is rejected",
			[]string{"inner:department:a.b:$eq:c.d"},
			nil, true},
		{"the queried table joined to itself under its schema is rejected",
			[]string{"inner:public.department:a.b:$eq:c.d"},
			nil, true},
		{"the queried table joined by a later clause is rejected too",
			[]string{"inner:employee:a.b:$eq:c.d", "left:department:c.d:$eq:e.f"},
			nil, true},
		{"a third clause colliding with the first is rejected",
			[]string{"inner:employee:a.b:$eq:c.d", "left:employee_badge:c.d:$eq:e.f", "inner:employee:e.f:$eq:g.h"},
			nil, true},
		{"a table joined twice is rejected even under another schema, since SQL exposes one name",
			[]string{"inner:employee:a.b:$eq:c.d", "left:other.employee:c.d:$eq:e.f"},
			nil, true},
		{"an unresolvable clause does not hide the clauses around it",
			[]string{"inner:0bad:a.b:$eq:c.d", "left:employee:c.d:$eq:e.f"},
			[]joinTarget{{"public", "employee"}}, false},
		{"missing clause is not a join", []string{""}, nil, false},
		{"no clause at all is not a join", nil, nil, false},
		{"wrong number of arguments is not resolved", []string{"inner:employee:a.b"}, nil, false},
		{"three segment target is not resolved", []string{"inner:db.public.employee:a.b:$eq:c.d"}, nil, false},
		{"invalid identifier is not resolved", []string{"inner:0bad:a.b:$eq:c.d"}, nil, false},
		{"empty segment is not resolved", []string{"inner:.employee:a.b:$eq:c.d"}, nil, false},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()

			req, err := http.NewRequest(http.MethodGet, "/public/department?"+joinQuery(tc.joins), nil)
			require.NoError(t, err)

			targets, err := joinTargetsByRequest(req, "public", "department")
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidJoinClause)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, targets)
		})
	}
}

// joinQuery builds a query string that repeats _join once per clause.
func joinQuery(clauses []string) string {
	values := url.Values{}
	for _, clause := range clauses {
		values.Add("_join", clause)
	}
	return values.Encode()
}

func Test_qualifyField(t *testing.T) {
	t.Parallel()

	require.Equal(t, "employee.id", qualifyField("employee", "id"))
	// already qualified fields and aggregates are left as the caller wrote them
	require.Equal(t, "public.employee.name", qualifyField("employee", "public.employee.name"))
	require.Equal(t, `MAX("age")`, qualifyField("employee", `MAX("age")`))
	// a table name that is not a valid identifier can never be quoted safely
	require.Equal(t, "id", qualifyField("my-table", "id"))
}

// Test_joinTargetsByRequest_NoQueriedTable documents the guard on the
// self-join comparison: with no queried table to compare against, only
// clause-vs-clause collisions are detectable. FieldsPermissions always passes
// one, so this is about the helper not misfiring on an empty string.
func Test_joinTargetsByRequest_NoQueriedTable(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequest(http.MethodGet,
		"/public/department?_join=inner:department:a.b:$eq:c.d", nil)
	require.NoError(t, err)

	targets, err := joinTargetsByRequest(req, "public", "")
	require.NoError(t, err)
	require.Equal(t, []joinTarget{{"public", "department"}}, targets)

	// Clause-vs-clause collisions are still caught without a queried table.
	req, err = http.NewRequest(http.MethodGet,
		"/public/department?_join=inner:employee:a.b:$eq:c.d&_join=left:employee:c.d:$eq:e.f", nil)
	require.NoError(t, err)

	targets, err = joinTargetsByRequest(req, "public", "")
	require.ErrorIs(t, err, ErrInvalidJoinClause)
	require.Nil(t, targets)
}

func TestFieldsPermissionsRejectsReservedTables(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		table       string
		join        string
		queriesTbl  string
		reserved    bool
	}{
		{"queried table itself is reserved", "prest_queries", "", "", true},
		{"unqualified join target prest_queries", "test", "inner:prest_queries:test.id:$eq:prest_queries.id", "", true},
		{"schema-qualified join target prest_users", "test", "inner:public.prest_users:test.id:$eq:prest_users.id", "", true},
		{"join target in another schema", "test", "inner:other.prest_queries:test.id:$eq:prest_queries.id", "", true},
		{"upper-case join target", "test", "inner:PREST_QUERIES:test.id:$eq:PREST_QUERIES.id", "", true},
		{"configured custom queries table", "test", "inner:stored_sql:test.id:$eq:stored_sql.id", "stored_sql", true},
		{"ordinary join target is not reserved", "test", "inner:test2:test.id:$eq:test2.id", "", false},
	}

	for _, restrict := range []bool{false, true} {
		for _, tc := range testCases {
			t.Run(fmt.Sprintf("restrict=%v/%s", restrict, tc.description), func(t *testing.T) {
				cfg := permissionTestConf()
				cfg.AccessConf.Restrict = restrict
				if tc.queriesTbl != "" {
					cfg.QueriesConf.Table = tc.queriesTbl
				}
				adapter := testAdapter(cfg)

				target := "/db/public/" + tc.table
				if tc.join != "" {
					target += "?_join=" + url.QueryEscape(tc.join)
				}
				req, err := http.NewRequest(http.MethodGet, target, nil)
				require.NoError(t, err)

				_, err = adapter.FieldsPermissions(req, "db", "public", tc.table, "read", "")
				if tc.reserved {
					require.True(t, errors.Is(err, access.ErrReservedTable), "got %v", err)
					return
				}
				require.False(t, errors.Is(err, access.ErrReservedTable), "got %v", err)
			})
		}
	}
}

// withProcessCapacity empties the process-wide statement cache and sets its
// capacity to n for one serial test, restoring the previous capacity after.
// Callers must not use t.Parallel().
func withProcessCapacity(t *testing.T, n int) {
	t.Helper()
	prev := processStmts.setCapacity(0)
	processStmts.setCapacity(n)
	t.Cleanup(func() { processStmts.setCapacity(prev) })
	t.Cleanup(processStmts.stopSweeper)
}

// withStmtSQLMock is withSQLMock with pg.cache set to cache, exact SQL
// matching and a single connection, so a statement is prepared exactly once.
func withStmtSQLMock(t *testing.T, cache bool) (*postgres, sqlmock.Sqlmock, *sqlx.DB) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(describeBlindMatcher))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	cfg := defaultTestConf()
	cfg.PGCache = cache
	pg := New(cfg).(*postgres)
	pg.conn.SetDatabase(defaultMockDB)
	pg.conn.InjectDBForTest(pg.conn.GetURI(defaultMockDB), sqlxDB)
	t.Cleanup(func() { pg.conn.ResetPoolForTest() })
	t.Cleanup(pg.ClearStmt)
	t.Cleanup(processStmts.stopSweeper)
	return pg, mock, sqlxDB
}

func aggSQL(q string) string {
	return fmt.Sprintf("SELECT json_agg(s.*) FROM (SELECT * FROM (%s) s LIMIT 10000) s", q)
}

const describeTestName = "prest_describe_test"

var describeNameRegex = regexp.MustCompile(`prest_describe_[0-9a-f]{16}`)

// describeBlindMatcher is QueryMatcherEqual with the random name of a describe
// statement replaced by describeTestName.
var describeBlindMatcher = sqlmock.QueryMatcherFunc(func(expected, actual string) error {
	return sqlmock.QueryMatcherEqual.Match(expected, describeNameRegex.ReplaceAllString(actual, describeTestName))
})

// expectRead expects the first run of a read: the bare text is prepared alone
// and closed, then its capped wrap is prepared. The wrap is returned.
func expectRead(mock sqlmock.Sqlmock, q string) *sqlmock.ExpectedPrepare {
	mock.ExpectPrepare(q).WillBeClosed()
	return mock.ExpectPrepare(aggSQL(q))
}

// expectWrite expects a write script that returns no rows: counting it fails,
// so it is described and then executed. Every statement must be closed.
func expectWrite(mock sqlmock.Sqlmock, q string) *sqlmock.ExpectedExec {
	mock.ExpectPrepare(writeCountSQL(q)).WillReturnError(errors.New("no RETURNING clause"))
	run := mock.ExpectPrepare(q).WillBeClosed()
	mock.ExpectPrepare("PREPARE " + describeTestName + " AS " + q).WillBeClosed().
		ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(describeResultTypes).WillReturnRows(sqlmock.NewRows([]string{"result_types"}).AddRow(nil))
	mock.ExpectExec("DEALLOCATE " + describeTestName).WillReturnResult(sqlmock.NewResult(0, 0))
	return run.ExpectExec()
}

// expectCountedWrite expects a write script that returns rows: its counted
// form and its bare text are prepared and closed, and only the count runs.
func expectCountedWrite(mock sqlmock.Sqlmock, q string) *sqlmock.ExpectedQuery {
	count := mock.ExpectPrepare(writeCountSQL(q)).WillBeClosed()
	mock.ExpectPrepare(q).WillBeClosed()
	return count.ExpectQuery()
}

// expectOwnTx expects a statement in the transaction the adapter opens for it.
func expectOwnTx(mock sqlmock.Sqlmock, prepared string, failing bool, rows *sqlmock.Rows) {
	mock.ExpectBegin()
	q := mock.ExpectPrepare(prepared).WillBeClosed().ExpectQuery()
	if failing {
		q.WillReturnError(errors.New("boom"))
		mock.ExpectRollback()
		return
	}
	q.WillReturnRows(rows)
	mock.ExpectCommit()
}

func cappedInsertText(stmt, table string, maxRows int) string {
	return fmt.Sprintf(`WITH prest_insert AS (%s RETURNING row_to_json("%s") AS j) `+
		`SELECT c.n, r.j FROM (SELECT count(*) AS n FROM prest_insert) c `+
		`LEFT JOIN LATERAL (SELECT j FROM prest_insert LIMIT %d) r ON c.n <= %d`,
		stmt, table, maxRows, maxRows)
}

func cappedReturningText(stmt string, maxRows int) string {
	return fmt.Sprintf("WITH prest_returning AS (%s) SELECT c.n, r.* FROM (SELECT count(*) AS n FROM prest_returning) c "+
		"LEFT JOIN LATERAL (SELECT * FROM prest_returning LIMIT %d) r ON c.n <= %d", stmt, maxRows, maxRows)
}

func insertRows(objects ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"n", "j"})
	for _, o := range objects {
		rows.AddRow(len(objects), []byte(o))
	}
	return rows
}

func snapshotLen(pg *postgres) int {
	n := 0
	for _, byText := range pg.GetStmt().PrepareMap {
		n += len(byText)
	}
	return n
}

func jsonAggRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[]`))
}

// assertQueryCtxBounded runs every text through QueryCtx with pg.cache on at
// the given capacity and checks the cache never holds more than capacity
// statements and the first, evicted statement is closed.
func assertQueryCtxBounded(t *testing.T, capacity int, texts []string) {
	t.Helper()
	require.Greater(t, len(texts), capacity)
	withProcessCapacity(t, capacity)
	pg, mock, _ := withStmtSQLMock(t, true)
	for i, q := range texts {
		prep := expectRead(mock, q)
		if i == 0 {
			prep.WillBeClosed()
		}
		prep.ExpectQuery().WillReturnRows(jsonAggRows())
	}
	for _, q := range texts {
		require.NoError(t, pg.QueryCtx(context.Background(), q).Err())
		require.LessOrEqual(t, processStmts.len(), capacity)
	}
	require.Equal(t, capacity, processStmts.len())
	require.Equal(t, capacity, snapshotLen(pg))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDefaultCacheBounded(t *testing.T) {
	// pg.cache defaults to true (config/db.go); with the default capacity one
	// text past the bound evicts and closes the oldest statement.
	require.Equal(t, 512, defaultStmtCacheSize)
	texts := make([]string, defaultStmtCacheSize+1)
	for i := range texts {
		texts[i] = fmt.Sprintf("SELECT id FROM t WHERE id > %d", i)
	}
	assertQueryCtxBounded(t, defaultStmtCacheSize, texts)

	t.Run("200 distinct 3.5 KiB texts stay within the default 512 KiB budget", func(t *testing.T) {
		require.Equal(t, 512<<10, maxCachedBytes)
		require.Equal(t, 4<<10, maxCachedSQLLen)
		processStmts.mu.Lock()
		budget := processStmts.maxBytes
		processStmts.mu.Unlock()
		require.Equal(t, maxCachedBytes, budget)

		withProcessCapacity(t, defaultStmtCacheSize)
		pg, mock, _ := withStmtSQLMock(t, true)
		texts := make([]string, 200)
		for i := range texts {
			texts[i] = sizedSQL(fmt.Sprintf("%03d", i), 3584)
			prep := expectRead(mock, texts[i])
			if i == 0 {
				prep.WillBeClosed()
			}
			prep.ExpectQuery().WillReturnRows(jsonAggRows())
		}
		for _, q := range texts {
			require.NoError(t, pg.QueryCtx(context.Background(), q).Err())
			require.LessOrEqual(t, StmtCacheBytesExported(), maxCachedBytes)
		}
		require.Less(t, processStmts.len(), len(texts))
		require.Greater(t, processStmts.len(), maxCachedBytes/(4<<10))
		requireBytesConsistent(t, processStmts)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestPaginatedSQLBounded(t *testing.T) {
	// Every _page value renders a distinct LIMIT/OFFSET text (K5 keeps the
	// text); the cache still holds at most the default capacity.
	adapter := testAdapter()
	texts := make([]string, defaultStmtCacheSize+1)
	for i := range texts {
		r, err := http.NewRequest(http.MethodGet, fmt.Sprintf("/db/public/t?_page=%d&_page_size=10", i+1), nil)
		require.NoError(t, err)
		page, err := adapter.PaginateIfPossible(r)
		require.NoError(t, err)
		texts[i] = `SELECT * FROM "public"."t" ` + page
	}
	assertQueryCtxBounded(t, defaultStmtCacheSize, texts)
}

func TestSelectSQLBounded(t *testing.T) {
	// Distinct _select and _order values splice distinct identifiers into the
	// text; at capacity 4 only 4 statements stay cached.
	adapter := testAdapter()
	texts := make([]string, 12)
	for i := range texts {
		sel, err := adapter.SelectFields([]string{fmt.Sprintf("c%d", i)})
		require.NoError(t, err)
		r, err := http.NewRequest(http.MethodGet, fmt.Sprintf("/db/public/t?_order=c%d", i), nil)
		require.NoError(t, err)
		order, err := adapter.OrderByRequest(r)
		require.NoError(t, err)
		texts[i] = sel + ` "public"."t"` + order
	}
	assertQueryCtxBounded(t, 4, texts)
}

func TestScriptSQLBounded(t *testing.T) {
	// Script templates render request values into the text before
	// ExecuteScriptsCtx; reads stay within the capacity and writes take the
	// uncached path, so each write statement is closed at release.
	withProcessCapacity(t, 4)
	pg, mock, _ := withStmtSQLMock(t, true)
	var reads, writes []string
	for i := 0; i < 10; i++ {
		data := map[string]interface{}{"v": strconv.Itoa(i)}
		q, _, err := pg.ParseScriptTemplate("read", `SELECT * FROM t WHERE c = '{{.v}}'`, data)
		require.NoError(t, err)
		reads = append(reads, q)
		w, _, err := pg.ParseScriptTemplate("write", `UPDATE t SET c = '{{.v}}'`, data)
		require.NoError(t, err)
		writes = append(writes, w)
	}
	for i := range reads {
		prep := expectRead(mock, reads[i])
		if i == 0 {
			prep.WillBeClosed()
		}
		prep.ExpectQuery().WillReturnRows(jsonAggRows())
		expectWrite(mock, writes[i]).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	ctx := context.Background()
	for i := range reads {
		require.NoError(t, pg.ExecuteScriptsCtx(ctx, http.MethodGet, reads[i], nil).Err())
		require.NoError(t, pg.ExecuteScriptsCtx(ctx, http.MethodPost, writes[i], nil).Err())
		require.LessOrEqual(t, processStmts.len(), 4)
	}
	require.Equal(t, 4, snapshotLen(pg))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUncachedStmtClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("pg.cache off: the statement is closed at release and never cached", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		before := processStmts.len()
		mock.ExpectPrepare("SELECT 1").WillBeClosed()

		stmt, release, err := pg.acquireCachedStmt(ctx, db, nil, "SELECT 1")
		require.NoError(t, err)
		require.NotNil(t, stmt)
		require.Error(t, mock.ExpectationsWereMet())
		release()
		release()
		require.NoError(t, mock.ExpectationsWereMet())
		require.Equal(t, before, processStmts.len())
		require.Equal(t, 0, snapshotLen(pg))
	})

	t.Run("a prepare error returns no statement and no release", func(t *testing.T) {
		pg, mock, db := withStmtSQLMock(t, false)
		mock.ExpectPrepare("SELECT broken").WillReturnError(errors.New("syntax error"))

		stmt, release, err := pg.acquireCachedStmt(ctx, db, nil, "SELECT broken")
		require.Error(t, err)
		require.Nil(t, stmt)
		require.Nil(t, release)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a tx statement is closed at release, not at tx end, and never cached", func(t *testing.T) {
		withProcessCapacity(t, 4)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectBegin()
		tx, err := db.Begin()
		require.NoError(t, err)
		mock.ExpectPrepare("SELECT 1").WillBeClosed()

		_, release, err := pg.acquireCachedStmt(ctx, nil, tx, "SELECT 1")
		require.NoError(t, err)
		release()
		require.NoError(t, mock.ExpectationsWereMet())
		require.Equal(t, 0, processStmts.len())
		mock.ExpectRollback()
		require.NoError(t, tx.Rollback())
	})

	t.Run("a text over 4 KiB with pg.cache on is not cached and is closed at release", func(t *testing.T) {
		withProcessCapacity(t, 4)
		pg, mock, db := withStmtSQLMock(t, true)
		require.Equal(t, 4<<10, maxCachedSQLLen)
		long := sizedSQL("over", 4097)
		atLimit := sizedSQL("limit", 4096)
		mock.ExpectPrepare(long).WillBeClosed()
		mock.ExpectPrepare(atLimit)

		_, release, err := pg.acquireCachedStmt(ctx, db, nil, long)
		require.NoError(t, err)
		require.Equal(t, 0, processStmts.len())
		release()
		_, release, err = pg.acquireCachedStmt(ctx, db, nil, atLimit)
		require.NoError(t, err)
		release()
		require.Equal(t, 1, processStmts.len())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// The bare text of a read is checked alone when its wrap is not cached yet, and
// is never cached itself: only the one-column wrap stays (S60).
func TestReadGuardRunsOnlyOnCacheMiss(t *testing.T) {
	ctx := context.Background()
	const q = "SELECT *, *, * FROM t"

	t.Run("a cached wrap skips the check and the bare text is not kept", func(t *testing.T) {
		withProcessCapacity(t, 8)
		pg, mock, _ := withStmtSQLMock(t, true)
		expectRead(mock, q).ExpectQuery().WillReturnRows(jsonAggRows())
		mock.ExpectQuery(aggSQL(q)).WillReturnRows(jsonAggRows())
		mock.ExpectQuery(aggSQL(q)).WillReturnRows(jsonAggRows())

		require.NoError(t, pg.QueryCtx(ctx, q).Err())
		require.NoError(t, pg.QueryCtx(ctx, q).Err())
		require.NoError(t, pg.Query(q).Err())
		require.Equal(t, 1, processStmts.len())
		for _, byText := range pg.GetStmt().PrepareMap {
			require.Contains(t, byText, aggSQL(q))
			require.NotContains(t, byText, q)
		}
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a text that fails alone is refused every time and caches nothing", func(t *testing.T) {
		withProcessCapacity(t, 8)
		pg, mock, _ := withStmtSQLMock(t, true)
		const breakout = "SELECT 1) s) s; SELECT (1"
		for range 2 {
			mock.ExpectPrepare(breakout).WillReturnError(errors.New("syntax error"))
			require.Error(t, pg.QueryCtx(ctx, breakout).Err())
		}
		require.Equal(t, 0, processStmts.liveLen())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a full cache still checks the text", func(t *testing.T) {
		withProcessCapacity(t, 1)
		pg, mock, db := withStmtSQLMock(t, true)
		mock.ExpectPrepare("SELECT 'held'")
		_, release, err := pg.acquireCachedStmt(ctx, db, nil, "SELECT 'held'")
		require.NoError(t, err)
		defer release()
		mock.ExpectPrepare(q).WillReturnError(errors.New("syntax error"))
		require.Error(t, pg.QueryCtx(ctx, q).Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestQueryCtxClosesStmt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		failing bool
	}{{"success", false}, {"query error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, _ := withStmtSQLMock(t, false)
			q := expectRead(mock, "SELECT 1").WillBeClosed().ExpectQuery()
			if tc.failing {
				q.WillReturnError(errors.New("boom"))
			} else {
				q.WillReturnRows(jsonAggRows())
			}
			sc := pg.QueryCtx(context.Background(), "SELECT 1")
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestQueryClosesStmt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		failing bool
	}{{"success", false}, {"query error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, _ := withStmtSQLMock(t, false)
			q := expectRead(mock, "SELECT 1").WillBeClosed().ExpectQuery()
			if tc.failing {
				q.WillReturnError(errors.New("boom"))
			} else {
				q.WillReturnRows(jsonAggRows())
			}
			sc := pg.Query("SELECT 1")
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestQueryCountClosesStmt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		failing bool
	}{{"success", false}, {"query error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, _ := withStmtSQLMock(t, false)
			q := mock.ExpectPrepare("SELECT COUNT(*) FROM t").WillBeClosed().ExpectQuery()
			if tc.failing {
				q.WillReturnError(errors.New("boom"))
			} else {
				q.WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
			}
			sc := pg.QueryCount("SELECT COUNT(*) FROM t")
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestQueryCountCtxClosesStmt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		failing bool
	}{{"success", false}, {"query error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, _ := withStmtSQLMock(t, false)
			q := mock.ExpectPrepare("SELECT COUNT(*) FROM t").WillBeClosed().ExpectQuery()
			if tc.failing {
				q.WillReturnError(errors.New("boom"))
			} else {
				q.WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
			}
			sc := pg.QueryCountCtx(context.Background(), "SELECT COUNT(*) FROM t")
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestWriteSQLClosesStmt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		failing bool
	}{{"success", false}, {"exec error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, _ := withStmtSQLMock(t, false)
			e := expectWrite(mock, "UPDATE t SET c = 1")
			if tc.failing {
				e.WillReturnError(errors.New("boom"))
			} else {
				e.WillReturnResult(sqlmock.NewResult(0, 1))
			}
			sc := pg.WriteSQL("UPDATE t SET c = 1", nil)
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestWriteSQLCtxClosesStmt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		failing bool
	}{{"success", false}, {"exec error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, _ := withStmtSQLMock(t, false)
			e := expectWrite(mock, "UPDATE t SET c = 1")
			if tc.failing {
				e.WillReturnError(errors.New("boom"))
			} else {
				e.WillReturnResult(sqlmock.NewResult(0, 1))
			}
			sc := pg.WriteSQLCtx(context.Background(), "UPDATE t SET c = 1", nil)
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestInsertClosesStmt(t *testing.T) {
	t.Parallel()
	const insertSQL = `INSERT INTO "t"("name") VALUES($1)`
	prepared := cappedInsertText(insertSQL, "t", 10000)
	for _, tc := range []struct {
		name    string
		failing bool
		tx      bool
	}{{"success", false, false}, {"query error", true, false}, {"in a transaction", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, db := withStmtSQLMock(t, false)
			var tx *sql.Tx
			if tc.tx {
				mock.ExpectBegin()
				var err error
				tx, err = db.Begin()
				require.NoError(t, err)
			}
			rows := insertRows(`{"name":"x"}`)
			if tc.tx {
				mock.ExpectPrepare(prepared).WillBeClosed().ExpectQuery().WillReturnRows(rows)
			} else {
				expectOwnTx(mock, prepared, tc.failing, rows)
			}
			var sc interface{ Err() error }
			if tc.tx {
				sc = pg.InsertWithTransaction(tx, insertSQL, "x")
			} else {
				sc = pg.Insert(insertSQL, "x")
			}
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
			if tc.tx {
				mock.ExpectRollback()
				require.NoError(t, tx.Rollback())
			}
		})
	}
}

// writeCase drives the delete and update close tests: plain exec, exec error,
// RETURNING and a transaction.
type writeCase struct {
	name      string
	failing   bool
	returning bool
	tx        bool
}

var writeCases = []writeCase{
	{name: "success"},
	{name: "exec error", failing: true},
	{name: "returning", returning: true},
	{name: "returning query error", returning: true, failing: true},
	{name: "in a transaction", tx: true},
}

func runWriteClosesStmt(t *testing.T, base string, run func(pg *postgres, tx *sql.Tx, SQL string) interface{ Err() error }) {
	for _, tc := range writeCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, db := withStmtSQLMock(t, false)
			var tx *sql.Tx
			if tc.tx {
				mock.ExpectBegin()
				var err error
				tx, err = db.Begin()
				require.NoError(t, err)
			}
			SQL := base
			if tc.returning {
				SQL += " RETURNING *"
			}
			rows := sqlmock.NewRows([]string{"n", "id"}).AddRow(1, 1)
			switch {
			case tc.returning && tc.tx && tc.failing:
				mock.ExpectPrepare(cappedReturningText(SQL, 10000)).WillBeClosed().ExpectQuery().WillReturnError(errors.New("boom"))
			case tc.returning && tc.tx:
				mock.ExpectPrepare(cappedReturningText(SQL, 10000)).WillBeClosed().ExpectQuery().WillReturnRows(rows)
			case tc.returning:
				expectOwnTx(mock, cappedReturningText(SQL, 10000), tc.failing, rows)
			case tc.failing:
				mock.ExpectPrepare(SQL).WillBeClosed().ExpectExec().WillReturnError(errors.New("boom"))
			default:
				mock.ExpectPrepare(SQL).WillBeClosed().ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
			}
			sc := run(pg, tx, SQL)
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
			if tc.tx {
				mock.ExpectRollback()
				require.NoError(t, tx.Rollback())
			}
		})
	}
}

func TestDeleteClosesStmt(t *testing.T) {
	t.Parallel()
	runWriteClosesStmt(t, `DELETE FROM "t" WHERE "id"=$1`, func(pg *postgres, tx *sql.Tx, SQL string) interface{ Err() error } {
		if tx != nil {
			return pg.DeleteWithTransaction(tx, SQL, 1)
		}
		return pg.Delete(SQL, 1)
	})
}

func TestUpdateClosesStmt(t *testing.T) {
	t.Parallel()
	runWriteClosesStmt(t, `UPDATE "t" SET "name"=$1`, func(pg *postgres, tx *sql.Tx, SQL string) interface{ Err() error } {
		if tx != nil {
			return pg.UpdateWithTransaction(tx, SQL, "x")
		}
		return pg.Update(SQL, "x")
	})
}

func TestBatchInsertValuesClosesStmt(t *testing.T) {
	t.Parallel()
	const insertSQL = `INSERT INTO "t"("name") VALUES($1),($2)`
	prepared := cappedInsertText(insertSQL, "t", 10000)
	for _, tc := range []struct {
		name    string
		rows    func() *sqlmock.Rows
		queryEr bool
		failing bool
		ctx     bool
	}{
		{name: "success", rows: func() *sqlmock.Rows {
			return insertRows(`{"name":"a"}`, `{"name":"b"}`)
		}},
		{name: "success with context", ctx: true, rows: func() *sqlmock.Rows {
			return insertRows(`{"name":"a"}`)
		}},
		{name: "query error", queryEr: true, failing: true},
		{name: "scan error closes the rows", failing: true, rows: func() *sqlmock.Rows {
			return sqlmock.NewRows([]string{"a", "b", "c"}).AddRow(1, 2, 3)
		}},
		{name: "scan error with context closes the rows", ctx: true, failing: true, rows: func() *sqlmock.Rows {
			return sqlmock.NewRows([]string{"a", "b", "c"}).AddRow(1, 2, 3)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pg, mock, _ := withStmtSQLMock(t, false)
			mock.ExpectBegin()
			q := mock.ExpectPrepare(prepared).WillBeClosed().ExpectQuery()
			if tc.queryEr {
				q.WillReturnError(errors.New("boom"))
			} else {
				q.WillReturnRows(tc.rows()).RowsWillBeClosed()
			}
			if tc.failing {
				mock.ExpectRollback()
			} else {
				mock.ExpectCommit()
			}
			var sc interface{ Err() error }
			if tc.ctx {
				sc = pg.BatchInsertValuesCtx(context.Background(), insertSQL, "a", "b")
			} else {
				sc = pg.BatchInsertValues(insertSQL, "a", "b")
			}
			require.Equal(t, tc.failing, sc.Err() != nil)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestClearStmtClosesStmts(t *testing.T) {
	withProcessCapacity(t, 8)
	pg, mock, db := withStmtSQLMock(t, true)
	for _, q := range []string{"SELECT 1", "SELECT 2"} {
		expectRead(mock, q).WillBeClosed().ExpectQuery().WillReturnRows(jsonAggRows())
		require.NoError(t, pg.QueryCtx(context.Background(), q).Err())
	}
	require.Equal(t, 2, snapshotLen(pg))
	mock.ExpectPrepare("SELECT 3").WillBeClosed()
	held, release, err := pg.acquireCachedStmt(context.Background(), db, nil, "SELECT 3")
	require.NoError(t, err)

	// ClearStmt closes the idle statements at once and the held one only at
	// its release.
	pg.ClearStmt()
	require.Equal(t, 0, snapshotLen(pg))
	require.Equal(t, 0, processStmts.len())
	require.False(t, stmtClosed(held))
	require.Error(t, mock.ExpectationsWereMet())
	release()
	require.True(t, stmtClosed(held))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestStmtCacheDropsClosedPools(t *testing.T) {
	withProcessCapacity(t, 8)
	pgA, mockA, _ := withStmtSQLMock(t, true)
	pgB, mockB, _ := withStmtSQLMock(t, true)
	ctx := context.Background()
	expectRead(mockA, "SELECT 1").WillBeClosed().ExpectQuery().WillReturnRows(jsonAggRows())
	expectRead(mockB, "SELECT 1").ExpectQuery().WillReturnRows(jsonAggRows())
	require.NoError(t, pgA.QueryCtx(ctx, "SELECT 1").Err())
	require.NoError(t, pgB.QueryCtx(ctx, "SELECT 1").Err())
	require.Equal(t, 2, processStmts.len())

	owner := pgA.getStmts()
	var stmtA *sql.Stmt
	for _, byText := range processStmts.snapshot(owner) {
		stmtA = byText[aggSQL("SELECT 1")]
	}
	require.NotNil(t, stmtA)

	// Close drops and closes the adapter's statements before the pools; a
	// pool close alone would leave them cached and never mark them closed.
	mockA.ExpectClose()
	Close(pgA)
	require.Empty(t, processStmts.snapshot(owner))
	require.Equal(t, 1, processStmts.len())
	require.True(t, stmtClosed(stmtA))
	require.NoError(t, mockA.ExpectationsWereMet())

	// The second adapter's entry survives: a repeat query hits the cache.
	mockB.ExpectQuery(aggSQL("SELECT 1")).WillReturnRows(jsonAggRows())
	require.NoError(t, pgB.QueryCtx(ctx, "SELECT 1").Err())
	require.Equal(t, 1, snapshotLen(pgB))
	require.NoError(t, mockB.ExpectationsWereMet())
}

// directPrepareViolations lists calls in f that prepare a statement outside
// the bounded cache: Prepare or PrepareContext anywhere but stmt_cache.go and
// the tx-local pq.CopyIn prepares of BatchInsertCopy, and any legacy or sqlx
// prepare helper outside stmt_cache.go.
func directPrepareViolations(fset *token.FileSet, name string, f *ast.File) []string {
	var out []string
	for _, decl := range f.Decls {
		funcName := ""
		if fn, ok := decl.(*ast.FuncDecl); ok {
			funcName = fn.Name.Name
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Prepare", "PrepareContext":
				if name == "stmt_cache.go" || funcName == "BatchInsertCopy" || funcName == "BatchInsertCopyCtx" {
					return true
				}
			case "Conn", "PrepareTx", "PrepareTxContext", "Preparex", "PreparexContext", "PrepareNamed", "PrepareNamedContext":
				if name == "stmt_cache.go" {
					return true
				}
			default:
				return true
			}
			out = append(out, fmt.Sprintf("%s: %s calls %s", fset.Position(call.Pos()), funcName, sel.Sel.Name))
			return true
		})
	}
	return out
}

func TestNoDirectPrepare(t *testing.T) {
	t.Parallel()

	t.Run("the guard catches a direct prepare", func(t *testing.T) {
		t.Parallel()
		src := `package postgres
func (a *postgres) bad() { a.db.Prepare("x"); a.PrepareTxContext(nil, nil, "y"); a.db.Preparex("z"); a.db.Conn(nil) }
func (a *postgres) BatchInsertCopy() { tx.Prepare("copy") }`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "postgres.go", src, 0)
		require.NoError(t, err)
		require.Len(t, directPrepareViolations(fset, "postgres.go", f), 4)
		require.Empty(t, directPrepareViolations(fset, "stmt_cache.go", f))
	})

	t.Run("the cache allowlist guard sees every caller of acquireCachedStmt", func(t *testing.T) {
		t.Parallel()
		src := `package postgres
func (a *postgres) query() { a.acquireCachedStmt(nil, nil, nil, "") }
func (a *postgres) delete() { a.acquireCachedStmt(nil, nil, nil, ""); a.acquireUncachedStmt(nil, nil, nil, "") }`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "postgres.go", src, 0)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"query", "delete"}, cachedEntryCallers(f))
	})

	t.Run("no non-test file bypasses the entry points and only the allowlist caches", func(t *testing.T) {
		t.Parallel()
		entries, err := os.ReadDir(".")
		require.NoError(t, err)
		fset := token.NewFileSet()
		parsed := 0
		var violations, cachedCallers []string
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, name, nil, 0)
			require.NoError(t, err)
			parsed++
			violations = append(violations, directPrepareViolations(fset, name, f)...)
			cachedCallers = append(cachedCallers, cachedEntryCallers(f)...)
		}
		require.Greater(t, parsed, 5)
		require.Empty(t, violations)
		// Only statements whose one-column result pREST builds itself may be
		// cached (S60). A new caller must be reviewed and added here.
		require.ElementsMatch(t, []string{"query", "Query", "PrepareExported"}, cachedCallers)
	})
}

// cachedEntryCallers lists the functions in f that call acquireCachedStmt,
// once per call.
func cachedEntryCallers(f *ast.File) []string {
	var out []string
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "acquireCachedStmt" || sel.Sel.Name == "acquireGuardedStmt") {
				out = append(out, fn.Name.Name)
			}
			return true
		})
	}
	return out
}

func wantCappedAggregate(inner string, maxRows int) string {
	return regexp.QuoteMeta(fmt.Sprintf("SELECT json_agg(s.*) FROM (SELECT * FROM (%s) s LIMIT %d) s", inner, maxRows))
}

// guardedWrap is a statement text and the regexp of the wrap it runs in.
type guardedWrap struct {
	inner string
	wrap  string
}

func cappedWrap(inner string, maxRows int) guardedWrap {
	return guardedWrap{inner: inner, wrap: wantCappedAggregate(inner, maxRows)}
}

func budgetedWrap(inner string, nParams int) guardedWrap {
	return guardedWrap{inner: inner, wrap: wantBudgetedCTE(inner, nParams)}
}

// expectGuarded expects the bare guard prepare of the statement text, then
// the prepare of its wrap, and returns the wrap expectation for its query.
func expectGuarded(mock sqlmock.Sqlmock, w guardedWrap) *sqlmock.ExpectedPrepare {
	expectBare(mock, w.inner)
	return mock.ExpectPrepare(w.wrap)
}

func expectCapped(mock sqlmock.Sqlmock, inner string, maxRows int) *sqlmock.ExpectedPrepare {
	return expectGuarded(mock, cappedWrap(inner, maxRows))
}

// Every statement QueryCtx runs (CRUD reads, catalog reads, script GETs) is
// wrapped so the database itself returns at most max rows, whatever LIMIT the
// statement carries or lacks.
func TestQueryCtxMaxRows(t *testing.T) {
	t.Parallel()

	t.Run("default cap", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectCapped(mock, "SELECT * FROM users", 10000).
			ExpectQuery().
			WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"id":1}]`)))

		sc := adapter.QueryCtx(context.Background(), "SELECT * FROM users")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("configured cap", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 3
		expectCapped(mock, "SELECT * FROM users LIMIT 50", 3).
			ExpectQuery().
			WithArgs(1).
			WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1,2,3]`)))

		sc := adapter.QueryCtx(context.Background(), "SELECT * FROM users LIMIT 50", 1)
		require.NoError(t, sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// Query, used by catalog listings and ExecuteScripts GET, applies the same cap.
func TestQueryMaxRows(t *testing.T) {
	t.Parallel()

	t.Run("default cap", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectCapped(mock, "SELECT 1", 10000).
			ExpectQuery().
			WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

		sc := adapter.Query("SELECT 1")
		require.NoError(t, sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("configured cap", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 3
		expectCapped(mock, "SELECT 1", 3).
			ExpectQuery().
			WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

		sc := adapter.Query("SELECT 1")
		require.NoError(t, sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func returningStatement(stmt string, maxRows int) string {
	return regexp.QuoteMeta(fmt.Sprintf(
		"WITH prest_returning AS (%s) SELECT c.n, r.* FROM (SELECT count(*) AS n FROM prest_returning) c "+
			"LEFT JOIN LATERAL (SELECT * FROM prest_returning LIMIT %d) r ON c.n <= %d", stmt, maxRows, maxRows))
}

// UPDATE ... RETURNING runs in its own transaction when none is given. When
// more than max rows come back the write is rolled back and the caller gets
// dberr.ErrTooManyRows; within the cap the rows are returned as before and the
// write commits.
func TestUpdateReturningMaxRows(t *testing.T) {
	t.Parallel()

	const stmt = `UPDATE "test"."public"."users" SET "name"=$1 RETURNING "id","name"`

	t.Run("above max rolls back", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 3
		mock.ExpectBegin()
		mock.ExpectPrepare(returningStatement(stmt, 3)).
			ExpectQuery().
			WithArgs("bob").
			WillReturnRows(sqlmock.NewRows([]string{"n", "id", "name"}).AddRow(int64(4), nil, nil))
		mock.ExpectRollback()

		sc := adapter.Update(stmt, "bob")
		require.True(t, errors.Is(sc.Err(), dberr.ErrTooManyRows), "got %v", sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("at max commits and returns rows", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 3
		mock.ExpectBegin()
		mock.ExpectPrepare(returningStatement(stmt, 3)).
			ExpectQuery().
			WithArgs("bob").
			WillReturnRows(sqlmock.NewRows([]string{"n", "id", "name"}).
				AddRow(int64(3), int64(1), []byte("bob")).
				AddRow(int64(3), int64(2), "bob").
				AddRow(int64(3), int64(3), nil))
		mock.ExpectCommit()

		sc := adapter.UpdateCtx(context.Background(), stmt, "bob")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1,"name":"bob"},{"id":2,"name":"bob"},{"id":3,"name":null}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("default cap", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectBegin()
		mock.ExpectPrepare(returningStatement(stmt, 10000)).
			ExpectQuery().
			WithArgs("bob").
			WillReturnRows(sqlmock.NewRows([]string{"n", "id", "name"}).AddRow(int64(1), int64(1), "bob"))
		mock.ExpectCommit()

		sc := adapter.Update(stmt, "bob")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1,"name":"bob"}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("given transaction is left to its owner", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 3
		mock.ExpectBegin()
		mock.ExpectPrepare(returningStatement(stmt, 3)).
			ExpectQuery().
			WithArgs("bob").
			WillReturnRows(sqlmock.NewRows([]string{"n", "id", "name"}).AddRow(int64(4), nil, nil))
		mock.ExpectRollback()

		tx, err := adapter.GetTransaction()
		require.NoError(t, err)
		sc := adapter.UpdateWithTransaction(tx, stmt, "bob")
		require.True(t, errors.Is(sc.Err(), dberr.ErrTooManyRows), "got %v", sc.Err())
		require.NoError(t, tx.Rollback())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("begin failure", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		beginErr := errors.New("connection refused")
		mock.ExpectBegin().WillReturnError(beginErr)

		sc := adapter.Update(stmt, "bob")
		require.ErrorIs(t, sc.Err(), beginErr)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("prepare failure rolls back", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		prepErr := errors.New("syntax error")
		mock.ExpectBegin()
		mock.ExpectPrepare(`WITH prest_returning AS`).WillReturnError(prepErr)
		mock.ExpectRollback()

		sc := adapter.Update(stmt, "bob")
		require.ErrorIs(t, sc.Err(), prepErr)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("commit failure", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		commitErr := errors.New("commit failed")
		mock.ExpectBegin()
		mock.ExpectPrepare(`WITH prest_returning AS`).
			ExpectQuery().
			WithArgs("bob").
			WillReturnRows(sqlmock.NewRows([]string{"n", "id", "name"}).AddRow(int64(1), int64(1), "bob"))
		mock.ExpectCommit().WillReturnError(commitErr)

		sc := adapter.Update(stmt, "bob")
		require.ErrorIs(t, sc.Err(), commitErr)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("columns error rolls back", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectBegin()
		mock.ExpectPrepare(`WITH prest_returning AS`).
			ExpectQuery().
			WithArgs("bob").
			WillReturnRows(sqlmock.NewRows([]string{}))
		mock.ExpectRollback()

		sc := adapter.Update(stmt, "bob")
		require.Error(t, sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// DELETE ... RETURNING follows the same rule, and a statement that matches no
// row still answers the historical `null` body.
func TestDeleteReturningMaxRows(t *testing.T) {
	t.Parallel()

	const stmt = `DELETE FROM "test"."public"."users" WHERE "id">$1 RETURNING "id"`

	t.Run("above max rolls back", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		mock.ExpectPrepare(returningStatement(stmt, 2)).
			ExpectQuery().
			WithArgs(0).
			WillReturnRows(sqlmock.NewRows([]string{"n", "id"}).AddRow(int64(3), nil))
		mock.ExpectRollback()

		sc := adapter.DeleteCtx(context.Background(), stmt, 0)
		require.True(t, errors.Is(sc.Err(), dberr.ErrTooManyRows), "got %v", sc.Err())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("at max commits and returns rows", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		mock.ExpectPrepare(returningStatement(stmt, 2)).
			ExpectQuery().
			WithArgs(0).
			WillReturnRows(sqlmock.NewRows([]string{"n", "id"}).AddRow(int64(2), int64(1)).AddRow(int64(2), int64(2)))
		mock.ExpectCommit()

		sc := adapter.Delete(stmt, 0)
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1},{"id":2}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("zero rows keep the null body", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectBegin()
		mock.ExpectPrepare(returningStatement(stmt, 10000)).
			ExpectQuery().
			WithArgs(99).
			WillReturnRows(sqlmock.NewRows([]string{"n", "id"}).AddRow(int64(0), nil))
		mock.ExpectCommit()

		sc := adapter.Delete(stmt, 99)
		require.NoError(t, sc.Err())
		require.Equal(t, "null", string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("given transaction is left to its owner", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		mock.ExpectPrepare(returningStatement(stmt, 2)).
			ExpectQuery().
			WithArgs(0).
			WillReturnRows(sqlmock.NewRows([]string{"n", "id"}).AddRow(int64(3), nil))
		mock.ExpectRollback()

		tx, err := adapter.GetTransaction()
		require.NoError(t, err)
		sc := adapter.DeleteWithTransaction(tx, stmt, 0)
		require.True(t, errors.Is(sc.Err(), dberr.ErrTooManyRows), "got %v", sc.Err())
		require.NoError(t, tx.Rollback())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func budgetedRows(body string, count int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"json_agg", "count"}).AddRow([]byte(body), count)
}

// budgetProbe is a statement argument. database/sql calls Value while it runs
// the statement, so seen records the unreserved rows at that moment.
type budgetProbe struct {
	b    *rowbudget.Budget
	seen *int
}

func (p budgetProbe) Value() (driver.Value, error) {
	*p.seen = p.b.Remaining()
	return int64(1), nil
}

// With a request budget, QueryCtx reserves before the statement runs, fetches
// at most grant+1 rows, and refuses a statement that returns more than its
// grant. Statements of one request share the budget.
func TestQueryCtxRequestBudget(t *testing.T) {
	t.Parallel()

	const inner = "SELECT * FROM users WHERE id > $1"

	t.Run("reserve before fetch, refuse over grant, share the budget", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(5)
		ctx := rowbudget.WithBudget(context.Background(), b)
		seen := -1

		// Six rows against a grant of five: refused, and the grant comes back.
		expectGuarded(mock, budgetedWrap(inner, 1)).
			ExpectQuery().
			WithArgs(int64(1), int64(6), int64(5)).
			WillReturnRows(budgetedRows(`[1,2,3,4,5]`, 6))
		sc := adapter.QueryCtx(ctx, inner, budgetProbe{b: b, seen: &seen})
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.NotContains(t, sc.Err().Error(), "6")
		require.Equal(t, 0, seen, "the grant must be reserved before the statement runs")
		require.Equal(t, 5, b.Remaining())

		// Five rows fit the grant: the body is returned and the budget is spent.
		expectGuarded(mock, budgetedWrap(inner, 1)).
			ExpectQuery().
			WithArgs(int64(1), int64(6), int64(5)).
			WillReturnRows(budgetedRows(`[1,2,3,4,5]`, 5))
		sc = adapter.QueryCtx(ctx, inner, int64(1))
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[1,2,3,4,5]`, string(sc.Bytes()))
		require.Equal(t, 0, b.Remaining())

		// A later statement gets grant 0: the database counts one row in the
		// limited set and aggregates none of it.
		expectGuarded(mock, budgetedWrap(inner, 1)).
			ExpectQuery().
			WithArgs(int64(1), int64(1), int64(0)).
			WillReturnRows(sqlmock.NewRows([]string{"json_agg", "count"}).AddRow(nil, int64(1)))
		sc = adapter.QueryCtx(ctx, inner, int64(1))
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 0, b.Remaining())

		// An empty statement on an exhausted budget still answers [].
		expectGuarded(mock, budgetedWrap(inner, 1)).
			ExpectQuery().
			WithArgs(int64(1), int64(1), int64(0)).
			WillReturnRows(sqlmock.NewRows([]string{"json_agg", "count"}).AddRow(nil, int64(0)))
		sc = adapter.QueryCtx(ctx, inner, int64(1))
		require.NoError(t, sc.Err())
		require.Equal(t, "[]", string(sc.Bytes()))
		require.Equal(t, 0, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("unused grant is released", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 4
		b := rowbudget.New(10)
		ctx := rowbudget.WithBudget(context.Background(), b)

		// The grant is capped by http.max_rows; two of the four rows are used.
		expectGuarded(mock, budgetedWrap("SELECT 1", 0)).
			ExpectQuery().
			WillReturnRows(budgetedRows(`[1,1]`, 2))
		sc := adapter.QueryCtx(ctx, "SELECT 1")
		require.NoError(t, sc.Err())
		require.Equal(t, 8, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("refusal inside a request transaction rolls back", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(2)
		ctx := rowbudget.WithBudget(requestSettingsCtx(), b)

		expectRequestSettings(mock)
		expectGuarded(mock, budgetedWrap("SELECT 1", 0)).
			ExpectQuery().
			WillReturnRows(budgetedRows(`[1,1]`, 3))
		mock.ExpectRollback()
		sc := adapter.QueryCtx(ctx, "SELECT 1")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())

		// Within the grant the transaction commits and the rows are spent.
		expectRequestSettings(mock)
		expectGuarded(mock, budgetedWrap("SELECT 1", 0)).
			ExpectQuery().
			WillReturnRows(budgetedRows(`[1,1]`, 2))
		mock.ExpectCommit()
		sc = adapter.QueryCtx(ctx, "SELECT 1")
		require.NoError(t, sc.Err())
		require.Equal(t, 0, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// Without a budget in ctx (CLI, startup, any non-HTTP caller) QueryCtx sends
// exactly the v2 statement with the per-statement cap.
func TestQueryCtxNoBudgetUnchanged(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	adapter.cfg.HTTPMaxRows = 3
	expectBare(mock, "SELECT * FROM users")
	mock.ExpectPrepare("^" + wantCappedAggregate("SELECT * FROM users", 3) + "$").
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1,2,3]`)))

	sc := adapter.QueryCtx(context.Background(), "SELECT * FROM users")
	require.NoError(t, sc.Err())
	require.JSONEq(t, `[1,2,3]`, string(sc.Bytes()))

	// A nil budget in ctx is the same as none.
	expectBare(mock, "SELECT * FROM users")
	mock.ExpectPrepare("^" + wantCappedAggregate("SELECT * FROM users", 3) + "$").
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))
	sc = adapter.QueryCtx(rowbudget.WithBudget(context.Background(), nil), "SELECT * FROM users")
	require.NoError(t, sc.Err())
	require.NoError(t, mock.ExpectationsWereMet())
}

// Every failure of a budgeted QueryCtx releases its grant before returning the
// error, so a failed statement never spends the request's rows.
func TestQueryCtxBudgetReleasedOnError(t *testing.T) {
	t.Parallel()

	driverErr := errors.New("connection reset")
	tests := []struct {
		name   string
		ctx    func() context.Context
		expect func(mock sqlmock.Sqlmock)
	}{
		{
			name: "bare guard prepare error",
			ctx:  context.Background,
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(exactSQL("SELECT 1")).WillReturnError(driverErr)
			},
		},
		{
			name: "prepare error",
			ctx:  context.Background,
			expect: func(mock sqlmock.Sqlmock) {
				expectGuarded(mock, budgetedWrap("SELECT 1", 0)).WillReturnError(driverErr)
			},
		},
		{
			name: "query error",
			ctx:  context.Background,
			expect: func(mock sqlmock.Sqlmock) {
				expectGuarded(mock, budgetedWrap("SELECT 1", 0)).
					ExpectQuery().
					WillReturnError(driverErr)
			},
		},
		{
			name: "begin error",
			ctx:  requestSettingsCtx,
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin().WillReturnError(driverErr)
			},
		},
		{
			name: "request settings error",
			ctx:  requestSettingsCtx,
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectExec(setConfigSQL).WillReturnError(driverErr)
				mock.ExpectRollback()
			},
		},
		{
			name: "commit error",
			ctx:  requestSettingsCtx,
			expect: func(mock sqlmock.Sqlmock) {
				expectRequestSettings(mock)
				expectGuarded(mock, budgetedWrap("SELECT 1", 0)).
					ExpectQuery().
					WillReturnRows(budgetedRows(`[1]`, 1))
				mock.ExpectCommit().WillReturnError(driverErr)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			b := rowbudget.New(3)
			tc.expect(mock)

			sc := adapter.QueryCtx(rowbudget.WithBudget(tc.ctx(), b), "SELECT 1")
			require.ErrorIs(t, sc.Err(), driverErr)
			require.Equal(t, 3, b.Remaining(), "the grant must be released")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A failed database lookup happens before the reservation, so it spends
// nothing. Not parallel: withFailingDBConnect swaps a package-level hook.
func TestQueryCtxBudgetDBLookupError(t *testing.T) {
	adapter := withFailingDBConnect(t, "connect failed")
	b := rowbudget.New(3)
	ctx := rowbudget.WithBudget(context.WithValue(context.Background(), pctx.DBNameKey, "other"), b)

	sc := adapter.QueryCtx(ctx, "SELECT 1")
	require.Error(t, sc.Err())
	require.Equal(t, 3, b.Remaining())
}

// The catalog column sinks run through QueryCtx, so they spend the same
// request budget and are refused above it.
func TestShowColumnsCtxRequestBudget(t *testing.T) {
	t.Parallel()

	t.Run("ShowColumnsCtx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(2)
		mock.ExpectPrepare(`^SELECT table_schema`)
		mock.ExpectPrepare(`^WITH prest_capped AS \(SELECT \* FROM \(SELECT table_schema.*LIMIT \$1\) .*LIMIT \$2\) c\)`).
			ExpectQuery().
			WillReturnRows(budgetedRows(`[{},{}]`, 3))

		sc := adapter.ShowColumnsCtx(rowbudget.WithBudget(context.Background(), b))
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("ShowTableCtx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(2)
		mock.ExpectPrepare(`^SELECT table_schema`)
		mock.ExpectPrepare(`^WITH prest_capped AS \(SELECT \* FROM \(SELECT table_schema.*LIMIT \$3\) .*LIMIT \$4\) c\)`).
			ExpectQuery().
			WithArgs("users", "public", int64(3), int64(2)).
			WillReturnRows(budgetedRows(`[{},{}]`, 3))

		sc := adapter.ShowTableCtx(rowbudget.WithBudget(context.Background(), b), "public", "users")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// wantBudgetedCTE is the exact statement a budgeted QueryCtx prepares for a
// statement with nParams bound parameters: the limited set is a CTE whose
// LIMIT is parameter nParams+1, and the aggregate reads at most parameter
// nParams+2 rows of it. Both LIMITs are bound, never formatted into the text.
func wantBudgetedCTE(inner string, nParams int) string {
	return "^" + regexp.QuoteMeta(fmt.Sprintf(
		"WITH prest_capped AS (SELECT * FROM (%s\n) s LIMIT $%d) "+
			"SELECT (SELECT json_agg(c.*) FROM (SELECT * FROM prest_capped LIMIT $%d) c), "+
			"(SELECT count(*) FROM prest_capped)", inner, nParams+1, nParams+2)) + "$"
}

// The aggregate takes the whole row (c.*), never the bare alias: Postgres
// resolves a bare c to a user column named c before the subquery alias, so a
// table with a column c would aggregate that column instead of the rows.
func TestBudgetedSQLAggregatesWholeRow(t *testing.T) {
	t.Parallel()

	got := budgetedSQL("json_agg", `SELECT "c", "n" FROM "batch_defaults"`, 0)
	require.Contains(t, got, "SELECT json_agg(c.*) FROM (SELECT * FROM prest_capped LIMIT $2) c")
	require.NotContains(t, got, "json_agg(c)")
	require.Contains(t, budgetedSQL("jsonb_agg", "SELECT 1", 1), "jsonb_agg(c.*)")
}

// S61: the probe row (grant+1) never reaches prestd. The database counts the
// limited set and aggregates at most the grant, so the single row prestd reads
// holds at most grant rows plus the count.
func TestQueryCtxBudgetNeverReceivesProbeRow(t *testing.T) {
	t.Parallel()

	const inner = "SELECT * FROM users WHERE id > $1"
	adapter, mock := withSQLMock(t)
	b := rowbudget.New(5)
	ctx := rowbudget.WithBudget(context.Background(), b)

	// The LIMITs are bound as $2 (grant+1) and $3 (grant); no "LIMIT 6" text.
	require.NotContains(t, wantBudgetedCTE(inner, 1), "LIMIT 6")
	// The database reports six rows in the limited set but aggregates five:
	// one result row, refused, and the grant comes back.
	expectGuarded(mock, budgetedWrap(inner, 1)).
		ExpectQuery().
		WithArgs(int64(1), int64(6), int64(5)).
		WillReturnRows(budgetedRows(`[1,2,3,4,5]`, 6))
	sc := adapter.QueryCtx(ctx, inner, int64(1))
	require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
	require.Empty(t, sc.Bytes(), "a refused statement has no body")
	require.Equal(t, 5, b.Remaining())
	require.NoError(t, mock.ExpectationsWereMet())
}

// A count the budget cannot settle (a negative count from a broken driver or
// database) fails closed: no body, an error, and the grant comes back.
func TestQueryCtxBudgetSettleRefusal(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	b := rowbudget.New(5)
	expectGuarded(mock, budgetedWrap("SELECT 1", 0)).
		ExpectQuery().
		WithArgs(int64(6), int64(5)).
		WillReturnRows(budgetedRows(`[1]`, -1))

	sc := adapter.QueryCtx(rowbudget.WithBudget(context.Background(), b), "SELECT 1")
	require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
	require.Empty(t, sc.Bytes())
	require.Equal(t, 5, b.Remaining(), "the grant must be released")
	require.NoError(t, mock.ExpectationsWereMet())
}

// At exactly the grant the body is returned and the rows are spent; an empty
// set answers [] and spends nothing.
func TestQueryCtxBudgetUnderGrant(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	b := rowbudget.New(5)
	ctx := rowbudget.WithBudget(context.Background(), b)

	// Count 5 against grant 5 succeeds and leaves nothing.
	expectGuarded(mock, budgetedWrap("SELECT 1", 0)).
		ExpectQuery().
		WithArgs(int64(6), int64(5)).
		WillReturnRows(budgetedRows(`[1,1,1,1,1]`, 5))
	sc := adapter.QueryCtx(ctx, "SELECT 1")
	require.NoError(t, sc.Err())
	require.Equal(t, `[1,1,1,1,1]`, string(sc.Bytes()))
	require.Equal(t, 0, b.Remaining())
	require.NoError(t, mock.ExpectationsWereMet())

	// An empty set aggregates to NULL with count 0: [] and nothing spent.
	adapter2, mock2 := withSQLMock(t)
	b2 := rowbudget.New(5)
	expectGuarded(mock2, budgetedWrap("SELECT 1", 0)).
		ExpectQuery().
		WithArgs(int64(6), int64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"json_agg", "count"}).AddRow(nil, int64(0)))
	sc = adapter2.QueryCtx(rowbudget.WithBudget(context.Background(), b2), "SELECT 1")
	require.NoError(t, sc.Err())
	require.Equal(t, "[]", string(sc.Bytes()))
	require.Equal(t, 5, b2.Remaining())
	require.NoError(t, mock2.ExpectationsWereMet())
}

// The catalog column sinks and script GET go through the same budgeted shape
// and are refused when the database counts grant+1.
func TestShowColumnsCtxBudgetNeverReceivesProbeRow(t *testing.T) {
	t.Parallel()

	cte := func(nParams int) string {
		return fmt.Sprintf(`(?s)^WITH prest_capped AS \(SELECT \* FROM \(SELECT table_schema.*\s\) s LIMIT \$%d\) `+
			`SELECT \(SELECT json_agg\(c\.\*\) FROM \(SELECT \* FROM prest_capped LIMIT \$%d\) c\), `+
			`\(SELECT count\(\*\) FROM prest_capped\)$`, nParams+1, nParams+2)
	}

	t.Run("ShowColumnsCtx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(2)
		mock.ExpectPrepare(`^SELECT table_schema`)
		mock.ExpectPrepare(cte(0)).
			ExpectQuery().
			WithArgs(int64(3), int64(2)).
			WillReturnRows(budgetedRows(`[{},{}]`, 3))

		sc := adapter.ShowColumnsCtx(rowbudget.WithBudget(context.Background(), b))
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("ShowTableCtx", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(2)
		mock.ExpectPrepare(`^SELECT table_schema`)
		mock.ExpectPrepare(cte(2)).
			ExpectQuery().
			WithArgs("users", "public", int64(3), int64(2)).
			WillReturnRows(budgetedRows(`[{},{}]`, 3))

		sc := adapter.ShowTableCtx(rowbudget.WithBudget(context.Background(), b), "public", "users")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("script GET", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(2)
		expectGuarded(mock, budgetedWrap("SELECT * FROM users", 0)).
			ExpectQuery().
			WithArgs(int64(3), int64(2)).
			WillReturnRows(budgetedRows(`[{},{}]`, 3))

		sc := adapter.ExecuteScriptsCtx(rowbudget.WithBudget(context.Background(), b), "GET", "SELECT * FROM users", nil)
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.Equal(t, 2, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// The RETURNING sink already counts inside the database: the CTE is counted
// with count(*) and only LIMIT max rows are joined, and only when the count is
// within max. prestd never receives more than max rows. Unchanged code, pinned.
func TestReturningCountedInDatabase(t *testing.T) {
	t.Parallel()

	const stmt = `DELETE FROM "test"."public"."users" WHERE "id">$1 RETURNING "id"`
	want := "^" + regexp.QuoteMeta(
		`WITH prest_returning AS (`+stmt+`) SELECT c.n, r.* FROM (SELECT count(*) AS n FROM prest_returning) c `+
			`LEFT JOIN LATERAL (SELECT * FROM prest_returning LIMIT 2) r ON c.n <= 2`) + "$"

	t.Run("count above max is refused from the count row alone", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		// The join is empty when n > max, so prestd reads one row: the count.
		mock.ExpectPrepare(want).
			ExpectQuery().
			WithArgs(int64(0)).
			WillReturnRows(sqlmock.NewRows([]string{"n", "id"}).AddRow(int64(3), nil))
		mock.ExpectRollback()

		sc := adapter.DeleteCtx(context.Background(), stmt, int64(0))
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("count at max returns at most max rows", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		mock.ExpectPrepare(want).
			ExpectQuery().
			WithArgs(int64(0)).
			WillReturnRows(sqlmock.NewRows([]string{"n", "id"}).
				AddRow(int64(2), int64(1)).
				AddRow(int64(2), int64(2)))
		mock.ExpectCommit()

		sc := adapter.DeleteCtx(context.Background(), stmt, int64(0))
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"id":1},{"id":2}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// TestQueryCtxRefusesWrapBreakout: every read wrap (the max-rows cap and the
// budgeted CTE) nests the statement text, which a script renders from request
// data. Text that is not one complete statement could close the wrap early:
// drop the LIMIT, or append a data-modifying CTE that runs although the bare
// text fails today. The bare text is prepared first; when it fails, that error
// is the answer and no wrapped statement is ever prepared.
func TestQueryCtxRefusesWrapBreakout(t *testing.T) {
	t.Parallel()

	// Closes "(SELECT * FROM (" and its outer subquery, so the cap's LIMIT
	// would apply to a dummy subquery instead of big.
	const dropsCap = "SELECT * FROM big) s) s CROSS JOIN (SELECT 1 FROM (SELECT 1"
	// Closes the prest_capped CTE and adds one that deletes every row of u.
	const addsDML = "SELECT 1) s), d AS (DELETE FROM u RETURNING 1), x AS (SELECT * FROM (SELECT 1"
	syntaxErr := &pq.Error{Code: "42601", Message: `syntax error at or near ")"`}

	t.Run("cap wrap without a budget", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectPrepare(exactSQL(dropsCap)).WillReturnError(syntaxErr)

		sc := adapter.QueryCtx(context.Background(), dropsCap)
		require.ErrorIs(t, sc.Err(), syntaxErr)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("cap wrap on the non-context entry point", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectPrepare(exactSQL(dropsCap)).WillReturnError(syntaxErr)

		sc := adapter.Query(dropsCap)
		require.ErrorIs(t, sc.Err(), syntaxErr)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("budgeted CTE", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(5)
		mock.ExpectPrepare(exactSQL(addsDML)).WillReturnError(syntaxErr)

		sc := adapter.QueryCtx(rowbudget.WithBudget(context.Background(), b), addsDML)
		require.ErrorIs(t, sc.Err(), syntaxErr)
		require.Equal(t, 5, b.Remaining())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("budgeted CTE in a request transaction", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		b := rowbudget.New(5)
		expectRequestSettings(mock)
		mock.ExpectPrepare(exactSQL(addsDML)).WillReturnError(syntaxErr)
		mock.ExpectRollback()

		sc := adapter.QueryCtx(rowbudget.WithBudget(requestSettingsCtx(), b), addsDML)
		require.ErrorIs(t, sc.Err(), syntaxErr)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("script GET goes through the same guard", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectPrepare(exactSQL(dropsCap)).WillReturnError(syntaxErr)

		sc := adapter.ExecuteScriptsCtx(context.Background(), "GET", dropsCap, nil)
		require.ErrorIs(t, sc.Err(), syntaxErr)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a complete statement is prepared bare, then wrapped", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		expectCapped(mock, "SELECT * FROM big", 10000).
			ExpectQuery().
			WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

		sc := adapter.QueryCtx(context.Background(), "SELECT * FROM big")
		require.NoError(t, sc.Err())
		require.Equal(t, "[1]", string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// copyPrefixedReads are script texts lib/pq or PostgreSQL would read as COPY.
// lib/pq sends a COPY-prefixed text as a simple Query from Prepare inside a
// transaction, which runs it at prepare time, so none may reach the driver.
var copyPrefixedReads = []struct {
	description string
	sql         string
}{
	{"bare COPY", "COPY t TO STDOUT"},
	{"after a line comment", "-- c\nCOPY (SELECT 1) TO STDOUT"},
	{"lower case after a block comment", "/* a */ copy t TO STDOUT"},
	{"after a nested block comment (the server's rule)", "/* a /* b */ */ COPY t TO STDOUT"},
	{"after the first */ of an unbalanced comment (the driver's rule)", "/* a /* b */ COPY t TO STDOUT"},
	{"after a form feed (the server's whitespace)", "\f COPY t TO STDOUT"},
	{"mixed case after newline and tab", "\n\tCoPy t TO STDOUT"},
}

// TestQueryCtxRefusesCopyPrefixedText: a GET script whose text starts with
// COPY is refused with the fixed bounded-read text before any session,
// transaction or prepare. The sqlmock has no expectations, so a Begin, Prepare
// or Query would fail the test; a budget is neither reserved nor settled.
func TestQueryCtxRefusesCopyPrefixedText(t *testing.T) {
	t.Parallel()

	ctxs := []struct {
		description string
		ctx         func() context.Context
	}{
		{"no request settings", context.Background},
		{"request settings (a request transaction)", requestSettingsCtx},
	}
	for _, tc := range copyPrefixedReads {
		for _, c := range ctxs {
			t.Run(tc.description+" / QueryCtx / "+c.description, func(t *testing.T) {
				t.Parallel()
				adapter, mock := withSQLMock(t)
				sc := adapter.QueryCtx(c.ctx(), tc.sql)
				require.ErrorIs(t, sc.Err(), errCopyStatement)
				require.EqualError(t, sc.Err(), "statement cannot run as a bounded read")
				require.NoError(t, mock.ExpectationsWereMet())
			})
			t.Run(tc.description+" / budgeted QueryCtx / "+c.description, func(t *testing.T) {
				t.Parallel()
				adapter, mock := withSQLMock(t)
				b := rowbudget.New(7)
				sc := adapter.QueryCtx(rowbudget.WithBudget(c.ctx(), b), tc.sql)
				require.ErrorIs(t, sc.Err(), errCopyStatement)
				require.Equal(t, 7, b.Remaining())
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
		t.Run(tc.description+" / Query", func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			sc := adapter.Query(tc.sql)
			require.ErrorIs(t, sc.Err(), errCopyStatement)
			require.EqualError(t, sc.Err(), "statement cannot run as a bounded read")
			require.NoError(t, mock.ExpectationsWereMet())
		})
		t.Run(tc.description+" / ExecuteScriptsCtx GET", func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			sc := adapter.ExecuteScriptsCtx(requestSettingsCtx(), "GET", tc.sql, nil)
			require.ErrorIs(t, sc.Err(), errCopyStatement)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("guardBare refuses before preparing", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		db, err := adapter.conn.Get()
		require.NoError(t, err)
		require.ErrorIs(t, adapter.guardBare(context.Background(), db, nil, "COPY t TO STDOUT"), errCopyStatement)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// driverStartsWithCopyTable is lib/pq v1.12.3 internal/pqsql/copy_test.go
// TestStartsWithCopy, copied verbatim, plus cases that pin the driver's own
// behaviour where it differs from the server: no word boundary, no nesting,
// only " \t\r\n" as whitespace, and a line comment that ends only at "\n".
var driverStartsWithCopyTable = []struct {
	input string
	want  bool
}{
	{"COPY data;", true},
	{"copy data;", true},
	{"   COPY", true},
	{"-- comment only\nCOPY table", true},
	{"/* comment */COPY table", true},
	{"/* comment */  COPY table", true},
	{"-- comment only\n/* and another */COPY table", true},
	{"\n\n/* header */  COPY my_table FROM stdin;", true},
	{"  -- some comment\n /* block */  COPY table FROM stdin;", true},
	{"SELECT * FROM users;", false},
	{"-- some comment not terminated on purpose (or not) COPY table FROM stdin;", false},
	{"-- COPY table FROM stdin;\nSELECT * FROM users;", false},

	{"", false},
	{"c", false},
	{"co", false},
	{"cop", false},
	{"copy", true},
	{"/", false},
	{"/*", false},
	{"/* *", false},
	{"/* */", false},
	{"-", false},
	{"--", false},

	{"copyx", true},
	{"COPYRIGHT", true},
	{"/* a /* b */ COPY t", true},
	{"/* a /* b */ */ COPY t", false},
	{"/*/COPY t", true},
	{"\f COPY t", false},
	{"\v COPY t", false},
	{"-- c\rCOPY t", false},
	{"\r\nCOPY t", true},
	{"cOpY", true},
	{"SELECT 'COPY'", false},
	{"/* COPY */ SELECT 1", false},
	{"(COPY t TO STDOUT)", false},
	{";COPY t TO STDOUT", false},
	{" COPY t", false},
}

// TestStartsWithCopyMatchesDriver: driverStartsWithCopy is a byte-for-byte port
// of lib/pq's rule, and startsWithCopy is true whenever either the driver or
// the server would read the text as COPY.
func TestStartsWithCopyMatchesDriver(t *testing.T) {
	t.Parallel()

	for _, tc := range driverStartsWithCopyTable {
		t.Run("driver "+strconv.Quote(tc.input), func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, driverStartsWithCopy(tc.input))
			if tc.want {
				require.True(t, startsWithCopy(tc.input), "the union refuses whatever the driver runs as COPY")
			}
		})
	}

	for _, tc := range copyPrefixedReads {
		t.Run("union "+tc.description, func(t *testing.T) {
			t.Parallel()
			require.True(t, startsWithCopy(tc.sql))
		})
	}

	union := []struct {
		description string
		input       string
		want        bool
	}{
		{"COPY inside a literal is not leading", "SELECT 'COPY'", false},
		{"COPY inside a line comment is not leading", "-- COPY\nSELECT 1", false},
		{"COPY inside a block comment is not leading", "/* COPY */ SELECT 1", false},
		{"a word that only starts with copy is refused by the driver rule", "copyx", true},
		{"COPYRIGHT is refused by the driver rule", "COPYRIGHT", true},
		{"the server ends a line comment at a carriage return", "-- c\rCOPY t TO STDOUT", true},
		{"the server reads a vertical tab as whitespace", "\vCOPY t TO STDOUT", true},
		{"COPY directly followed by a parenthesis", "COPY(SELECT 1) TO STDOUT", true},
		{"an unterminated nested comment is not COPY to the server", "/* a /* b COPY t", false},
		{"a leading parenthesis is not COPY", "(COPY t TO STDOUT)", false},
		{"a quoted identifier is not the keyword", `"COPY" t`, false},
		{"a non-ASCII letter makes another word", "COPYé t", true},
		{"a plain SELECT", "SELECT 1", false},
		{"empty", "", false},
	}
	for _, tc := range union {
		t.Run("union "+tc.description, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, startsWithCopy(tc.input))
		})
	}
}

// cappedInsertSQL is the statement every insert path prepares: the INSERT and
// its RETURNING run inside a CTE, the database counts the returned rows, and
// at most maxRows of them are joined, only when the count is within maxRows.
// An insert rule that fans one record out to many rows can then never make
// prestd read more than maxRows rows.
func cappedInsertSQL(stmt, table string, maxRows int) string {
	return "^" + regexp.QuoteMeta(fmt.Sprintf(
		`WITH prest_insert AS (%s RETURNING row_to_json("%s") AS j) `+
			`SELECT c.n, r.j FROM (SELECT count(*) AS n FROM prest_insert) c `+
			`LEFT JOIN LATERAL (SELECT j FROM prest_insert LIMIT %d) r ON c.n <= %d`,
		stmt, table, maxRows, maxRows)) + "$"
}

// TestInsertReturningCapped (attack r10, S32 and S35): a PostgreSQL rule
// ON INSERT DO INSTEAD INSERT ... SELECT ... RETURNING turned one posted
// record into 5000 RETURNING rows that prestd read. Every insert path now runs
// the capped CTE in a transaction: a count above max rows is refused with
// dberr.ErrTooManyRows and the insert rolls back; a count within the cap
// returns today's body. A rule the server refuses inside WITH (0A000) is
// returned and nothing is committed.
func TestInsertReturningCapped(t *testing.T) {
	t.Parallel()

	const maxRows = 2
	const insertStmt = `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	const batchStmt = `INSERT INTO "test"."public"."users"("name") VALUES($1),($2)`
	notSupported := &pq.Error{Code: "0A000", Message: "DO ALSO rules are not supported for data-modifying statements in WITH"}

	type outcome struct {
		description string
		prepErr     error
		queryErr    error
		rows        func() *sqlmock.Rows
		wantErr     error
		want        string
		commits     bool
	}
	countRow := func(n int64) func() *sqlmock.Rows {
		return func() *sqlmock.Rows { return sqlmock.NewRows([]string{"n", "j"}).AddRow(n, nil) }
	}
	ops := []struct {
		name     string
		stmt     string
		args     []driver.Value
		run      func(a *postgres, ctx context.Context, tx *sql.Tx, stmt string, args ...interface{}) adapters.Scanner
		outcomes []outcome
	}{
		{
			name: "insert",
			stmt: insertStmt,
			args: []driver.Value{"alice"},
			run: func(a *postgres, ctx context.Context, tx *sql.Tx, stmt string, args ...interface{}) adapters.Scanner {
				if tx != nil {
					return a.InsertWithTransaction(tx, stmt, args...)
				}
				return a.InsertCtx(ctx, stmt, args...)
			},
			outcomes: []outcome{
				{
					description: "a rule fan-out above max rows is refused and rolled back",
					rows:        countRow(maxRows + 1),
					wantErr:     dberr.ErrTooManyRows,
				},
				{
					description: "one returned row is the body, as today",
					rows: func() *sqlmock.Rows {
						return sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(1), []byte(`{"name":"alice"}`))
					},
					want:    `{"name":"alice"}`,
					commits: true,
				},
				{
					description: "a fan-out within the cap returns the first object",
					rows: func() *sqlmock.Rows {
						return sqlmock.NewRows([]string{"n", "j"}).
							AddRow(int64(2), []byte(`{"name":"alice"}`)).
							AddRow(int64(2), []byte(`{"name":"shadow"}`))
					},
					want:    `{"name":"alice"}`,
					commits: true,
				},
				{
					description: "no returned row is the no-rows error, as today",
					rows:        countRow(0),
					wantErr:     sql.ErrNoRows,
				},
				{
					description: "a rule refused inside WITH at prepare is returned",
					prepErr:     notSupported,
					wantErr:     notSupported,
				},
				{
					description: "a rule refused inside WITH at execution is returned",
					queryErr:    notSupported,
					wantErr:     notSupported,
				},
			},
		},
		{
			name: "batch",
			stmt: batchStmt,
			args: []driver.Value{"a", "b"},
			run: func(a *postgres, ctx context.Context, tx *sql.Tx, stmt string, args ...interface{}) adapters.Scanner {
				if tx != nil {
					return a.batchInsertValues(ctx, nil, tx, stmt, args...)
				}
				return a.BatchInsertValuesCtx(ctx, stmt, args...)
			},
			outcomes: []outcome{
				{
					description: "a rule fan-out above max rows is refused and rolled back",
					rows:        countRow(maxRows + 1),
					wantErr:     dberr.ErrTooManyRows,
				},
				{
					description: "every returned row within the cap is in the array, as today",
					rows: func() *sqlmock.Rows {
						return sqlmock.NewRows([]string{"n", "j"}).
							AddRow(int64(2), []byte(`{"name":"a"}`)).
							AddRow(int64(2), []byte(`{"name":"b"}`))
					},
					want:    `[{"name":"a"},{"name":"b"}]`,
					commits: true,
				},
				{
					description: "no returned row is an empty array, as today",
					rows:        countRow(0),
					want:        `[]`,
					commits:     true,
				},
				{
					description: "a rule refused inside WITH at prepare is returned",
					prepErr:     notSupported,
					wantErr:     notSupported,
				},
				{
					description: "a rule refused inside WITH at execution is returned",
					queryErr:    notSupported,
					wantErr:     notSupported,
				},
			},
		},
	}
	// own: tx nil, the adapter begins and ends its own transaction.
	// request: the request settings transaction of inRequestTx ends it.
	// caller: the caller's transaction stays open for the caller to end.
	modes := []string{"own", "request", "caller"}

	for _, op := range ops {
		for _, mode := range modes {
			for _, oc := range op.outcomes {
				t.Run(op.name+" "+mode+" "+oc.description, func(t *testing.T) {
					t.Parallel()
					adapter, mock := withSQLMock(t)
					adapter.cfg.HTTPMaxRows = maxRows
					ctx := context.Background()
					var tx *sql.Tx
					switch mode {
					case "own":
						mock.ExpectBegin()
					case "request":
						ctx = requestSettingsCtx()
						expectRequestSettings(mock)
					case "caller":
						mock.ExpectBegin()
						db, err := adapter.conn.Get()
						require.NoError(t, err)
						tx, err = db.BeginTx(ctx, nil)
						require.NoError(t, err)
					}
					prep := mock.ExpectPrepare(cappedInsertSQL(op.stmt, "users", maxRows))
					switch {
					case oc.prepErr != nil:
						prep.WillReturnError(oc.prepErr)
					case oc.queryErr != nil:
						prep.ExpectQuery().WithArgs(op.args...).WillReturnError(oc.queryErr)
					default:
						prep.ExpectQuery().WithArgs(op.args...).WillReturnRows(oc.rows())
					}
					if mode == "caller" || !oc.commits {
						mock.ExpectRollback()
					} else {
						mock.ExpectCommit()
					}

					args := make([]interface{}, len(op.args))
					for i, v := range op.args {
						args[i] = v
					}
					sc := op.run(adapter, ctx, tx, op.stmt, args...)
					if mode == "caller" {
						// The adapter never ends the caller's transaction.
						require.NoError(t, tx.Rollback())
					}
					if oc.wantErr != nil {
						require.ErrorIs(t, sc.Err(), oc.wantErr)
					} else {
						require.NoError(t, sc.Err())
						require.JSONEq(t, oc.want, string(sc.Bytes()))
					}
					require.NoError(t, mock.ExpectationsWereMet())
				})
			}
		}
	}
}

// Insert and BatchInsertValues, the entry points without a context, run the
// same capped statement in their own transaction.
func TestInsertReturningCapped_NoContextEntryPoints(t *testing.T) {
	t.Parallel()

	const insertStmt = `INSERT INTO "test"."public"."users"("name") VALUES($1)`
	const batchStmt = `INSERT INTO "test"."public"."users"("name") VALUES($1),($2)`

	t.Run("Insert over the cap rolls back", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 1
		mock.ExpectBegin()
		mock.ExpectPrepare(cappedInsertSQL(insertStmt, "users", 1)).
			ExpectQuery().WithArgs("alice").
			WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(2), nil))
		mock.ExpectRollback()

		sc := adapter.Insert(insertStmt, "alice")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("BatchInsertValues over the cap rolls back", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 1
		mock.ExpectBegin()
		mock.ExpectPrepare(cappedInsertSQL(batchStmt, "users", 1)).
			ExpectQuery().WithArgs("a", "b").
			WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(2), nil))
		mock.ExpectRollback()

		sc := adapter.BatchInsertValues(batchStmt, "a", "b")
		require.ErrorIs(t, sc.Err(), dberr.ErrTooManyRows)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("BatchInsertValues within the cap commits", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		adapter.cfg.HTTPMaxRows = 2
		mock.ExpectBegin()
		mock.ExpectPrepare(cappedInsertSQL(batchStmt, "users", 2)).
			ExpectQuery().WithArgs("a", "b").
			WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).
				AddRow(int64(2), []byte(`{"name":"a"}`)).
				AddRow(int64(2), []byte(`{"name":"b"}`)))
		mock.ExpectCommit()

		sc := adapter.BatchInsertValues(batchStmt, "a", "b")
		require.NoError(t, sc.Err())
		require.JSONEq(t, `[{"name":"a"},{"name":"b"}]`, string(sc.Bytes()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a begin failure is returned", func(t *testing.T) {
		t.Parallel()
		adapter, mock := withSQLMock(t)
		mock.ExpectBegin().WillReturnError(errors.New("begin failed"))

		sc := adapter.Insert(insertStmt, "alice")
		require.EqualError(t, sc.Err(), "begin failed")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestQueryCtxTruncation(t *testing.T) {
	t.Parallel()

	const (
		clause = "LIMIT 3 OFFSET 0"
		sent   = "SELECT * FROM users " + clause
		probed = "SELECT * FROM users LIMIT 4 OFFSET 0"
	)
	errBoom := errors.New("boom")

	testCases := []struct {
		description string
		budget      int
		body        string
		count       int64
		dbErr       error
		wantErr     error
		wantBody    string
		wantHit     bool
		wantLeft    int
	}{
		{description: "one row more than the limit is cut to the limit", budget: 3, body: `[1,2,3]`, count: 4, wantBody: `[1,2,3]`, wantHit: true, wantLeft: 0},
		{description: "exactly the limit is not a cut", budget: 3, body: `[1,2,3]`, count: 3, wantBody: `[1,2,3]`, wantLeft: 0},
		{description: "a partly spent budget still refuses", budget: 2, body: `[1,2]`, count: 3, wantErr: dberr.ErrTooManyRows, wantLeft: 2},
		{description: "a database error records no cut", budget: 3, dbErr: errBoom, wantErr: errBoom, wantLeft: 3},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			adapter, mock := withSQLMock(t)
			adapter.cfg.HTTPMaxRows = 3
			b := rowbudget.New(tc.budget)
			truncation := rowbudget.NewTruncation(3, clause)
			ctx := rowbudget.WithTruncation(rowbudget.WithBudget(context.Background(), b), truncation)

			query := expectGuarded(mock, budgetedWrap(probed, 0)).
				ExpectQuery().
				WithArgs(int64(tc.budget+1), int64(tc.budget))
			if tc.dbErr != nil {
				query.WillReturnError(tc.dbErr)
			} else {
				query.WillReturnRows(budgetedRows(tc.body, tc.count))
			}

			sc := adapter.QueryCtx(ctx, sent)
			if tc.wantErr != nil {
				require.ErrorIs(t, sc.Err(), tc.wantErr)
			} else {
				require.NoError(t, sc.Err())
				require.JSONEq(t, tc.wantBody, string(sc.Bytes()))
			}
			require.Equal(t, tc.wantHit, truncation.Hit())
			require.True(t, truncation.Probed())
			require.Equal(t, tc.wantLeft, b.Remaining())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestQueryCtxTruncationInRequestTx(t *testing.T) {
	t.Parallel()
	adapter, mock := withSQLMock(t)
	adapter.cfg.HTTPMaxRows = 3
	truncation := rowbudget.NewTruncation(3, "LIMIT 3 OFFSET 0")
	ctx := rowbudget.WithTruncation(rowbudget.WithBudget(requestSettingsCtx(), rowbudget.New(3)), truncation)

	expectRequestSettings(mock)
	expectGuarded(mock, budgetedWrap("SELECT * FROM users LIMIT 4 OFFSET 0", 0)).
		ExpectQuery().
		WithArgs(int64(4), int64(3)).
		WillReturnRows(budgetedRows(`[1,2,3]`, 4))
	mock.ExpectCommit()

	sc := adapter.QueryCtx(ctx, "SELECT * FROM users LIMIT 3 OFFSET 0")
	require.NoError(t, sc.Err())
	require.True(t, truncation.Hit())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryCtxWithoutBudgetIgnoresTruncation(t *testing.T) {
	t.Parallel()
	adapter, mock := withSQLMock(t)
	adapter.cfg.HTTPMaxRows = 3
	truncation := rowbudget.NewTruncation(3, "LIMIT 3 OFFSET 0")

	expectCapped(mock, "SELECT * FROM users LIMIT 3 OFFSET 0", 3).
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

	sc := adapter.QueryCtx(rowbudget.WithTruncation(context.Background(), truncation), "SELECT * FROM users LIMIT 3 OFFSET 0")
	require.NoError(t, sc.Err())
	require.False(t, truncation.Probed())
	require.False(t, truncation.Hit())
}

func TestPaginateIfPossibleCapsOversizePage(t *testing.T) {
	t.Parallel()
	adapter := testAdapter()

	req, err := http.NewRequest(http.MethodGet, "/public/test?_page=2&_page_size=12000", nil)
	require.NoError(t, err)
	page, err := adapter.PaginateIfPossible(req)
	require.NoError(t, err)
	require.Equal(t, "LIMIT 10000 OFFSET 10000", page)
}

func TestParseScriptTemplateRecordsCappedPage(t *testing.T) {
	t.Parallel()
	cfg := defaultTestConf()
	cfg.HTTPMaxRows = 5
	adapter := testAdapter(cfg)
	cuts := &template.PageCuts{}

	sql, _, err := adapter.ParseScriptTemplate("capped", `SELECT * FROM users {{limitOffset "2" "6"}}`,
		map[string]interface{}{template.PageCutsKey: cuts})
	require.NoError(t, err)
	require.Equal(t, "SELECT * FROM users LIMIT 5 OFFSET 5", sql)
	require.Equal(t, []string{"LIMIT 5 OFFSET 5"}, cuts.Clauses())
}
