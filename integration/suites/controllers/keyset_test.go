package controllers_test

import (
	"cmp"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// TestKeysetWalk: following the links returns every matching row once, in the
// requested order, and the body gains no column (AC-1, AC-2, AC-4).
func TestKeysetWalk(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	byGrp := compareGrp
	byGrpDesc := func(a, b seedItem) int { return compareGrp(b, a) }
	grpThenAmtDesc := func(a, b seedItem) int { return cmp.Or(compareGrp(a, b), cmp.Compare(b.amt, a.amt)) }
	createdDesc := func(a, b seedItem) int { return cmp.Compare(b.created, a.created) }
	grpIs := func(values ...int) func(seedItem) bool {
		return func(i seedItem) bool { return i.grp != nil && slices.Contains(values, *i.grp) }
	}

	testCases := []struct {
		description string
		query       url.Values
		sizes       []int
		ids         []int
		columns     []string
	}{
		{"no _order: key order; sizes 1, 7, 19 (last page exactly full) and 57 (one full page, no link)",
			url.Values{}, []int{1, 7, 19, 57}, expectedIDs(nil, nil), nil},
		{"_order=grp: ascending with ties, NULLs last",
			url.Values{"_order": {"grp"}}, []int{1, 7}, expectedIDs(nil, byGrp), nil},
		{"_order=-grp: descending with ties, NULLs first",
			url.Values{"_order": {"-grp"}}, []int{1, 7}, expectedIDs(nil, byGrpDesc), nil},
		{"_order=grp,-amt: mixed directions",
			url.Values{"_order": {"grp,-amt"}}, []int{1, 7}, expectedIDs(nil, grpThenAmtDesc), nil},
		{"_order=-created: descending timestamp with ties",
			url.Values{"_order": {"-created"}}, []int{7}, expectedIDs(nil, createdDesc), nil},
		{"filter grp=$eq.2 keeps applying on every page",
			url.Values{"grp": {"$eq.2"}}, []int{1, 7}, expectedIDs(grpIs(2), nil), nil},
		{"_or group with _order=-grp keeps the group on every page",
			url.Values{"_or": {"grp=$eq.1 OR grp=$eq.3"}, "_order": {"-grp"}}, []int{7},
			expectedIDs(grpIs(1, 3), byGrpDesc), nil},
		{"_select=label without the key: bodies hold label only",
			url.Values{"_select": {"label"}}, []int{7}, expectedIDs(nil, nil), []string{"label"}},
		{"_select=label with _order=-grp: neither key nor order column enters the body",
			url.Values{"_select": {"label"}, "_order": {"-grp"}}, []int{1, 7},
			expectedIDs(nil, byGrpDesc), []string{"label"}},
	}
	for _, tc := range testCases {
		for _, size := range tc.sizes {
			t.Run(fmt.Sprintf("%s/size %d", tc.description, size), func(t *testing.T) {
				t.Parallel()
				t.Log(tc.description)
				target := base + keysetItemsPath + "?" + tc.query.Encode()

				// One large read of the same query: the walk must equal it.
				large := rawRows(t, get(t, target+"&_page_size=1000", ""))
				// The walk: ceil(rows/size) pages, all linked by cursor.
				rows, answers := walkRows(t, target+"&_page_size="+strconv.Itoa(size), "")
				require.Equal(t, large, rows)
				require.Len(t, answers, (len(tc.ids)+size-1)/size)
				requireCursorLinks(t, answers)

				objects := rowObjects(t, rows)
				require.Len(t, objects, len(tc.ids))
				for i, row := range objects {
					require.Equal(t, fmt.Sprintf("item-%02d", tc.ids[i]), row["label"], "row %d", i)
					if tc.columns == nil {
						require.Len(t, row, 5, "row %d: %v", i, row)
					} else {
						require.Len(t, row, len(tc.columns), "row %d: %v", i, row)
					}
				}
			})
		}
	}
}

// TestKeysetWalkCompositeKey: keyset_pair's key is (b, a), not column order.
func TestKeysetWalkCompositeKey(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + "/prest-test/public/keyset_pair"

	testCases := []struct {
		description string
		query       string
		order       func(a1, b1, a2, b2 int) int
	}{
		{"no _order: rows come in key order (b, a)", "?",
			func(a1, b1, a2, b2 int) int { return cmp.Or(cmp.Compare(b1, b2), cmp.Compare(a1, a2)) }},
		{"_order=a: ties on a are broken by the key", "?_order=a",
			func(a1, b1, a2, b2 int) int { return cmp.Or(cmp.Compare(a1, a2), cmp.Compare(b1, b2)) }},
		{"_order=-b: descending on half of the key", "?_order=-b",
			func(a1, b1, a2, b2 int) int { return cmp.Or(cmp.Compare(b2, b1), cmp.Compare(a1, a2)) }},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			// Pages of 3 over 20 rows, followed by cursor to the end.
			rows, answers := walkRows(t, base+tc.query+"&_page_size=3", "")
			requireCursorLinks(t, answers)
			require.Equal(t, rawRows(t, get(t, base+tc.query+"&_page_size=100", "")), rows)
			objects := rowObjects(t, rows)
			require.Len(t, objects, 20)
			require.True(t, slices.IsSortedFunc(objects, func(x, y map[string]any) int {
				return tc.order(int(x["a"].(float64)), int(x["b"].(float64)), int(y["a"].(float64)), int(y["b"].(float64)))
			}), "%v", objects)
		})
	}
}

// TestKeysetWalkUnderChanges: rows inserted or deleted before the position
// neither repeat nor hide other rows (AC-3). keyset_mut is written only here.
func TestKeysetWalkUnderChanges(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	target := base + "/prest-test/public/keyset_mut"

	remove := func(t testing.TB, id int) {
		a := helpers.Fetch(t, http.MethodDelete, target+"?id=$eq."+strconv.Itoa(id), "", nil, nil)
		require.Equal(t, http.StatusOK, a.Status, "delete %d: %s", id, a.Body)
	}
	insert := func(t testing.TB, id int, label string) {
		a := helpers.Fetch(t, http.MethodPost, target, "", map[string]any{"id": id, "label": label}, nil)
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, a.Status, "insert %d: %s", id, a.Body)
	}
	restore := func() {
		for _, id := range []int{5, 20, 105} {
			remove(t, id)
		}
		insert(t, 20, "mut-02")
	}
	restore()
	t.Cleanup(restore)

	ids := func(a helpers.Answer) []int { return helpers.Ints(t, a.Rows(t), "id") }

	// Page 1 of 5 rows: ids 10..50.
	first := get(t, target+"?_page_size=5", "")
	require.Equal(t, []int{10, 20, 30, 40, 50}, ids(first))
	// Page 2 by the link: ids 60..100.
	second := get(t, target+"?"+linkQuery(t, first).Encode(), "")
	require.Equal(t, []int{60, 70, 80, 90, 100}, ids(second))

	// Delete a row already read, insert one before the position and one after.
	remove(t, 20)
	insert(t, 5, "before")
	insert(t, 105, "after")

	// The rest of the walk: an offset would now skip or repeat a row. Expected
	// 105 then 110..200, each once.
	rest, answers := walkRows(t, target+"?"+linkQuery(t, second).Encode(), "")
	requireCursorLinks(t, answers)
	var got []int
	for _, row := range rowObjects(t, rest) {
		got = append(got, int(row["id"].(float64)))
	}
	require.Equal(t, []int{105, 110, 120, 130, 140, 150, 160, 170, 180, 190, 200}, got)
}

// TestNextLinkFallbacks: reads that cannot use a cursor still get a working
// link by page number (AC-5), and a counted read gets none.
func TestNextLinkFallbacks(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + "/prest-test/"

	testCases := []struct {
		description string
		path        string
		size        int
		rows        int
	}{
		{"_join: page links over 12 joined rows",
			"public/keyset_items?_join=inner:keyset_plain:keyset_items.id:$eq:keyset_plain.id" +
				"&_select=keyset_items.id&_order=keyset_items.id", 5, 12},
		{"_groupby: page links over the 6 groups of grp",
			"public/keyset_items?_groupby=grp&_select=grp&_order=grp", 4, 6},
		{"_distinct: page links over the 6 values of grp",
			"public/keyset_items?_distinct=true&_select=grp&_order=grp", 4, 6},
		{"table without a key: page links",
			"public/keyset_plain?_order=id", 5, 12},
		{"table with a float key: page links",
			"public/keyset_float?_order=id", 5, 12},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			// The whole answer in one read, then the same rows page by page.
			large := rawRows(t, get(t, base+tc.path+"&_page_size=100", ""))
			require.Len(t, large, tc.rows)
			rows, answers := walkRows(t, base+tc.path+"&_page_size="+strconv.Itoa(tc.size), "")
			requirePageLinks(t, answers)
			require.Equal(t, "2", linkQuery(t, answers[0]).Get("_page"))
			require.Equal(t, large, rows)
		})
	}

	t.Run("aggregate: one row, no further page and no link", func(t *testing.T) {
		// The sum of ids 1 to 57 asked with a page size of 1.
		a := get(t, base+"public/keyset_items?_select=sum:id&_page_size=1", "")
		require.JSONEq(t, `[{"sum": 1653}]`, string(a.Body))
		require.Empty(t, a.Header.Values("Link"))
	})

	t.Run("_count: one row, no further page and no link", func(t *testing.T) {
		// A count of 57 rows asked with a page size of 1.
		a := get(t, base+"public/keyset_items?_count=*&_page_size=1", "")
		require.JSONEq(t, `[{"count": 57}]`, string(a.Body))
		require.Empty(t, a.Header.Values("Link"))
	})

	t.Run("_page_size=0: no link", func(t *testing.T) {
		// An empty page asked on purpose must not point further.
		a := get(t, base+"public/keyset_items?_page_size=0", "")
		require.Empty(t, a.Header.Values("Link"))
	})
}

// TestUnpagedCutReadHasNextLink: a read cut by http.max_rows links to the rest
// (AC-1), and keeps the truncation header.
func TestUnpagedCutReadHasNextLink(t *testing.T) {
	t.Parallel()
	base := helpers.BudgetServerURL(t)

	// max_rows=20 over 30 rows, no paging parameters: first 20 rows, the header
	// and a link; the link leads to the other 10 and then ends.
	answers := helpers.WalkLinks(t, base+budgetRowsPath+"?_order=id", "", 3)
	require.Len(t, answers, 2)
	helpers.RequireTruncated(t, answers[0], true, "unpaged cut")
	require.Equal(t, helpers.Sequence(1, 20), helpers.Ints(t, answers[0].Rows(t), "id"))
	require.Equal(t, helpers.Sequence(21, 30), helpers.Ints(t, answers[1].Rows(t), "id"))
}

// TestCatalogNextLink: catalog listings with another page link by page (AC-6).
func TestCatalogNextLink(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	testCases := []struct {
		description string
		path        string
		size        int
	}{
		{"/databases pages by number", "/databases", 1},
		{"/schemas pages by number", "/schemas", 1},
		{"/tables pages by number", "/tables", 25},
		{"/{database}/{schema} pages by number", "/prest-test/public", 25},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			// Follow the listing to its end. Expected page links only, no
			// cursor, and no entry twice.
			rows, answers := walkRows(t, base+tc.path+"?_page_size="+strconv.Itoa(tc.size), "")
			requirePageLinks(t, answers)
			seen := map[string]bool{}
			for _, row := range rows {
				require.False(t, seen[row], "listed twice: %s", row)
				seen[row] = true
			}
			// Other tests may add tables meanwhile, so only the seeded ones
			// are checked against the large read.
			large := rawRows(t, get(t, base+tc.path, ""))
			for _, row := range large {
				if strings.Contains(row, "keyset_") || tc.size == 1 {
					require.True(t, seen[row], "walk missed %s", row)
				}
			}
		})
	}
}

// TestCursorRefusals: a cursor that does not belong to the request is a 400
// with a clear message, and its values never act as SQL (AC-7).
func TestCursorRefusals(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + "/prest-test/public/"

	cursorOf := func(t testing.TB, path string) string {
		return linkQuery(t, get(t, base+path, "")).Get("_cursor")
	}
	plain := cursorOf(t, "keyset_items?_page_size=10")
	ordered := cursorOf(t, "keyset_items?_order=grp&_page_size=10")
	filtered := cursorOf(t, "keyset_items?grp=$eq.2&_page_size=3")
	otherTable := cursorOf(t, "keyset_mut?_page_size=10")
	require.NotEmpty(t, plain)
	require.NotEmpty(t, ordered)
	require.NotEmpty(t, filtered)
	require.NotEmpty(t, otherTable)
	// The unchanged cursor is accepted, so the refusals below are not vacuous.
	require.Equal(t, helpers.Sequence(11, 20),
		helpers.Ints(t, get(t, base+"keyset_items?_page_size=10&_cursor="+plain, "").Rows(t), "id"))

	injected := decodeCursor(t, plain)
	text := "' OR 1=1"
	injected.Values = []*string{&text}

	testCases := []struct {
		description string
		path        string
	}{
		{"truncated base64", "keyset_items?_page_size=10&_cursor=" + plain[:len(plain)-3]},
		{"not base64", "keyset_items?_page_size=10&_cursor=%21%21%21"},
		{"cursor of another table", "keyset_items?_page_size=10&_cursor=" + otherTable},
		{"cursor of an ascending order used descending", "keyset_items?_order=-grp&_page_size=10&_cursor=" + ordered},
		{"cursor without an order used with one", "keyset_items?_order=grp&_page_size=10&_cursor=" + plain},
		{"cursor of an order used without it", "keyset_items?_page_size=10&_cursor=" + ordered},
		{"cursor used with an added filter", "keyset_items?grp=$eq.1&_page_size=10&_cursor=" + plain},
		{"cursor used with another filter value", "keyset_items?grp=$eq.3&_page_size=3&_cursor=" + filtered},
		{"_cursor with _page", "keyset_items?_page=1&_page_size=10&_cursor=" + plain},
		{"two _cursor parameters", "keyset_items?_page_size=10&_cursor=" + plain + "&_cursor=" + plain},
		{"empty _cursor", "keyset_items?_page_size=10&_cursor="},
		{"10 KB cursor", "keyset_items?_page_size=10&_cursor=" + strings.Repeat("A", 10*1024)},
		{"cursor on a view", "../join_api/join_customers?_page_size=1&_cursor=" + plain},
		{"cursor on a table without a key", "keyset_plain?_page_size=5&_cursor=" + plain},
		{"cursor on a table with a float key", "keyset_float?_page_size=5&_cursor=" + plain},
		{"cursor with _groupby", "keyset_items?_groupby=grp&_select=grp&_page_size=2&_cursor=" + plain},
		{"cursor with _count", "keyset_items?_count=*&_cursor=" + plain},
		{"cursor with _distinct", "keyset_items?_distinct=true&_page_size=10&_cursor=" + plain},
		{"cursor with _page_size=0", "keyset_items?_page_size=0&_cursor=" + plain},
		{"SQL text as an integer key value", "keyset_items?_page_size=10&_cursor=" + encodeCursor(t, injected)},
		{"cursor on the /databases listing", "../../databases?_cursor=" + plain},
		{"cursor on the /schemas listing", "../../schemas?_cursor=" + plain},
		{"cursor on the /tables listing", "../../tables?_cursor=" + plain},
		{"cursor on the /{database}/{schema} listing", "../public?_cursor=" + plain},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			root, err := url.Parse(base)
			require.NoError(t, err)
			ref, err := url.Parse(tc.path)
			require.NoError(t, err)
			// Expected 400, the fixed message and no link.
			a := helpers.Fetch(t, http.MethodGet, root.ResolveReference(ref).String(), "", nil, nil)
			require.Equal(t, http.StatusBadRequest, a.Status, "%.300s", a.Body)
			require.Contains(t, string(a.Body), invalidCursor)
			require.Empty(t, a.Header.Values("Link"))
		})
	}

	t.Run("SQL text as a text order value is only a value", func(t *testing.T) {
		// Rows with id < 5 ordered by label. The forged position sorts after
		// every label: bound as a value it returns nothing, spliced into SQL
		// its OR would return rows.
		path := "keyset_items?id=$lt.5&_order=label&_page_size=2"
		c := decodeCursor(t, cursorOf(t, path))
		require.Len(t, c.Values, 2)
		forged := "zzz' OR '1'='1"
		c.Values[0] = &forged
		a := get(t, base+path+"&_cursor="+encodeCursor(t, c), "")
		require.JSONEq(t, `[]`, string(a.Body))
	})
}

// TestCursorAccess: a cursor or link never shows a column the caller may not
// read, and the rules apply on every page (AC-8). Both users are on one server
// and one database, so only the access rules tell them apart.
func TestCursorAccess(t *testing.T) {
	t.Parallel()
	base := helpers.CacheServerURL(t)
	full := helpers.LoginToken(t, base, "test@postgres.rest", testPassword)
	restricted := helpers.LoginToken(t, base, "cache-scope-user-b@postgres.rest", testPassword)
	first := base + keysetSecretPath + "?_page_size=10"

	// The full user reads the key, so gets a cursor holding key value 10.
	a := get(t, first, full)
	cursor := linkQuery(t, a).Get("_cursor")
	require.NotEmpty(t, cursor)
	values := decodeCursor(t, cursor).Values
	require.Len(t, values, 1)
	require.Equal(t, "10", *values[0])
	next := first + "&_cursor=" + cursor

	// The restricted user sends that exact URL. Expected 400 and no key value.
	refused := helpers.Fetch(t, http.MethodGet, next, restricted, nil, nil)
	require.Equal(t, http.StatusBadRequest, refused.Status, "%.300s", refused.Body)
	require.Contains(t, string(refused.Body), invalidCursor)
	require.NotContains(t, string(refused.Body), `"id"`)

	// The full user sends it. Expected rows 11..20: the URL itself is good.
	require.Equal(t, helpers.Sequence(11, 20), helpers.Ints(t, get(t, next, full).Rows(t), "id"))

	// The restricted user walks the table: page links only, no id in any body
	// or link, and all 23 labels once.
	rows, answers := walkRows(t, first, restricted)
	requirePageLinks(t, answers)
	requireNoColumn(t, rows, answers, "id")
	labels := map[any]bool{}
	for _, row := range rowObjects(t, rows) {
		labels[row["label"]] = true
	}
	require.Len(t, rows, 23)
	require.Len(t, labels, 23)

	// The same on the registry-restrict server, whose rule leaves out the key.
	registry := helpers.RegistryRestrictServerURL(t) + "/main/public/keyset_secret?_page_size=10"
	rows, answers = walkRows(t, registry, "")
	requirePageLinks(t, answers)
	requireNoColumn(t, rows, answers, "id")
	require.Len(t, rows, 23)
}

func requireNoColumn(t testing.TB, rows []string, answers []helpers.Answer, column string) {
	t.Helper()
	for _, row := range rowObjects(t, rows) {
		require.NotContains(t, row, column)
		require.Contains(t, row, "label")
	}
	for _, a := range answers[:len(answers)-1] {
		q := linkQuery(t, a)
		require.False(t, q.Has("_cursor"), "%v", q)
		require.NotContains(t, q, column)
	}
}

// TestLinkRenderersCacheCORS: the link survives every renderer and the response
// cache, and a browser may read it (AC-9).
func TestLinkRenderersCacheCORS(t *testing.T) {
	t.Parallel()

	for _, renderer := range []string{"xml", "csv"} {
		t.Run("_renderer="+renderer+" keeps the link, and following it works", func(t *testing.T) {
			t.Parallel()
			base := helpers.ServerURL(t)
			// Page 1 rendered: a cursor link that keeps the renderer.
			first := get(t, base+keysetItemsPath+"?_select=label&_page_size=50&_renderer="+renderer, "")
			q := linkQuery(t, first)
			require.NotEmpty(t, q.Get("_cursor"))
			require.Equal(t, renderer, q.Get("_renderer"))
			require.Contains(t, string(first.Body), "item-50")
			// Page 2 rendered: the last 7 rows and no link.
			second := get(t, base+keysetItemsPath+"?"+q.Encode(), "")
			require.Contains(t, string(second.Body), "item-57")
			require.NotContains(t, string(second.Body), "item-50")
			require.Empty(t, second.Header.Values("Link"))
		})
	}

	t.Run("a cross-origin caller may read Link", func(t *testing.T) {
		t.Parallel()
		base := helpers.ServerURL(t)
		// A linked read sent with an Origin. Expected Link among the exposed headers.
		a := helpers.Fetch(t, http.MethodGet, base+keysetItemsPath+"?_page_size=10", "", nil,
			map[string]string{"Origin": "http://client.example"})
		require.Equal(t, http.StatusOK, a.Status)
		require.NotEmpty(t, helpers.NextLink(a))
		exposed := strings.Split(strings.ReplaceAll(
			strings.Join(a.Header.Values("Access-Control-Expose-Headers"), ","), " ", ""), ",")
		require.True(t, slices.ContainsFunc(exposed, func(h string) bool { return strings.EqualFold(h, "Link") }),
			"%v", exposed)
	})

	t.Run("a cached answer replays the link of the miss", func(t *testing.T) {
		t.Parallel()
		base := helpers.CacheServerURL(t)
		token := helpers.LoginToken(t, base, "test@postgres.rest", testPassword)
		first := base + keysetItemsPath + "?_page_size=10&_run=" + url.QueryEscape(runMarker(t))
		second := ""
		for _, target := range []*string{&first, &second} {
			// Miss, then hit: the same body and the same Link.
			miss := get(t, *target, token)
			require.Empty(t, miss.Header.Get("Cache-Server"), "first request is a miss")
			require.NotEmpty(t, linkQuery(t, miss).Get("_cursor"))
			hit := get(t, *target, token)
			require.Equal(t, "prestd", hit.Header.Get("Cache-Server"), "second request is a hit")
			require.Equal(t, miss.Header.Values("Link"), hit.Header.Values("Link"))
			require.Equal(t, string(miss.Body), string(hit.Body))
			// The second round does the same on the cursor page.
			second = base + keysetItemsPath + "?" + linkQuery(t, hit).Encode()
		}
	})
}
