package controllers_test

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const (
	keysetItemsPath  = "/prest-test/public/keyset_items"
	keysetSecretPath = "/prest-test/public/keyset_secret"
	keysetMaxPages   = 200
	invalidCursor    = "invalid cursor"
	testPassword     = "123456"
)

// sentCursor is the wire form of a cursor, in the order the server writes it.
type sentCursor struct {
	Version     int       `json:"v"`
	Fingerprint string    `json:"f"`
	Values      []*string `json:"k"`
	Skip        int       `json:"s"`
}

func decodeCursor(t testing.TB, raw string) sentCursor {
	t.Helper()
	text, err := base64.RawURLEncoding.DecodeString(raw)
	require.NoError(t, err, "cursor %q", raw)
	var c sentCursor
	require.NoError(t, json.Unmarshal(text, &c), "cursor %s", text)
	return c
}

func encodeCursor(t testing.TB, c sentCursor) string {
	t.Helper()
	text, err := json.Marshal(c)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(text)
}

// linkQuery is the query of the answer's next link; the answer must have one.
func linkQuery(t testing.TB, a helpers.Answer) url.Values {
	t.Helper()
	next := helpers.NextLink(a)
	require.NotEmpty(t, next, "Link %q, body %.300s", a.Header.Values("Link"), a.Body)
	ref, err := url.Parse(next)
	require.NoError(t, err)
	return ref.Query()
}

func rawRows(t testing.TB, a helpers.Answer) []string {
	t.Helper()
	var rows []json.RawMessage
	require.NoError(t, json.Unmarshal(a.Body, &rows), "%.300s", a.Body)
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = string(row)
	}
	return out
}

func get(t testing.TB, target, token string) helpers.Answer {
	t.Helper()
	a := helpers.Fetch(t, http.MethodGet, target, token, nil, nil)
	require.Equal(t, http.StatusOK, a.Status, "%s: %.300s", target, a.Body)
	return a
}

// walkRows follows the next links from first and returns every row, in order.
// No page may be empty.
func walkRows(t testing.TB, first, token string) ([]string, []helpers.Answer) {
	t.Helper()
	answers := helpers.WalkLinks(t, first, token, keysetMaxPages)
	var rows []string
	for i, a := range answers {
		page := rawRows(t, a)
		require.NotEmpty(t, page, "page %d of %s is empty", i+1, first)
		rows = append(rows, page...)
	}
	return rows, answers
}

// requireCursorLinks: every page but the last links by cursor, never by page
// number and never with an offset.
func requireCursorLinks(t testing.TB, answers []helpers.Answer) {
	t.Helper()
	for i, a := range answers[:len(answers)-1] {
		q := linkQuery(t, a)
		require.NotEmpty(t, q.Get("_cursor"), "page %d: %v", i+1, q)
		require.False(t, q.Has("_page"), "page %d: %v", i+1, q)
		require.Zero(t, decodeCursor(t, q.Get("_cursor")).Skip, "page %d uses an offset", i+1)
	}
}

func requirePageLinks(t testing.TB, answers []helpers.Answer) {
	t.Helper()
	require.Greater(t, len(answers), 1, "the read needs more than one page")
	for i, a := range answers[:len(answers)-1] {
		q := linkQuery(t, a)
		require.False(t, q.Has("_cursor"), "page %d: %v", i+1, q)
		require.NotEmpty(t, q.Get("_page"), "page %d: %v", i+1, q)
	}
}

type seedItem struct {
	id      int
	grp     *int
	amt     int
	created int
}

// seedItems mirrors the keyset_items seed, so an expected order does not come
// from the server under test.
func seedItems() []seedItem {
	items := make([]seedItem, 0, 57)
	for n := 1; n <= 57; n++ {
		item := seedItem{id: n, amt: n % 11, created: n % 13}
		if n%7 != 0 {
			g := n % 5
			item.grp = &g
		}
		items = append(items, item)
	}
	return items
}

// compareGrp is PostgreSQL's ascending order: NULL after every value.
func compareGrp(a, b seedItem) int {
	switch {
	case a.grp == nil && b.grp == nil:
		return 0
	case a.grp == nil:
		return 1
	case b.grp == nil:
		return -1
	}
	return cmp.Compare(*a.grp, *b.grp)
}

func expectedIDs(keep func(seedItem) bool, order func(a, b seedItem) int) []int {
	var items []seedItem
	for _, item := range seedItems() {
		if keep == nil || keep(item) {
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b seedItem) int {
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

func rowObjects(t testing.TB, rows []string) []map[string]any {
	t.Helper()
	out := make([]map[string]any, len(rows))
	for i, row := range rows {
		require.NoError(t, json.Unmarshal([]byte(row), &out[i]))
	}
	return out
}
