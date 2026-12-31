package controllers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/adapters/queryplan"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/keyset"
	"github.com/prest/prest/v2/queryguard"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/prest/prest/v2/rowbudget"
	prestscanner "github.com/prest/prest/v2/scanner"
	"github.com/prest/prest/v2/template"
)

const refusedCursorBody = `{"error":"invalid cursor: start again without _cursor"}`

var errStaleColumn = errors.New("column items.label does not exist")

// engineAnswer is what the database side does with one statement: more means the
// probe row came back, last is the position of the last returned row.
type engineAnswer struct {
	body string
	err  error
	more bool
	last keyset.Position
}

// keysetEngine stands in for an adapter that supports keyset reads: it records
// what the controller asks of the port and answers statements in order.
type keysetEngine struct {
	*mockgen.MockRequestQueryBuilder

	table     keyset.Table
	lookupErr error
	selectErr error
	stale     bool
	answers   []engineAnswer

	lookups int
	reads   []keyset.Read
	asked   []error
	sent    []string
	ran     []string
	params  [][]any
}

func (e *keysetEngine) KeysetTable(context.Context, keyset.Ref) (keyset.Table, error) {
	e.lookups++
	return e.table, e.lookupErr
}

func (e *keysetEngine) KeysetSelect(read keyset.Read) (keyset.Statement, error) {
	if e.selectErr != nil {
		return keyset.Statement{}, e.selectErr
	}
	e.reads = append(e.reads, read)
	return keyset.Statement{SQL: "KEYSET " + read.Page, Values: append(slices.Clone(read.Values), "bound"), Hidden: len(read.Order)}, nil
}

func (e *keysetEngine) KeysetStale(_ keyset.Ref, err error) bool {
	e.asked = append(e.asked, err)
	return e.stale
}

func (e *keysetEngine) query(ctx context.Context, sql string, params ...interface{}) adapters.Scanner {
	answer := e.answers[len(e.sent)]
	truncation := rowbudget.TruncationFrom(ctx)
	_, expected := truncation.Expected(sql)
	e.sent, e.ran, e.params = append(e.sent, sql), append(e.ran, truncation.Probe(sql)), append(e.params, params)
	if answer.more {
		truncation.Cut(truncation.Want(cutMax))
	}
	if expected {
		truncation.Keep(answer.last)
	}
	return &prestscanner.PrestScanner{Buff: bytes.NewBufferString(answer.body), Error: answer.err}
}

// keysetCase is one request against keysetEngine. hidden lists the columns the
// caller may not read; everything else is readable.
type keysetCase struct {
	query    string
	table    string
	where    string
	values   []interface{}
	hidden   []string
	fields   []string
	refused  error
	noBudget bool
	guard    QueryGuard
	cacher   ResponseCacher
	done     bool
	// clause is the paging of an adapter with its own rules for it.
	clause string
}

func itemsTable() keyset.Table {
	return keyset.Table{
		Key: []string{"id"},
		Columns: map[string]keyset.Column{
			"id": {Kind: "int8"}, "label": {Kind: "text", Nullable: true}, "other": {Kind: "int4"},
		},
	}
}

func value(text string) *string { return &text }

func selectedColumns(r *http.Request) []string {
	raw := r.URL.Query().Get("_select")
	if raw == "" {
		return []string{"*"}
	}
	return strings.Split(raw, ",")
}

func (e *keysetEngine) get(t *testing.T, tc keysetCase) *httptest.ResponseRecorder {
	t.Helper()
	ctrl := gomock.NewController(t)
	table := tc.table
	if table == "" {
		table = "items"
	}

	e.MockRequestQueryBuilder = mockgen.NewMockRequestQueryBuilder(ctrl)
	builder := e.MockRequestQueryBuilder.EXPECT()
	builder.DistinctClause(gomock.Any()).Return("", nil).AnyTimes()
	builder.CountByRequest(gomock.Any()).Return("", nil).AnyTimes()
	builder.JoinByRequest(gomock.Any()).Return(nil, nil).AnyTimes()
	builder.WhereByRequest(gomock.Any(), 1).Return(tc.where, tc.values, nil).AnyTimes()
	builder.GroupByClause(gomock.Any()).Return("").AnyTimes()
	builder.TimeBucketClause(gomock.Any()).Return("", nil).AnyTimes()
	builder.OrderByRequest(gomock.Any()).Return("", nil).AnyTimes()
	paging := pagingClause(cutMax)
	if tc.clause != "" {
		paging = func(*http.Request) (string, error) { return tc.clause, nil }
	}
	builder.PaginateIfPossible(gomock.Any()).DoAndReturn(paging).AnyTimes()

	perms := mockgen.NewMockPermissionsChecker(ctrl)
	perms.EXPECT().FieldsPermissions(gomock.Any(), "prest-test", "public", table, "read", "").DoAndReturn(
		func(r *http.Request, _, _, _, _, _ string) ([]string, error) {
			columns := selectedColumns(r)
			if tc.fields != nil && slices.Equal(columns, []string{"*"}) {
				return tc.fields, nil
			}
			return slices.DeleteFunc(columns, func(c string) bool { return slices.Contains(tc.hidden, c) }), nil
		}).AnyTimes()

	sqlBuilder := mockgen.NewMockSQLBuilder(ctrl)
	sqlBuilder.EXPECT().SelectFields(gomock.Any()).Return("SELECT list FROM", tc.refused).AnyTimes()
	sqlBuilder.EXPECT().SelectSQL("SELECT list FROM", "prest-test", "public", table).Return("SELECT list FROM " + table).AnyTimes()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(e.query).AnyTimes()
	executor.EXPECT().QueryCtx(gomock.Any(), gomock.Any()).DoAndReturn(e.query).AnyTimes()

	h := NewCRUDHandler(Deps{
		Perms: perms, SQL: sqlBuilder, Builder: e, Executor: executor, DB: mockDatabaseRegistry(ctrl),
		MaxRows: cutMax, QueryGuard: tc.guard, Cache: tc.cacher,
	})
	req := crudRequest(http.MethodGet, "/prest-test/public/"+table+tc.query, map[string]string{
		"database": "prest-test", "schema": "public", "table": table,
	})
	if !tc.noBudget {
		req = req.WithContext(rowbudget.WithBudget(req.Context(), rowbudget.New(cutMax)))
	}
	if tc.done {
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	h.Select(rec, req)
	return rec
}

// nextQuery returns the query of the next link, or nil when there is none. It
// also pins the shape: one value, query only, no host and no path.
func nextQuery(t *testing.T, rec *httptest.ResponseRecorder) url.Values {
	t.Helper()
	links := rec.Header().Values("Link")
	if len(links) == 0 {
		return nil
	}
	require.Len(t, links, 1)
	target, ok := strings.CutSuffix(links[0], `>; rel="next"`)
	require.True(t, ok, links[0])
	target, ok = strings.CutPrefix(target, "<?")
	require.True(t, ok, links[0])
	query, err := url.ParseQuery(target)
	require.NoError(t, err)
	return query
}

func itemsOrder(t *testing.T, raw string) []keyset.Term {
	t.Helper()
	order, ok := itemsTable().Order(raw, "items")
	require.True(t, ok)
	return order
}

func itemsFingerprint(t *testing.T, query string) string {
	t.Helper()
	values, err := url.ParseQuery(strings.TrimPrefix(query, "?"))
	require.NoError(t, err)
	ref := keyset.Ref{Database: "prest-test", Schema: "public", Table: "items"}
	return keyset.Fingerprint(ref, itemsOrder(t, values.Get("_order")), template.ReadFilters(values))
}

func decodeNext(t *testing.T, rec *httptest.ResponseRecorder, query string, terms int) keyset.Cursor {
	t.Helper()
	next := nextQuery(t, rec)
	require.NotNil(t, next, "no next link")
	cursor, err := keyset.Decode(next.Get("_cursor"), itemsFingerprint(t, query), terms)
	require.NoError(t, err)
	return cursor
}

func encodeCursor(t *testing.T, query string, cursor keyset.Cursor) string {
	t.Helper()
	raw, ok := cursor.Encode(itemsFingerprint(t, query))
	require.True(t, ok)
	return raw
}

func withCursor(query, raw string) string {
	if query == "" {
		return "?_cursor=" + raw
	}
	return query + "&_cursor=" + raw
}

func TestKeysetReadDescribesTheRequest(t *testing.T) {
	t.Parallel()

	engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{
		{body: twoRows, more: true, last: keyset.Position{nil, value("7")}},
	}}
	rec := engine.get(t, keysetCase{
		query: "?_order=-label&_page_size=2&_select=label,label&other=5", where: `"other" = $1`, values: []interface{}{"5"},
	})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, twoRows, rec.Body.String())
	require.Equal(t, []keyset.Read{{
		Ref:     keyset.Ref{Database: "prest-test", Schema: "public", Table: "items"},
		Fields:  []string{"label", "label"},
		Where:   `"other" = $1`,
		Values:  []any{"5"},
		Order:   []keyset.Term{{Column: "label", Desc: true}, {Column: "id"}},
		Columns: []keyset.Column{{Kind: "text", Nullable: true}, {Kind: "int8"}},
		Page:    "LIMIT 2 OFFSET 0",
	}}, engine.reads)
	require.Equal(t, []string{"KEYSET LIMIT 2 OFFSET 0"}, engine.sent)
	require.Equal(t, []string{"KEYSET LIMIT 3 OFFSET 0"}, engine.ran)
	require.Equal(t, [][]any{{"5", "bound"}}, engine.params)
	require.Empty(t, rec.Header().Values(rowbudget.TruncatedHeader))

	const filters = "?_order=-label&other=5"
	require.Equal(t, keyset.Cursor{Position: keyset.Position{nil, value("7")}}, decodeNext(t, rec, filters, 2))
	next := nextQuery(t, rec)
	next.Del("_cursor")
	require.Equal(t, url.Values{"_order": {"-label"}, "_page_size": {"2"}, "_select": {"label,label"}, "other": {"5"}}, next)
}

func TestKeysetWalkFollowsItsLinks(t *testing.T) {
	t.Parallel()

	engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{
		{body: threeRows, more: true, last: keyset.Position{value("3")}},
		{body: threeRows, more: true, last: keyset.Position{value("6")}},
		{body: threeRows, last: keyset.Position{value("9")}},
	}}
	first := engine.get(t, keysetCase{})
	require.Equal(t, "true", first.Header().Get(rowbudget.TruncatedHeader))

	second := engine.get(t, keysetCase{query: "?" + nextQuery(t, first).Encode()})
	require.Equal(t, "true", second.Header().Get(rowbudget.TruncatedHeader), "a cursor read without a size is still cut by http.max_rows")
	last := engine.get(t, keysetCase{query: "?" + nextQuery(t, second).Encode()})
	require.Equal(t, http.StatusOK, last.Code)
	require.Nil(t, nextQuery(t, last), "an exactly full last page has no next link")
	require.Empty(t, last.Header().Values(rowbudget.TruncatedHeader))

	require.Nil(t, engine.reads[0].After)
	require.Equal(t, keyset.Position{value("3")}, engine.reads[1].After)
	require.Equal(t, keyset.Position{value("6")}, engine.reads[2].After)
	for _, read := range engine.reads {
		require.Equal(t, "LIMIT 3 OFFSET 0", read.Page)
	}
}

// Everything that cannot use a cursor keeps today's exact statement and still
// gets a link, by page number.
func TestSelectEligibility(t *testing.T) {
	t.Parallel()

	partitioned := itemsTable()
	partitioned.Unordered = true
	cases := []struct {
		name  string
		table *keyset.Table
		tc    keysetCase
	}{
		{name: "join", tc: keysetCase{query: "?_join=inner:u:u.id:$eq:items.id"}},
		{name: "group by", tc: keysetCase{query: "?_groupby=label"}},
		{name: "count", tc: keysetCase{query: "?_count=id"}},
		{name: "count first alone", tc: keysetCase{query: "?_count_first=true"}},
		{name: "distinct", tc: keysetCase{query: "?_distinct=true"}},
		{name: "vector order", tc: keysetCase{query: "?_korder=label:l2:[1]"}},
		{name: "time bucket", tc: keysetCase{query: "?_time_bucket=1h:label"}},
		{name: "aggregate", tc: keysetCase{query: "?_select=max:other"}},
		{name: "normalized aggregate", tc: keysetCase{fields: []string{`MAX("other")`}}},
		{name: "dotted name", tc: keysetCase{query: "?_select=items.label"}},
		{name: "star with a name", tc: keysetCase{query: "?_select=*,label"}},
		{name: "two stars", tc: keysetCase{query: "?_select=*,*"}},
		{name: "order by another table", tc: keysetCase{query: "?_order=u.label"}},
		{name: "order by an unusable type", tc: keysetCase{query: "?_order=price"}},
		{name: "no key", table: &keyset.Table{}},
		{name: "unordered table without an order", table: &partitioned},
		{name: "no row budget", tc: keysetCase{noBudget: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			table := itemsTable()
			if tc.table != nil {
				table = *tc.table
			}
			engine := &keysetEngine{table: table, answers: []engineAnswer{{body: threeRows, more: true}}}
			rec := engine.get(t, tc.tc)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Empty(t, engine.reads)
			require.Equal(t, []string{"SELECT list FROM items LIMIT 3 OFFSET 0"}, engine.sent)
			next := nextQuery(t, rec)
			require.Equal(t, "2", next.Get("_page"))
			require.Equal(t, "3", next.Get("_page_size"))
			require.False(t, next.Has("_cursor"))

			refused := engine.get(t, keysetCase{
				query: withCursor(tc.tc.query, "AAAA"), fields: tc.tc.fields, noBudget: tc.tc.noBudget,
			})
			require.Equal(t, http.StatusBadRequest, refused.Code)
			require.JSONEq(t, refusedCursorBody, refused.Body.String())
			require.Len(t, engine.sent, 1)
		})
	}

	t.Run("a partitioned table gets a cursor once the client orders it", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: partitioned, answers: []engineAnswer{{body: threeRows, more: true, last: keyset.Position{value("a"), value("1")}}}}
		rec := engine.get(t, keysetCase{query: "?_order=label"})
		require.True(t, nextQuery(t, rec).Has("_cursor"))
	})
}

// Every _select form the engines accept, and the ones they refuse. The answer
// is compared with the one a table without a key gives, which is today's path.
func TestSelectFormsKeepTodaysAnswer(t *testing.T) {
	t.Parallel()

	refused := errors.New("invalid identifier")
	cases := []struct {
		name    string
		form    string
		cursor  bool
		refused error
	}{
		{name: "star", form: "*", cursor: true},
		{name: "one name", form: "label", cursor: true},
		{name: "names", form: "label,other", cursor: true},
		{name: "repeated name", form: "label,label", cursor: true},
		{name: "aggregate keyword as a name", form: "sum", cursor: true},

		{name: "table and name", form: "items.label"},
		{name: "schema, table and name", form: "public.items.label"},
		{name: "plain and dotted names", form: "id,items.label"},
		{name: "table star", form: "items.*"},
		{name: "schema and table star", form: "public.items.*"},
		{name: "star and a name", form: "*,label"},
		{name: "aggregate", form: "max:other"},
		{name: "aggregate of a dotted name", form: "max:items.other"},
		{name: "aggregate of star", form: "max:*"},
		{name: "aggregate with an alias", form: "max:other:top"},
		{name: "quoted aggregate", form: `MAX("other")`},
		{name: "quoted aggregate with an alias", form: `MAX("other") AS "top"`},
		{name: "backquoted aggregate", form: "MAX(`other`)"},

		{name: "quoted name", form: `"label"`, refused: refused},
		{name: "backquoted name", form: "`label`", refused: refused},
		{name: "json path", form: "label->>a", refused: refused},
		{name: "json path with a type", form: "label->>a:jsonb", refused: refused},
		{name: "sql alias", form: "label AS l", refused: refused},
		{name: "alias suffix", form: "label:l", refused: refused},
		{name: "other function", form: "lower(label)", refused: refused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			request := keysetCase{query: "?_select=" + url.QueryEscape(tc.form), refused: tc.refused}
			page := engineAnswer{body: threeRows, more: true, last: keyset.Position{value("3")}}
			today := &keysetEngine{answers: []engineAnswer{page}}
			want := today.get(t, request)
			engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{page}}
			got := engine.get(t, request)

			require.Equal(t, want.Code, got.Code)
			require.Equal(t, want.Body.String(), got.Body.String())
			if tc.refused != nil {
				require.Equal(t, http.StatusBadRequest, got.Code)
				require.Empty(t, engine.sent)
				return
			}
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			require.Equal(t, tc.cursor, nextQuery(t, got).Has("_cursor"))
			require.Equal(t, !tc.cursor, nextQuery(t, got).Has("_page"))
			if !tc.cursor {
				require.Empty(t, engine.reads, "the port never sees this list")
				require.Equal(t, today.sent, engine.sent)
			}
		})
	}
}

func TestPageSizeZeroRunsTodaysStatement(t *testing.T) {
	t.Parallel()

	engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: "[]"}}}
	rec := engine.get(t, keysetCase{query: "?_page_size=0"})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Nil(t, nextQuery(t, rec))
	require.Zero(t, engine.lookups)
	require.Equal(t, []string{"SELECT list FROM items LIMIT 0 OFFSET 0"}, engine.sent)
}

// A cursor that was not made for this request answers 400 before any statement.
func TestCursorRefused(t *testing.T) {
	t.Parallel()

	good := encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}})
	forged := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }
	fingerprint := itemsFingerprint(t, "")
	cases := map[string]string{
		"empty":                 "?_cursor=",
		"twice":                 "?_cursor=" + good + "&_cursor=" + good,
		"with a page":           "?_page=2&_cursor=" + good,
		"truncated":             "?_cursor=" + good[:len(good)-3],
		"not base64":            "?_cursor=%27%20OR%201=1",
		"too long":              "?_cursor=" + strings.Repeat("A", 10240),
		"another order":         "?_order=label&_cursor=" + good,
		"another filter":        "?other=1&_cursor=" + good,
		"page size zero":        "?_page_size=0&_cursor=" + good,
		"null in the key":       "?_cursor=" + forged(`{"v":1,"f":"`+fingerprint+`","k":[null],"s":0}`),
		"too many values":       "?_cursor=" + forged(`{"v":1,"f":"`+fingerprint+`","k":["1","2"],"s":0}`),
		"another version":       "?_cursor=" + forged(`{"v":2,"f":"`+fingerprint+`","k":["1"],"s":0}`),
		"negative skip":         "?_cursor=" + forged(`{"v":1,"f":"`+fingerprint+`","k":["1"],"s":-1}`),
		"no room left to skip":  "?_cursor=" + encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value(longestValue(t))}}),
		"made for other column": "?_order=other&_cursor=" + encodeCursor(t, "?_order=label", keyset.Cursor{Position: keyset.Position{value("a"), value("1")}}),
	}
	for name, query := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			engine := &keysetEngine{table: itemsTable()}
			rec := engine.get(t, keysetCase{query: query})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.JSONEq(t, refusedCursorBody, rec.Body.String())
			require.Empty(t, engine.sent)
		})
	}

	t.Run("another table", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable()}
		rec := engine.get(t, keysetCase{table: "things", query: "?_cursor=" + good})
		require.JSONEq(t, refusedCursorBody, rec.Body.String())
		require.Empty(t, engine.sent)
	})
	t.Run("a value that does not fit its column", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), selectErr: keyset.ErrInvalid}
		rec := engine.get(t, keysetCase{query: "?_cursor=" + good})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, refusedCursorBody, rec.Body.String())
		require.Empty(t, engine.sent)
	})
	t.Run("an adapter without the port", func(t *testing.T) {
		t.Parallel()
		fake := &readFake{body: threeRows}
		rec := tableSelect(t, "?_cursor="+good, fake, nil, nil)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, refusedCursorBody, rec.Body.String())
		require.Empty(t, fake.sql)
	})
}

// longestValue is the longest key that still encodes with skip 0.
func longestValue(t *testing.T) string {
	t.Helper()
	fingerprint := itemsFingerprint(t, "")
	for n := keyset.MaxCursor; n > 0; n-- {
		text := strings.Repeat("a", n)
		if _, ok := (keyset.Cursor{Position: keyset.Position{&text}}).Encode(fingerprint); ok {
			return text
		}
	}
	t.Fatal("no value fits a cursor")
	return ""
}

// A key or order column the caller cannot read is neither ordered by, nor put
// in the link, on the first page or on a later one.
func TestKeysetNeedsReadableColumns(t *testing.T) {
	t.Parallel()

	composite := itemsTable()
	composite.Key = []string{"id", "secret"}
	composite.Columns["secret"] = keyset.Column{Kind: "text"}
	comma := itemsTable()
	comma.Key = []string{"secret,label"}
	comma.Columns["secret,label"] = keyset.Column{Kind: "text"}

	cases := []struct {
		name  string
		table keyset.Table
		tc    keysetCase
	}{
		{"unreadable key", itemsTable(), keysetCase{query: "?_select=label", hidden: []string{"id"}}},
		{"half of a composite key", composite, keysetCase{query: "?_select=id,label", hidden: []string{"secret"}}},
		{"a key name that would be split into two questions", comma, keysetCase{query: "?_select=label", hidden: []string{"secret"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			engine := &keysetEngine{table: tc.table, answers: []engineAnswer{{body: threeRows, more: true, last: keyset.Position{value("hush")}}}}
			rec := engine.get(t, tc.tc)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Empty(t, engine.reads)
			require.Equal(t, url.Values{"_select": {tc.tc.query[len("?_select="):]}, "_page": {"2"}, "_page_size": {"3"}}, nextQuery(t, rec))
		})
	}

	t.Run("a cursor of a caller who can read more is refused", func(t *testing.T) {
		t.Parallel()
		cursor := encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}})
		engine := &keysetEngine{table: itemsTable()}
		rec := engine.get(t, keysetCase{query: "?_select=label&_cursor=" + cursor, hidden: []string{"id"}})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, refusedCursorBody, rec.Body.String())
		require.Empty(t, engine.sent)
	})
	t.Run("an unreadable order column the builder did not list", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: threeRows, more: true}}}
		rec := engine.get(t, keysetCase{query: "?_order=label&_select=other", hidden: []string{"label"}})
		require.Empty(t, engine.reads)
		require.False(t, nextQuery(t, rec).Has("_cursor"))
	})
}

// rejectingGuard refuses the key-ordered statement. verdict is what it says
// about today's; checked and rejected record the statements it was asked about.
type rejectingGuard struct {
	verdict  error
	accept   bool
	checked  []string
	rejected []string
}

type rejectingExecutor struct {
	adapters.QueryExecutor
	guard *rejectingGuard
}

func (g *rejectingGuard) Wrap(inner adapters.QueryExecutor) adapters.QueryExecutor {
	return rejectingExecutor{inner, g}
}

func (e rejectingExecutor) CheckCtx(_ context.Context, sql string, _ ...interface{}) error {
	e.guard.checked = append(e.guard.checked, sql)
	return e.guard.verdict
}

func (e rejectingExecutor) QueryCtx(ctx context.Context, sql string, params ...interface{}) adapters.Scanner {
	if strings.HasPrefix(sql, "KEYSET") && !e.guard.accept {
		e.guard.rejected = append(e.guard.rejected, sql)
		return &prestscanner.PrestScanner{Error: &queryguard.RejectionError{Rule: queryguard.RuleSeqScan, Reason: "scan"}}
	}
	return e.QueryExecutor.QueryCtx(ctx, sql, params...)
}

// uncheckedGuard cannot judge a statement without running it.
type uncheckedGuard struct{}

func (uncheckedGuard) Wrap(inner adapters.QueryExecutor) adapters.QueryExecutor {
	return struct{ adapters.QueryExecutor }{inner}
}

// scanGuard is the real guard over a planner that sees what PostgreSQL does: a
// sequential scan for today's statement, an index walk once it is key ordered.
type scanGuard struct{ planned *[]string }

type scanPlanner struct {
	adapters.QueryExecutor
	planned *[]string
}

func (g scanGuard) Wrap(inner adapters.QueryExecutor) adapters.QueryExecutor {
	return queryguard.NewEnforcer(queryguard.Policies{Default: queryguard.Policy{RejectSeqScan: true}}).Wrap(scanPlanner{inner, g.planned})
}

func (p scanPlanner) Explain(string, ...interface{}) (*queryplan.Node, error) {
	return nil, errors.New("no context")
}

func (p scanPlanner) ExplainCtx(_ context.Context, sql string, _ ...interface{}) (*queryplan.Node, error) {
	*p.planned = append(*p.planned, sql)
	if strings.HasPrefix(sql, "KEYSET") {
		return &queryplan.Node{Operation: queryplan.OpIndexScan, Relation: "items"}, nil
	}
	return &queryplan.Node{Operation: queryplan.OpSeqScan, Relation: "items"}, nil
}

// The guard judges today's statement. The key order would otherwise turn the
// sequential scan it refuses into an index walk it accepts, and a hand-made
// cursor would do the same.
func TestGuardJudgesTodaysStatementFirst(t *testing.T) {
	t.Parallel()

	const todays = `SELECT list FROM items WHERE "other" = $1 LIMIT 3 OFFSET 0`
	filtered := func(query string, guard QueryGuard) keysetCase {
		return keysetCase{query: query, where: `"other" = $1`, values: []interface{}{"5"}, guard: guard}
	}
	cursor := "?_cursor=" + encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}})

	for name, query := range map[string]string{"without a cursor": "", "with a cursor": cursor} {
		t.Run("a scan is refused "+name, func(t *testing.T) {
			t.Parallel()
			var planned []string
			engine := &keysetEngine{table: itemsTable()}
			rec := engine.get(t, filtered(query, scanGuard{&planned}))
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), `"rule":"reject_seq_scan"`)
			require.Equal(t, []string{todays}, planned)
			require.Empty(t, engine.sent)
		})
		t.Run("a planning error keeps its answer "+name, func(t *testing.T) {
			t.Parallel()
			guard := &rejectingGuard{accept: true, verdict: fmt.Errorf("query guard could not plan the query: %w", stateError{"22P02", "pq: bad filter"})}
			engine := &keysetEngine{table: itemsTable()}
			rec := engine.get(t, filtered(query, guard))
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.JSONEq(t, `{"error":"query guard could not plan the query: pq: bad filter"}`, rec.Body.String())
			require.Len(t, guard.checked, 1)
			require.Empty(t, engine.sent)
		})
		t.Run("an accepted read is key ordered "+name, func(t *testing.T) {
			t.Parallel()
			guard := &rejectingGuard{accept: true}
			engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: twoRows}}}
			rec := engine.get(t, filtered(query, guard))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []string{todays}, guard.checked)
			require.Equal(t, []string{"KEYSET LIMIT 3 OFFSET 0"}, engine.sent)
		})
	}
	t.Run("a cursor that is not valid is 400 before any check", func(t *testing.T) {
		t.Parallel()
		guard := &rejectingGuard{verdict: &queryguard.RejectionError{Rule: queryguard.RuleSeqScan}}
		engine := &keysetEngine{table: itemsTable()}
		rec := engine.get(t, filtered("?_cursor=AAAA", guard))
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, refusedCursorBody, rec.Body.String())
		require.Empty(t, guard.checked)
	})
	t.Run("a guard that cannot check gets today's statement", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: threeRows, more: true}}}
		rec := engine.get(t, filtered("", uncheckedGuard{}))
		require.Equal(t, []string{todays}, engine.sent)
		require.Equal(t, "2", nextQuery(t, rec).Get("_page"))

		engine = &keysetEngine{table: itemsTable()}
		rec = engine.get(t, filtered(cursor, uncheckedGuard{}))
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, refusedCursorBody, rec.Body.String())
		require.Empty(t, engine.sent)
	})
}

func TestKeysetFallback(t *testing.T) {
	t.Parallel()

	const todays = "SELECT list FROM items LIMIT 3 OFFSET 0"
	cursor := "?_cursor=" + encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}})
	requirePageLink := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, url.Values{"_page": {"2"}, "_page_size": {"3"}}, nextQuery(t, rec))
	}

	t.Run("a stale key runs today's statement once", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), stale: true, answers: []engineAnswer{{err: errStaleColumn}, {body: threeRows, more: true}}}
		requirePageLink(t, engine.get(t, keysetCase{}))
		require.Equal(t, []string{"KEYSET LIMIT 3 OFFSET 0", todays}, engine.sent)
		require.Equal(t, "SELECT list FROM items LIMIT 4 OFFSET 0", engine.ran[1], "the retry has its own probe")
	})
	t.Run("a second failure is final", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), stale: true, answers: []engineAnswer{{err: errStaleColumn}, {err: errStaleColumn}}}
		rec := engine.get(t, keysetCase{})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), errStaleColumn.Error())
		require.Len(t, engine.sent, 2)
	})
	t.Run("a stale key with a cursor is refused and dropped", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), stale: true, answers: []engineAnswer{{err: errStaleColumn}}}
		rec := engine.get(t, keysetCase{query: cursor})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, refusedCursorBody, rec.Body.String())
		require.Len(t, engine.sent, 1)
		require.Equal(t, []error{errStaleColumn}, engine.asked)
	})
	t.Run("a guard rejection runs today's statement once", func(t *testing.T) {
		t.Parallel()
		guard := &rejectingGuard{}
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: threeRows, more: true}}}
		requirePageLink(t, engine.get(t, keysetCase{guard: guard}))
		require.Equal(t, []string{"KEYSET LIMIT 3 OFFSET 0"}, guard.rejected)
		require.Equal(t, []string{todays}, engine.sent)
	})
	t.Run("a guard rejection with a cursor stays 422", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable()}
		rec := engine.get(t, keysetCase{query: cursor, guard: &rejectingGuard{}})
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
		require.Empty(t, engine.sent)
	})
	for name, query := range map[string]string{"": "", " with a cursor": cursor} {
		t.Run("an unavailable database is not retried"+name, func(t *testing.T) {
			t.Parallel()
			engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: dberr.ErrUnavailable}}}
			rec := engine.get(t, keysetCase{query: query})
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Len(t, engine.sent, 1)
		})
		t.Run("too many rows keeps its message"+name, func(t *testing.T) {
			t.Parallel()
			engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: dberr.ErrTooManyRows}}}
			rec := engine.get(t, keysetCase{query: query})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), dberr.ErrTooManyRows.Error())
			require.Len(t, engine.sent, 1)
		})
	}
	t.Run("a statement the engine cannot build runs today's", func(t *testing.T) {
		t.Parallel()
		engine := &keysetEngine{table: itemsTable(), selectErr: errors.New("invalid identifier"), answers: []engineAnswer{{body: threeRows, more: true}}}
		requirePageLink(t, engine.get(t, keysetCase{}))
		require.Equal(t, []string{todays}, engine.sent)
	})
}

func TestKeyLookupFailure(t *testing.T) {
	t.Parallel()

	cursor := "?_cursor=" + encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}})

	engine := &keysetEngine{lookupErr: errors.New("lookup broke"), answers: []engineAnswer{{body: threeRows, more: true}}}
	rec := engine.get(t, keysetCase{})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "2", nextQuery(t, rec).Get("_page"))
	require.Equal(t, []string{"SELECT list FROM items LIMIT 3 OFFSET 0"}, engine.sent)

	engine = &keysetEngine{lookupErr: errors.New("lookup broke")}
	rec = engine.get(t, keysetCase{query: cursor})
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "lookup broke")

	// The server stopped only the lookup: the read is sent as before cursors
	// existed, and its own outcome is the answer.
	for name, err := range map[string]error{
		"statement timeout": stateError{"57014", "pq: canceling statement"},
		"lock timeout":      stateError{"55P03", "pq: lock timeout"},
		"engine timeout":    &dberr.TimeoutError{Err: errors.New("Error 3024: interrupted")},
	} {
		t.Run(name+" of the lookup only", func(t *testing.T) {
			t.Parallel()
			engine := &keysetEngine{lookupErr: err, answers: []engineAnswer{{body: threeRows, more: true}}}
			rec := engine.get(t, keysetCase{})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, "2", nextQuery(t, rec).Get("_page"))
			require.Equal(t, []string{"SELECT list FROM items LIMIT 3 OFFSET 0"}, engine.sent)

			engine = &keysetEngine{lookupErr: err}
			rec = engine.get(t, keysetCase{query: cursor})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Empty(t, engine.sent)
		})
	}

	// The database does not answer: one attempt, and the 503 a read without a
	// lookup gives.
	for _, tc := range []struct {
		name string
		err  error
		done bool
	}{
		{"unavailable", dberr.ErrUnavailable, false},
		{"request deadline", context.DeadlineExceeded, false},
		{"cancelled", context.Canceled, false},
		{"server shutting down", stateError{"57P01", "pq: terminating connection"}, false},
		{"connection failure", stateError{"08006", "pq: connection failure"}, false},
		{"statement cancelled with the request", stateError{"57014", "pq: canceling statement"}, true},
		{"any error once the request is over", errors.New("driver text"), true},
	} {
		for _, query := range []string{"", cursor} {
			t.Run(tc.name+" "+query, func(t *testing.T) {
				t.Parallel()
				engine := &keysetEngine{lookupErr: tc.err}
				rec := engine.get(t, keysetCase{query: query, done: tc.done})
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				require.JSONEq(t, `{"error":"database unavailable"}`, rec.Body.String())
				require.Empty(t, engine.sent)
			})
		}
	}
}

type stateError struct{ state, text string }

func (e stateError) Error() string    { return e.text }
func (e stateError) SQLState() string { return e.state }

// The database can refuse a forged value the engine could not check. Neither the
// answer nor the log repeats it. It changes the default logger, so it is serial.
func TestForgedCursorValueIsNotEchoed(t *testing.T) {
	const forged = "f0rged"
	cursor := "?_cursor=" + encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value(forged)}})
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	for name, err := range map[string]error{
		"bad date":        stateError{"22007", `pq: invalid input syntax for type date: "` + forged + `"`},
		"bad uuid":        stateError{"22P02", `pq: invalid input syntax for type uuid: "` + forged + `"`},
		"null byte":       stateError{"22021", `pq: invalid byte sequence for encoding "UTF8": 0x00 ` + forged},
		"mysql value":     &dberr.ValueError{Err: errors.New("Error 1292 (22007): Incorrect DATE value: '" + forged + "'")},
		"wrapped by plan": fmt.Errorf("query guard could not plan the query: %w", stateError{"22P02", forged}),
	} {
		t.Run(name, func(t *testing.T) {
			logged.Reset()
			engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{err: err}}}
			rec := engine.get(t, keysetCase{query: cursor})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.JSONEq(t, refusedCursorBody, rec.Body.String())
			require.Contains(t, logged.String(), "items")
			require.NotContains(t, logged.String(), forged)
			require.NotContains(t, logged.String(), cursor[len("?_cursor="):])
		})
	}
}

// "Start again" costs the client its position, so it is said only when the
// cursor's value or shape is known to be the cause. Any other failure answers
// exactly what the same failure answers without a cursor.
func TestCursorIsBlamedOnlyForItsOwnFailures(t *testing.T) {
	t.Parallel()

	cursor := "?_cursor=" + encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}})
	cases := []struct {
		name   string
		err    error
		stale  bool
		blamed bool
	}{
		{"class 22, bad text", stateError{"22P02", "pq: invalid input syntax"}, false, true},
		{"class 22, out of range", stateError{"22003", "pq: out of range"}, false, true},
		{"42804 datatype mismatch", stateError{"42804", "pq: datatype mismatch"}, false, true},
		{"42883 no such operator", stateError{"42883", "pq: operator does not exist"}, false, true},
		{"42846 cannot cast", stateError{"42846", "pq: cannot cast"}, false, true},
		{"42P18 unknown parameter type", stateError{"42P18", "pq: could not determine data type"}, false, true},
		{"42P21 collation mismatch", stateError{"42P21", "pq: collation mismatch"}, false, true},
		{"42P22 unknown collation", stateError{"42P22", "pq: could not determine collation"}, false, true},
		{"invalid position", fmt.Errorf("%w: a value does not fit", keyset.ErrInvalid), false, true},
		{"stale column", errStaleColumn, true, true},
		{"mysql 1267 collations", &dberr.ValueError{Err: errors.New("Error 1267 (HY000): Illegal mix of collations")}, false, true},
		{"mysql 1292 wrapped by plan", fmt.Errorf("query guard could not plan the query: %w", &dberr.ValueError{Err: errors.New("Error 1292 (22007): Incorrect DATE value")}), false, true},

		{"57014 cancelled or timed out", stateError{"57014", "pq: canceling statement due to statement timeout"}, false, false},
		{"55P03 lock timeout", stateError{"55P03", "pq: canceling statement due to lock timeout"}, false, false},
		{"40001 serialization", stateError{"40001", "pq: could not serialize access"}, false, false},
		{"40P01 deadlock", stateError{"40P01", "pq: deadlock detected"}, false, false},
		{"53100 disk full", stateError{"53100", "pq: could not extend file"}, false, false},
		{"53200 out of memory", stateError{"53200", "pq: out of memory"}, false, false},
		{"58030 io error", stateError{"58030", "pq: could not read block"}, false, false},
		{"XX000 internal", stateError{"XX000", "pq: cache lookup failed"}, false, false},
		{"42601 syntax", stateError{"42601", "pq: syntax error"}, false, false},
		{"no state at all", stateError{"", "pq: ?"}, false, false},
		{"mysql 3024 timeout", errors.New("Error 3024 (HY000): maximum statement execution time exceeded"), false, false},
		{"mysql 1317 interrupted", errors.New("Error 1317 (70100): Query execution was interrupted"), false, false},
		{"mysql 1205 lock timeout", errors.New("Error 1205 (HY000): Lock wait timeout exceeded"), false, false},
		{"mysql 1213 deadlock", errors.New("Error 1213 (40001): Deadlock found"), false, false},
		{"sqlite busy", fmt.Errorf("%w (sqlite error 5)", dberr.ErrUnavailable), false, false},
		{"sqlite out of memory, first page falls back", fmt.Errorf("%w (sqlite error 7)", dberr.ErrUnavailable), true, false},
		{"sqlite other", errors.New("sqlite error 9"), false, false},
		{"request deadline", context.DeadlineExceeded, false, false},
		{"unavailable", dberr.ErrUnavailable, false, false},
		{"relation gone", dberr.ErrRelationNotFound, false, false},
		{"denied, key not stale", &dberr.IntegrityError{Kind: dberr.IntegrityPrivilege}, false, false},
		{"too many rows", dberr.ErrTooManyRows, false, false},
		{"request budget", requestbudget.ErrExhausted, false, false},
		{"guard rejection", &queryguard.RejectionError{Rule: queryguard.RuleSeqScan, Reason: "scan"}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			engine := &keysetEngine{table: itemsTable(), stale: tc.stale, answers: []engineAnswer{{err: tc.err}}}
			rec := engine.get(t, keysetCase{query: cursor})
			require.Len(t, engine.sent, 1, "a cursor read is never retried")
			if tc.blamed {
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.JSONEq(t, refusedCursorBody, rec.Body.String())
				return
			}
			plain := httptest.NewRecorder()
			writeReadError(plain, tc.err, "public", "items")
			require.Equal(t, plain.Code, rec.Code)
			require.Equal(t, plain.Body.String(), rec.Body.String())
			require.NotContains(t, rec.Body.String(), "invalid cursor")
		})
	}
}

func TestSkipCursor(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("é", keyset.MaxCursor)
	previous := keyset.Position{value("3")}
	cases := []struct {
		name    string
		query   string
		start   *keyset.Cursor
		last    keyset.Position
		wantRan string
		want    keyset.Cursor
	}{
		{"null key", "", nil, keyset.Position{nil}, "KEYSET LIMIT 4 OFFSET 0", keyset.Cursor{Skip: 3}},
		{"no position", "", nil, nil, "KEYSET LIMIT 4 OFFSET 0", keyset.Cursor{Skip: 3}},
		{"over the length cap", "", nil, keyset.Position{&long}, "KEYSET LIMIT 4 OFFSET 0", keyset.Cursor{Skip: 3}},
		{"no room left to skip from it", "", nil, keyset.Position{value(longestValue(t))}, "KEYSET LIMIT 4 OFFSET 0", keyset.Cursor{Skip: 3}},
		{"null key after a position", "?_page_size=2", &keyset.Cursor{Position: previous}, keyset.Position{nil}, "KEYSET LIMIT 3 OFFSET 0", keyset.Cursor{Position: previous, Skip: 2}},
		{"null key after a skip", "?_page_size=2", &keyset.Cursor{Position: previous, Skip: 5}, keyset.Position{nil}, "KEYSET LIMIT 3 OFFSET 5", keyset.Cursor{Position: previous, Skip: 7}},
		{"a position after a skip", "?_page_size=2", &keyset.Cursor{Skip: 5}, keyset.Position{value("9")}, "KEYSET LIMIT 3 OFFSET 5", keyset.Cursor{Position: keyset.Position{value("9")}}},
		{"null key on page three", "?_page=3&_page_size=2", nil, keyset.Position{nil}, "KEYSET LIMIT 3 OFFSET 4", keyset.Cursor{Skip: 6}},
		{"a position on page three", "?_page=3&_page_size=2", nil, keyset.Position{value("6")}, "KEYSET LIMIT 3 OFFSET 4", keyset.Cursor{Position: keyset.Position{value("6")}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := tc.query
			if tc.start != nil {
				query = withCursor(query, encodeCursor(t, "", *tc.start))
			}
			engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: threeRows, more: true, last: tc.last}}}
			rec := engine.get(t, keysetCase{query: query})
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []string{tc.wantRan}, engine.ran)
			require.Equal(t, tc.want, decodeNext(t, rec, "", 1))
			require.False(t, nextQuery(t, rec).Has("_page"))
		})
	}
}

// Every page asks the same access question: a cursor adds no way around it.
// A skip that would pass the largest one ends the walk without a link.
func TestSkipCursorEndsAtTheLargestSkip(t *testing.T) {
	t.Parallel()

	for skip, linked := range map[int]bool{longestSkip - 2: true, longestSkip - 1: false} {
		cursor := encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}, Skip: skip})
		engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: twoRows, more: true}}}
		rec := engine.get(t, keysetCase{query: "?_page_size=2&_cursor=" + cursor})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, linked, nextQuery(t, rec) != nil)
	}
}

// An adapter may accept a page this package cannot read: the answer stands,
// without a link.
func TestPagingOnlyTheAdapterUnderstands(t *testing.T) {
	t.Parallel()

	engine := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: twoRows}}}
	rec := engine.get(t, keysetCase{query: "?_page_size=two", clause: "LIMIT 2"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"SELECT list FROM items LIMIT 2"}, engine.ran)
	require.Nil(t, nextQuery(t, rec))
}

func TestCursorPagesAskTheSameAccessQuestions(t *testing.T) {
	t.Parallel()

	first := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: twoRows}}}
	first.get(t, keysetCase{query: "?_select=label"})
	cursor := encodeCursor(t, "", keyset.Cursor{Position: keyset.Position{value("3")}})
	later := &keysetEngine{table: itemsTable(), answers: []engineAnswer{{body: twoRows}}}
	later.get(t, keysetCase{query: "?_select=label&_cursor=" + cursor})

	require.Len(t, first.reads, 1)
	require.Len(t, later.reads, 1)
	require.Equal(t, first.reads[0].Fields, later.reads[0].Fields)
	require.Equal(t, first.reads[0].Order, later.reads[0].Order)

	blocked := &keysetEngine{table: itemsTable()}
	rec := blocked.get(t, keysetCase{query: "?_select=label&_cursor=" + cursor, hidden: []string{"label"}})
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Empty(t, blocked.sent)
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, errNoPermittedFields.Error(), body["error"])
}
