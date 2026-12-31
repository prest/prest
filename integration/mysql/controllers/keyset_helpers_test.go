package mysql_test

import (
	"cmp"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const (
	keysetBase     = "/shop/shop/"
	keysetItems    = "/shop/shop/keyset_items"
	keysetMaxPages = 200
	keysetRefusal  = "invalid cursor: start again without _cursor"
)

// keysetCursor is the wire form of a cursor, in the order the server writes it.
type keysetCursor struct {
	Version     int       `json:"v"`
	Fingerprint string    `json:"f"`
	Values      []*string `json:"k"`
	Skip        int       `json:"s"`
}

func keysetDecode(t testing.TB, raw string) keysetCursor {
	t.Helper()
	text, err := base64.RawURLEncoding.DecodeString(raw)
	require.NoError(t, err, "cursor %q", raw)
	var c keysetCursor
	require.NoError(t, json.Unmarshal(text, &c), "cursor %s", text)
	return c
}

func keysetEncode(t testing.TB, c keysetCursor) string {
	t.Helper()
	text, err := json.Marshal(c)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(text)
}

// keysetLink is the query of the answer's next link; the answer must have one.
func keysetLink(t testing.TB, a helpers.Answer) url.Values {
	t.Helper()
	next := helpers.NextLink(a)
	require.NotEmpty(t, next, "Link %q, body %.300s", a.Header.Values("Link"), a.Body)
	ref, err := url.Parse(next)
	require.NoError(t, err)
	return ref.Query()
}

func keysetGet(t testing.TB, target string) helpers.Answer {
	t.Helper()
	a := helpers.Fetch(t, http.MethodGet, target, "", nil, nil)
	require.Equal(t, http.StatusOK, a.Status, "%s: %.300s", target, a.Body)
	return a
}

// keysetRaw splits a body into the bytes of each row.
func keysetRaw(t testing.TB, a helpers.Answer) []string {
	t.Helper()
	var rows []json.RawMessage
	require.NoError(t, json.Unmarshal(a.Body, &rows), "%.300s", a.Body)
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = string(row)
	}
	return out
}

// keysetWalk follows the next links from first and returns every row, in
// order. No page may be empty.
func keysetWalk(t testing.TB, first string) ([]string, []helpers.Answer) {
	t.Helper()
	answers := helpers.WalkLinks(t, first, "", keysetMaxPages)
	var rows []string
	for i, a := range answers {
		page := keysetRaw(t, a)
		require.NotEmpty(t, page, "page %d of %s is empty", i+1, first)
		rows = append(rows, page...)
	}
	return rows, answers
}

func keysetObjects(t testing.TB, rows []string) []map[string]any {
	t.Helper()
	out := make([]map[string]any, len(rows))
	for i, row := range rows {
		require.NoError(t, json.Unmarshal([]byte(row), &out[i]))
	}
	return out
}

// keysetColumn collects one column of the rows.
func keysetColumn(t testing.TB, rows []string, name string) []any {
	t.Helper()
	out := make([]any, len(rows))
	for i, row := range keysetObjects(t, rows) {
		out[i] = row[name]
	}
	return out
}

// requireKeysetCursorLinks: every page but the last links by cursor, never by
// page number and never with an offset.
func requireKeysetCursorLinks(t testing.TB, answers []helpers.Answer) {
	t.Helper()
	require.Greater(t, len(answers), 0)
	for i, a := range answers[:len(answers)-1] {
		q := keysetLink(t, a)
		require.NotEmpty(t, q.Get("_cursor"), "page %d: %v", i+1, q)
		require.False(t, q.Has("_page"), "page %d: %v", i+1, q)
		require.Zero(t, keysetDecode(t, q.Get("_cursor")).Skip, "page %d uses an offset", i+1)
	}
}

func requireKeysetPageLinks(t testing.TB, answers []helpers.Answer) {
	t.Helper()
	require.Greater(t, len(answers), 1, "the read needs more than one page")
	for i, a := range answers[:len(answers)-1] {
		q := keysetLink(t, a)
		require.False(t, q.Has("_cursor"), "page %d: %v", i+1, q)
		require.NotEmpty(t, q.Get("_page"), "page %d: %v", i+1, q)
	}
}

type keysetItem struct {
	id, amt, created int
	grp              *int
}

// keysetSeed mirrors the keyset_items seed, so an expected order does not come
// from the server under test.
func keysetSeed() []keysetItem {
	items := make([]keysetItem, 0, 57)
	for n := 1; n <= 57; n++ {
		item := keysetItem{id: n, amt: n % 11, created: n % 13}
		if n%7 != 0 {
			g := n % 5
			item.grp = &g
		}
		items = append(items, item)
	}
	return items
}

// keysetCompareGrp is MySQL's ascending order: NULL before every value.
func keysetCompareGrp(a, b keysetItem) int {
	switch {
	case a.grp == nil && b.grp == nil:
		return 0
	case a.grp == nil:
		return -1
	case b.grp == nil:
		return 1
	}
	return cmp.Compare(*a.grp, *b.grp)
}

// keysetExpected is the ids that keep selects, ordered by order, then by key.
func keysetExpected(keep func(keysetItem) bool, order func(a, b keysetItem) int) []int {
	var items []keysetItem
	for _, item := range keysetSeed() {
		if keep == nil || keep(item) {
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b keysetItem) int {
		if order != nil {
			if c := order(a, b); c != 0 {
				return c
			}
		}
		return cmp.Compare(a.id, b.id)
	})
	ids := make([]int, len(items))
	for i, item := range items {
		ids[i] = item.id
	}
	return ids
}

// keysetDB opens the database of the stack, for tables a test creates or alters.
func keysetDB(t testing.TB) *sql.DB {
	t.Helper()
	host := os.Getenv("PREST_DB_HOST")
	if host == "" {
		t.Skip("database of the stack not configured; run make test-integration-mysql")
	}
	cfg := mysql.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(host, cmp.Or(os.Getenv("PREST_DB_PORT"), "3306"))
	cfg.User = os.Getenv("PREST_DB_USER")
	cfg.Passwd = os.Getenv("PREST_DB_PASS")
	cfg.DBName = os.Getenv("PREST_DB_DATABASE")
	db, err := sql.Open("mysql", cfg.FormatDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func keysetExec(t testing.TB, db *sql.DB, statement string) {
	t.Helper()
	_, err := db.Exec(statement)
	require.NoError(t, err, statement)
}
