package mysql_test

import (
	"cmp"
	"crypto/sha256"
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

// TestMySQLKeysetBody: a read with hidden cursor columns and a read without them
// answer the same bytes. An empty _count_first only makes a read ineligible.
func TestMySQLKeysetBody(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase

	testCases := []struct {
		description string
		path        string
	}{
		{"* over numbers, datetimes, decimals and NULLs: same bytes", "keyset_items?_order=grp,id"},
		{"column list with a duplicate, without the key: same bytes", "keyset_items?_select=label,label,grp&_order=id"},
		{"TIMESTAMP with microseconds and NULLs: same bytes", "keyset_timestamp?_order=seen_at"},
		{"BINARY(16) key: same bytes", "keyset_binary?_order=id"},
		{"DECIMAL(20,5) key: same bytes", "keyset_decimal?_order=id"},
		{"BIGINT UNSIGNED key: same bytes", "keyset_bigint?_order=id"},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			table, _, _ := strings.Cut(tc.path, "?")
			eligible := base + tc.path + "&_page_size=5"
			// First page of both: a cursor link against a page link, one body.
			a, b := keysetGet(t, eligible), keysetGet(t, eligible+"&_count_first=")
			require.NotEmpty(t, keysetLink(t, a).Get("_cursor"))
			require.Equal(t, "2", keysetLink(t, b).Get("_page"))
			require.Equal(t, string(b.Body), string(a.Body), "first page")
			// Second page by cursor and by number: the same bytes again.
			a = keysetGet(t, base+table+"?"+keysetLink(t, a).Encode())
			b = keysetGet(t, base+table+"?"+keysetLink(t, b).Encode())
			require.Equal(t, string(b.Body), string(a.Body), "second page")
		})
	}
}

// TestMySQLKeysetWalk: following the links returns every matching row once, in
// the requested order, and the body gains no column.
func TestMySQLKeysetWalk(t *testing.T) {
	t.Parallel()
	server := helpers.ServerURL(t)

	byGrp := keysetCompareGrp
	byGrpDesc := func(a, b keysetItem) int { return keysetCompareGrp(b, a) }
	grpThenAmtDesc := func(a, b keysetItem) int { return cmp.Or(keysetCompareGrp(a, b), cmp.Compare(b.amt, a.amt)) }
	createdDesc := func(a, b keysetItem) int { return cmp.Compare(b.created, a.created) }
	// Labels are item-01..item-57, so text order is id order.
	labelDesc := func(a, b keysetItem) int { return cmp.Compare(b.id, a.id) }
	grpIs := func(values ...int) func(keysetItem) bool {
		return func(i keysetItem) bool { return i.grp != nil && slices.Contains(values, *i.grp) }
	}

	testCases := []struct {
		description string
		query       url.Values
		sizes       []int
		ids         []int
		columns     int
	}{
		{"no _order: key order; sizes 1, 7, 19 (last page exactly full) and 57 (one full page, no link)",
			url.Values{}, []int{1, 7, 19, 57}, keysetExpected(nil, nil), 5},
		{"_order=grp: ascending with ties, NULLs first", url.Values{"_order": {"grp"}},
			[]int{1, 7}, keysetExpected(nil, byGrp), 5},
		{"_order=-grp: descending with ties, NULLs last", url.Values{"_order": {"-grp"}},
			[]int{1, 7}, keysetExpected(nil, byGrpDesc), 5},
		{"_order=grp,-amt: mixed directions", url.Values{"_order": {"grp,-amt"}},
			[]int{1, 7}, keysetExpected(nil, grpThenAmtDesc), 5},
		{"_order=-created: descending datetime with ties", url.Values{"_order": {"-created"}},
			[]int{7}, keysetExpected(nil, createdDesc), 5},
		{"_order=label: ascending text column", url.Values{"_order": {"label"}},
			[]int{1, 7}, keysetExpected(nil, nil), 5},
		{"_order=-label: descending text column", url.Values{"_order": {"-label"}},
			[]int{1, 7}, keysetExpected(nil, labelDesc), 5},
		{"filter grp=$eq.2 keeps applying on every page", url.Values{"grp": {"$eq.2"}},
			[]int{1, 7}, keysetExpected(grpIs(2), nil), 5},
		{"_or group with _order=-grp keeps the group on every page",
			url.Values{"_or": {"grp=$eq.1 OR grp=$eq.3"}, "_order": {"-grp"}},
			[]int{7}, keysetExpected(grpIs(1, 3), byGrpDesc), 5},
		{"_select=label without the key: bodies hold label only", url.Values{"_select": {"label"}},
			[]int{7}, keysetExpected(nil, nil), 1},
		{"_select=label with _order=-grp: neither key nor order column enters the body",
			url.Values{"_select": {"label"}, "_order": {"-grp"}}, []int{1, 7}, keysetExpected(nil, byGrpDesc), 1},
	}
	for _, tc := range testCases {
		for _, size := range tc.sizes {
			t.Run(fmt.Sprintf("%s/size %d", tc.description, size), func(t *testing.T) {
				t.Parallel()
				t.Log(tc.description)
				target := server + keysetItems + "?" + tc.query.Encode()

				// One large read of the same query: the walk must equal it.
				large := keysetRaw(t, keysetGet(t, target+"&_page_size=1000"))
				// The walk: ceil(rows/size) pages, all linked by cursor.
				rows, answers := keysetWalk(t, target+"&_page_size="+strconv.Itoa(size))
				require.Equal(t, large, rows)
				require.Len(t, answers, (len(tc.ids)+size-1)/size)
				requireKeysetCursorLinks(t, answers)

				objects := keysetObjects(t, rows)
				require.Len(t, objects, len(tc.ids))
				for i, row := range objects {
					require.Equal(t, fmt.Sprintf("item-%02d", tc.ids[i]), row["label"], "row %d", i)
					require.Len(t, row, tc.columns, "row %d: %v", i, row)
				}
			})
		}
	}
}

// TestMySQLKeysetWalkCompositeKey: keyset_pair's key is (b, a), not column order.
func TestMySQLKeysetWalkCompositeKey(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase + "keyset_pair?"

	testCases := []struct {
		description string
		query       string
		order       func(a1, b1, a2, b2 int) int
	}{
		{"no _order: rows come in key order (b, a)", "",
			func(a1, b1, a2, b2 int) int { return cmp.Or(cmp.Compare(b1, b2), cmp.Compare(a1, a2)) }},
		{"_order=a: ties on a are broken by the key", "_order=a",
			func(a1, b1, a2, b2 int) int { return cmp.Or(cmp.Compare(a1, a2), cmp.Compare(b1, b2)) }},
		{"_order=-b: descending on half of the key", "_order=-b",
			func(a1, b1, a2, b2 int) int { return cmp.Or(cmp.Compare(b2, b1), cmp.Compare(a1, a2)) }},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			// Pages of 3 over 20 rows, followed by cursor to the end.
			rows, answers := keysetWalk(t, base+tc.query+"&_page_size=3")
			requireKeysetCursorLinks(t, answers)
			require.Equal(t, keysetRaw(t, keysetGet(t, base+tc.query+"&_page_size=100")), rows)
			objects := keysetObjects(t, rows)
			require.Len(t, objects, 20)
			require.True(t, slices.IsSortedFunc(objects, func(x, y map[string]any) int {
				return tc.order(int(x["a"].(float64)), int(x["b"].(float64)), int(y["a"].(float64)), int(y["b"].(float64)))
			}), "%v", objects)
		})
	}
}

// TestMySQLKeysetTypes: keys and order columns that a float or a local time
// would blur are walked row by row, in the expected order.
func TestMySQLKeysetTypes(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase

	numbered := func(prefix string, n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = prefix + strconv.Itoa(i+1)
		}
		return out
	}
	reversed := func(in []any) []any {
		out := slices.Clone(in)
		slices.Reverse(out)
		return out
	}
	// The 16 byte keys sort by their bytes: zero, one, then the SHA-256 prefixes.
	binary := []struct{ key, label string }{
		{string(make([]byte, 16)), "bin-zero"},
		{string(append(make([]byte, 15), 1)), "bin-one"},
	}
	for n := 1; n <= 10; n++ {
		sum := sha256.Sum256([]byte(strconv.Itoa(n)))
		binary = append(binary, struct{ key, label string }{string(sum[:16]), fmt.Sprintf("bin-%02d", n)})
	}
	slices.SortFunc(binary, func(a, b struct{ key, label string }) int { return cmp.Compare(a.key, b.key) })
	binaryLabels := make([]any, len(binary))
	for i, b := range binary {
		binaryLabels[i] = b.label
	}
	ids := func(values ...int) []any {
		out := make([]any, len(values))
		for i, v := range values {
			out[i] = float64(v)
		}
		return out
	}

	testCases := []struct {
		description string
		path        string
		column      string
		want        []any
	}{
		{"DECIMAL(20,5) key, neighbours a double cannot tell apart", "keyset_decimal?_order=id", "label", numbered("d", 9)},
		{"DECIMAL(20,5) key descending", "keyset_decimal?_order=-id", "label", reversed(numbered("d", 9))},
		{"BIGINT UNSIGNED key up to 2^64-1", "keyset_bigint?_order=id", "label", numbered("u", 9)},
		{"BIGINT UNSIGNED key descending", "keyset_bigint?_order=-id", "label", reversed(numbered("u", 9))},
		{"TIMESTAMP across the daylight-saving hour, NULLs first, ties by id", "keyset_timestamp?_order=seen_at", "id",
			ids(10, 12, 1, 2, 3, 4, 5, 6, 7, 8, 9, 11)},
		{"TIMESTAMP descending, NULLs last, ties by id", "keyset_timestamp?_order=-seen_at", "id",
			ids(11, 9, 8, 7, 6, 5, 3, 4, 2, 1, 10, 12)},
		{"BINARY(16) key", "keyset_binary?_order=id", "label", binaryLabels},
		{"BINARY(16) key descending", "keyset_binary?_order=-id", "label", reversed(binaryLabels)},
	}
	for _, tc := range testCases {
		for _, size := range []int{1, 4} {
			t.Run(fmt.Sprintf("%s/size %d", tc.description, size), func(t *testing.T) {
				t.Parallel()
				t.Log(tc.description)
				large := keysetRaw(t, keysetGet(t, base+tc.path+"&_page_size=100"))
				// Cursor links only, and the same rows as the large read.
				rows, answers := keysetWalk(t, base+tc.path+"&_page_size="+strconv.Itoa(size))
				requireKeysetCursorLinks(t, answers)
				require.Equal(t, large, rows)
				require.Equal(t, tc.want, keysetColumn(t, rows, tc.column))
			})
		}
	}
}

// TestMySQLKeysetWalkUnderChanges: rows inserted or deleted before the position
// neither repeat nor hide other rows. keyset_mut is written only here.
// serial: it changes a table.
func TestMySQLKeysetWalkUnderChanges(t *testing.T) {
	target := helpers.ServerURL(t) + keysetBase + "keyset_mut"

	remove := func(id int) {
		a := helpers.Fetch(t, http.MethodDelete, target+"?id=$eq."+strconv.Itoa(id), "", nil, nil)
		require.Equal(t, http.StatusOK, a.Status, "delete %d: %s", id, a.Body)
	}
	insert := func(id int, label string) {
		a := helpers.Fetch(t, http.MethodPost, target, "", map[string]any{"id": id, "label": label}, nil)
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, a.Status, "insert %d: %s", id, a.Body)
	}
	restore := func() {
		for _, id := range []int{5, 20, 105} {
			remove(id)
		}
		insert(20, "mut-02")
	}
	restore()
	t.Cleanup(restore)

	ids := func(a helpers.Answer) []int { return helpers.Ints(t, a.Rows(t), "id") }

	// Page 1 of 5 rows: ids 10..50.
	first := keysetGet(t, target+"?_page_size=5")
	require.Equal(t, []int{10, 20, 30, 40, 50}, ids(first))
	// Page 2 by the link: ids 60..100.
	second := keysetGet(t, target+"?"+keysetLink(t, first).Encode())
	require.Equal(t, []int{60, 70, 80, 90, 100}, ids(second))

	// Delete a row already read, insert one before the position and one after.
	remove(20)
	insert(5, "before")
	insert(105, "after")

	// The rest of the walk: an offset would now skip or repeat a row. Expected
	// 105 then 110..200, each once.
	rest, answers := keysetWalk(t, target+"?"+keysetLink(t, second).Encode())
	requireKeysetCursorLinks(t, answers)
	require.Equal(t,
		[]any{105.0, 110.0, 120.0, 130.0, 140.0, 150.0, 160.0, 170.0, 180.0, 190.0, 200.0},
		keysetColumn(t, rest, "id"))
}

// TestMySQLKeysetStaleAfterDDL: a cached key that no longer exists costs one
// retry, never an error, unless the caller sent a cursor.
// serial: it alters keyset_ddl.
func TestMySQLKeysetStaleAfterDDL(t *testing.T) {
	base := helpers.ServerURL(t) + keysetBase
	db := keysetDB(t)
	restore := func() {
		var renamed int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = 'keyset_ddl' AND column_name = 'ident'`).Scan(&renamed))
		if renamed == 1 {
			keysetExec(t, db, "ALTER TABLE keyset_ddl RENAME COLUMN ident TO id")
		}
	}
	restore()
	t.Cleanup(restore)
	first := base + "keyset_ddl?_page_size=5"

	// Read twice so the key is cached: a cursor link over id.
	keysetGet(t, first)
	old := keysetLink(t, keysetGet(t, first))
	require.NotEmpty(t, old.Get("_cursor"))

	keysetExec(t, db, "ALTER TABLE keyset_ddl RENAME COLUMN id TO ident")
	// No cursor: the keyed statement fails and today's SQL answers once.
	// Expected 200, five rows and a page link.
	a := keysetGet(t, first)
	require.Len(t, a.Rows(t), 5)
	require.Equal(t, "2", keysetLink(t, a).Get("_page"))

	// The key is looked up again: a cursor over ident, and the walk is whole.
	rows, answers := keysetWalk(t, first)
	requireKeysetCursorLinks(t, answers)
	require.Len(t, rows, 12)

	// The cursor made before the rename belongs to another order. Expected 400.
	refused := helpers.Fetch(t, http.MethodGet, base+"keyset_ddl?"+old.Encode(), "", nil, nil)
	require.Equal(t, http.StatusBadRequest, refused.Status, "%.300s", refused.Body)
	require.Contains(t, string(refused.Body), keysetRefusal)

	// A cursor whose key column disappears after it was made: the statement
	// fails and is not retried. Expected 400.
	current := keysetLink(t, answers[0])
	restore()
	refused = helpers.Fetch(t, http.MethodGet, base+"keyset_ddl?"+current.Encode(), "", nil, nil)
	require.Equal(t, http.StatusBadRequest, refused.Status, "%.300s", refused.Body)
	require.Contains(t, string(refused.Body), keysetRefusal)
}

// TestMySQLKeysetFallbacks: reads that cannot use a cursor still get a working
// link by page number, and a counted or empty read gets none.
func TestMySQLKeysetFallbacks(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase
	view := helpers.UniqueName(t, "zz_keyset_view")
	db := keysetDB(t)
	keysetExec(t, db, "CREATE VIEW "+view+" AS SELECT id, label FROM keyset_items")
	t.Cleanup(func() { keysetExec(t, db, "DROP VIEW "+view) })

	testCases := []struct {
		description string
		path        string
		size        int
		rows        int
	}{
		{"_join: page links over 12 joined rows",
			"keyset_items?_join=inner:keyset_plain:keyset_items.id:$eq:keyset_plain.id" +
				"&_select=keyset_items.id&_order=keyset_items.id", 5, 12},
		{"_groupby: page links over the 6 groups of grp",
			"keyset_items?_groupby=grp&_select=grp&_order=grp", 4, 6},
		{"_distinct: page links over the 6 values of grp",
			"keyset_items?_distinct=true&_select=grp&_order=grp", 4, 6},
		{"table without a key: page links", "keyset_plain?_order=id", 5, 12},
		{"table with a float key: page links", "keyset_float?_order=id", 5, 12},
		{"view: page links over 57 rows", view + "?_order=id", 10, 57},
	}
	// The subtests run one at a time, before the view is dropped.
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Log(tc.description)
			// The whole answer in one read, then the same rows page by page.
			large := keysetRaw(t, keysetGet(t, base+tc.path+"&_page_size=100"))
			require.Len(t, large, tc.rows)
			rows, answers := keysetWalk(t, base+tc.path+"&_page_size="+strconv.Itoa(tc.size))
			requireKeysetPageLinks(t, answers)
			require.Equal(t, "2", keysetLink(t, answers[0]).Get("_page"))
			require.Equal(t, large, rows)
		})
	}

	t.Run("_count: one row, no further page and no link", func(t *testing.T) {
		// A count of 57 rows asked with a page size of 1.
		a := keysetGet(t, base+"keyset_items?_count=*&_page_size=1")
		require.JSONEq(t, `[{"count": 57}]`, string(a.Body))
		require.Empty(t, a.Header.Values("Link"))
	})

	t.Run("_page_size=0: no link", func(t *testing.T) {
		// An empty page asked on purpose must not point further.
		a := keysetGet(t, base+"keyset_items?_page_size=0")
		require.Empty(t, a.Header.Values("Link"))
	})

	t.Run("unpaged read cut by max_rows links to the last row", func(t *testing.T) {
		// 10001 seeded rows over the default cap of 10000: the header and a
		// link, then one row with neither.
		answers := helpers.WalkLinks(t, helpers.ServerURL(t)+mysqlMaxRowsSeed, "", 3)
		require.Len(t, answers, 2)
		helpers.RequireTruncated(t, answers[0], true, "unpaged cut")
		helpers.RequireTruncated(t, answers[1], false, "the rest")
		require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, answers[0].Rows(t), "id"))
		require.Equal(t, []int{10001}, helpers.Ints(t, answers[1].Rows(t), "id"))
	})
}

// TestMySQLKeysetCatalog: catalog listings with another page link by page.
func TestMySQLKeysetCatalog(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	testCases := []struct {
		description string
		path        string
		size        int
	}{
		{"/databases pages by number", "/databases", 1},
		{"/schemas pages by number", "/schemas", 1},
		{"/tables pages by number", "/tables", 7},
		{"/{database}/{schema} pages by number", "/shop/shop", 7},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			// Follow the listing to its end: page links only, no entry twice.
			rows, answers := keysetWalk(t, base+tc.path+"?_page_size="+strconv.Itoa(tc.size))
			requireKeysetPageLinks(t, answers)
			seen := map[string]bool{}
			for _, row := range rows {
				require.False(t, seen[row], "listed twice: %s", row)
				seen[row] = true
			}
			// Other tests create zz_ tables meanwhile, so those are not compared.
			for _, row := range keysetRaw(t, keysetGet(t, base+tc.path)) {
				if !strings.Contains(row, "zz_") {
					require.True(t, seen[row], "walk missed %s", row)
				}
			}
		})
	}
}

// TestMySQLKeysetRefusals: a cursor that does not belong to the request is a 400
// with the fixed message, and its values never act as SQL.
func TestMySQLKeysetRefusals(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase
	view := helpers.UniqueName(t, "zz_keyset_view")
	db := keysetDB(t)
	keysetExec(t, db, "CREATE VIEW "+view+" AS SELECT id, label FROM keyset_items")
	t.Cleanup(func() { keysetExec(t, db, "DROP VIEW "+view) })

	cursorOf := func(t testing.TB, path string) string {
		cursor := keysetLink(t, keysetGet(t, base+path)).Get("_cursor")
		require.NotEmpty(t, cursor, path)
		return cursor
	}
	plain := cursorOf(t, "keyset_items?_page_size=10")
	ordered := cursorOf(t, "keyset_items?_order=grp&_page_size=10")
	filtered := cursorOf(t, "keyset_items?grp=$eq.2&_page_size=3")
	otherTable := cursorOf(t, "keyset_mut?_page_size=10")
	// The unchanged cursor is accepted, so the refusals below are not vacuous.
	require.Equal(t, helpers.Sequence(11, 20), helpers.Ints(t,
		keysetGet(t, base+"keyset_items?_page_size=10&_cursor="+plain).Rows(t), "id"))

	forged := func(path, value string) string {
		c := keysetDecode(t, cursorOf(t, path))
		c.Values[0] = &value
		return path + "&_cursor=" + keysetEncode(t, c)
	}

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
		{"cursor on a view", view + "?_page_size=1&_cursor=" + plain},
		{"cursor on a table without a key", "keyset_plain?_page_size=5&_cursor=" + plain},
		{"cursor on a table with a float key", "keyset_float?_page_size=5&_cursor=" + plain},
		{"cursor with _groupby", "keyset_items?_groupby=grp&_select=grp&_page_size=2&_cursor=" + plain},
		{"cursor with _count", "keyset_items?_count=*&_cursor=" + plain},
		{"cursor with _distinct", "keyset_items?_distinct=true&_page_size=10&_cursor=" + plain},
		{"cursor with _page_size=0", "keyset_items?_page_size=0&_cursor=" + plain},
		{"SQL text as an integer key value", forged("keyset_items?_page_size=10", "' OR 1=1")},
		{"a word as an integer key value", forged("keyset_items?_page_size=10", "forged-word")},
		{"a key value past BIGINT UNSIGNED", forged("keyset_bigint?_page_size=5", "18446744073709551616")},
		{"an impossible date for a TIMESTAMP order", forged("keyset_timestamp?_order=seen_at&_page_size=5", "forged-date")},
		{"cursor on the /databases listing", "../../databases?_cursor=" + plain},
		{"cursor on the /schemas listing", "../../schemas?_cursor=" + plain},
		{"cursor on the /tables listing", "../../tables?_cursor=" + plain},
		{"cursor on the /{database}/{schema} listing", "../shop?_cursor=" + plain},
	}
	// The subtests run one at a time, before the view is dropped.
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Log(tc.description)
			root, err := url.Parse(base)
			require.NoError(t, err)
			ref, err := url.Parse(tc.path)
			require.NoError(t, err)
			// Expected 400, the fixed message, no link and no echo of a value.
			a := helpers.Fetch(t, http.MethodGet, root.ResolveReference(ref).String(), "", nil, nil)
			require.Equal(t, http.StatusBadRequest, a.Status, "%.300s", a.Body)
			require.Contains(t, string(a.Body), keysetRefusal)
			require.NotContains(t, string(a.Body), "forged-")
			require.NotContains(t, string(a.Body), "18446744073709551616")
			require.Empty(t, a.Header.Values("Link"))
		})
	}

	t.Run("SQL text as a text order value is only a value", func(t *testing.T) {
		// Rows with id < 5 ordered by label. The forged position sorts after
		// every label: bound as a value it returns nothing, spliced into SQL
		// its OR would return rows.
		a := keysetGet(t, base+forged("keyset_items?id=$lt.5&_order=label&_page_size=2", "zzz' OR '1'='1"))
		require.JSONEq(t, `[]`, string(a.Body))
	})
}

// TestMySQLKeysetValueTheDatabaseRefuses: a forged value that passes the type
// check but that MySQL cannot compare with the column is the caller's mistake:
// 400, no driver text and no echo of the value.
func TestMySQLKeysetValueTheDatabaseRefuses(t *testing.T) {
	t.Parallel()
	server := helpers.ServerURL(t)
	db := keysetDB(t)
	table := helpers.UniqueName(t, "zz_keyset_latin1")
	keysetExec(t, db, "CREATE TABLE "+table+" (id INT PRIMARY KEY, label VARCHAR(32) CHARACTER SET latin1 NOT NULL)")
	t.Cleanup(func() { keysetExec(t, db, "DROP TABLE "+table) })
	keysetExec(t, db, "INSERT INTO "+table+" (id, label) VALUES (1, 'a'), (2, 'b'), (3, 'c')")
	first := server + keysetBase + table + "?_order=label&_page_size=1"

	// The real walk works, so the column does get a cursor.
	rows, answers := keysetWalk(t, first)
	requireKeysetCursorLinks(t, answers)
	require.Equal(t, []any{"a", "b", "c"}, keysetColumn(t, rows, "label"))

	// The same cursor with a label latin1 cannot hold. Expected 400 with the
	// fixed message only.
	c := keysetDecode(t, keysetLink(t, answers[0]).Get("_cursor"))
	require.Len(t, c.Values, 2)
	value := "forged-\U0001F600"
	c.Values[0] = &value
	a := helpers.Fetch(t, http.MethodGet, first+"&_cursor="+keysetEncode(t, c), "", nil, nil)
	require.Equal(t, http.StatusBadRequest, a.Status, "%.300s", a.Body)
	require.Contains(t, string(a.Body), keysetRefusal)
	for _, leak := range []string{"forged-", "\U0001F600", "Error 1", "latin1", "collation", "Conversion"} {
		require.NotContains(t, string(a.Body), leak)
	}
	require.Empty(t, a.Header.Values("Link"))
}

// TestMySQLKeysetLongText: MySQL compares only the first max_sort_length bytes
// when it sorts. These labels share 200 characters that take more than that, and
// differ in the last one. The ids run the other way, so a walk that sorts by the
// cut labels returns another order and loses rows.
func TestMySQLKeysetLongText(t *testing.T) {
	t.Parallel()
	db := keysetDB(t)
	table := helpers.UniqueName(t, "zz_keyset_long")
	keysetExec(t, db, "CREATE TABLE "+table+
		" (id INT PRIMARY KEY, label VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci NOT NULL)")
	t.Cleanup(func() { keysetExec(t, db, "DROP TABLE "+table) })
	var ascending, descending []any
	for i, last := range "abcdefgh" {
		ascending = append(ascending, float64(8-i))
		descending = append(descending, float64(i+1))
		_, err := db.Exec("INSERT INTO "+table+" (id, label) VALUES (?, ?)", 8-i, strings.Repeat("\u3300", 200)+string(last))
		require.NoError(t, err)
	}

	for _, tc := range []struct {
		description, order string
		want               []any
	}{
		{"ascending: every row once, ordered by the last character", "label", ascending},
		{"descending: every row once, the other way round", "-label", descending},
	} {
		for _, size := range []string{"1", "3"} {
			t.Run(tc.description+", page size "+size, func(t *testing.T) {
				t.Parallel()
				// Follow the links to the end. Expected: cursor links only.
				rows, answers := keysetWalk(t, helpers.ServerURL(t)+keysetBase+table+
					"?_select=id&_order="+tc.order+"&_page_size="+size)
				requireKeysetCursorLinks(t, answers)
				require.Equal(t, tc.want, keysetColumn(t, rows, "id"))
			})
		}
	}
}

// TestMySQLKeysetAccess: a cursor or link never shows a column the caller may
// not read. prestd-listing-acl reads label and grp of keyset_locked, not its key.
func TestMySQLKeysetAccess(t *testing.T) {
	t.Parallel()
	open := helpers.ServerURL(t)
	restricted := helpers.MySQLListingACLServerURL(t)
	path := keysetBase + "keyset_locked?_page_size=10"

	// The open server reads the key, so its cursor holds key value 10.
	cursor := keysetLink(t, keysetGet(t, open+path)).Get("_cursor")
	require.NotEmpty(t, cursor)
	values := keysetDecode(t, cursor).Values
	require.Len(t, values, 1)
	require.Equal(t, "10", *values[0])
	next := path + "&_cursor=" + cursor

	// The restricted server gets the same path and cursor. Expected 400, the
	// fixed message, no row and no link.
	refused := helpers.Fetch(t, http.MethodGet, restricted+next, "", nil, nil)
	require.Equal(t, http.StatusBadRequest, refused.Status, "%.300s", refused.Body)
	require.Contains(t, string(refused.Body), keysetRefusal)
	require.NotContains(t, string(refused.Body), `"id"`)
	require.NotContains(t, string(refused.Body), "locked-")
	require.Empty(t, refused.Header.Values("Link"))
	// The open server accepts it: the URL itself is good.
	require.Equal(t, helpers.Sequence(11, 20), helpers.Ints(t, keysetGet(t, open+next).Rows(t), "id"))

	for _, query := range []string{"", "&_order=grp", "&_order=-label", "&_select=label"} {
		t.Run("restricted walk "+query+": page links, no key anywhere, 23 labels once", func(t *testing.T) {
			rows, answers := keysetWalk(t, restricted+path+query)
			requireKeysetPageLinks(t, answers)
			require.Len(t, rows, 23)
			labels := map[any]bool{}
			for _, row := range keysetObjects(t, rows) {
				require.NotContains(t, row, "id")
				labels[row["label"]] = true
			}
			require.Len(t, labels, 23)
			for _, a := range answers[:len(answers)-1] {
				q := keysetLink(t, a)
				require.False(t, q.Has("_cursor"), "%v", q)
				require.NotContains(t, q, "id")
				require.NotContains(t, helpers.NextLink(a), "id=")
			}
		})
	}
}

// TestMySQLKeysetRenderersCORS: the link survives every renderer, and a browser
// may read it. The MySQL stack has no cache server.
func TestMySQLKeysetRenderersCORS(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetItems

	for _, renderer := range []string{"xml", "csv"} {
		t.Run("_renderer="+renderer+" keeps the link, and following it works", func(t *testing.T) {
			t.Parallel()
			// Page 1 rendered: a cursor link that keeps the renderer.
			first := keysetGet(t, base+"?_select=label&_page_size=50&_renderer="+renderer)
			q := keysetLink(t, first)
			require.NotEmpty(t, q.Get("_cursor"))
			require.Equal(t, renderer, q.Get("_renderer"))
			require.Contains(t, string(first.Body), "item-50")
			// Page 2 rendered: the last 7 rows and no link.
			second := keysetGet(t, base+"?"+q.Encode())
			require.Contains(t, string(second.Body), "item-57")
			require.NotContains(t, string(second.Body), "item-50")
			require.Empty(t, second.Header.Values("Link"))
		})
	}

	t.Run("a cross-origin caller may read Link", func(t *testing.T) {
		t.Parallel()
		// A linked read sent with an Origin. Expected Link among the exposed headers.
		a := helpers.Fetch(t, http.MethodGet, base+"?_page_size=10", "", nil,
			map[string]string{"Origin": "http://client.example"})
		require.Equal(t, http.StatusOK, a.Status)
		require.NotEmpty(t, helpers.NextLink(a))
		exposed := strings.Split(strings.ReplaceAll(
			strings.Join(a.Header.Values("Access-Control-Expose-Headers"), ","), " ", ""), ",")
		require.True(t, slices.ContainsFunc(exposed, func(h string) bool { return strings.EqualFold(h, "Link") }),
			"%v", exposed)
	})
}
