package sqlite_test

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

// TestSQLiteKeysetBody: a read with hidden cursor columns and a read without
// them answer the same bytes. An empty _count_first only makes a read
// ineligible.
func TestSQLiteKeysetBody(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase

	testCases := []struct {
		description string
		path        string
	}{
		{"* over numbers, datetimes, decimals and NULLs: same bytes", "keyset_items?_order=grp,id"},
		{"column list with a duplicate, without the key: same bytes", "keyset_items?_select=label,label,grp&_order=id"},
		{"* over every storage class, blobs included: same bytes", "keyset_mixed?_order=v"},
		{"composite key: same bytes", "keyset_pair?_order=a"},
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

// TestSQLiteKeysetWalk: following the links returns every matching row once, in
// the requested order, and the body gains no column.
func TestSQLiteKeysetWalk(t *testing.T) {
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

// TestSQLiteKeysetWalkCompositeKey: keyset_pair's key is (b, a), not column order.
func TestSQLiteKeysetWalkCompositeKey(t *testing.T) {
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

// TestSQLiteKeysetStorageClasses: a column or key that mixes storage classes, or
// holds NULL, is walked without losing or repeating a row.
func TestSQLiteKeysetStorageClasses(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase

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
		{"mixed classes ascending: NULL, numbers, text, blobs", "keyset_mixed?_order=v", "id",
			ids(1, 15, 7, 2, 5, 3, 4, 6, 16, 8, 11, 12, 9, 10, 13, 14)},
		{"mixed classes descending: blobs, text, numbers, NULL", "keyset_mixed?_order=-v", "id",
			ids(14, 13, 10, 9, 12, 11, 8, 16, 3, 4, 6, 5, 2, 7, 1, 15)},
	}
	for _, tc := range testCases {
		for _, size := range []int{1, 3} {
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

	t.Run("NULL in a text key: a position on it uses skip, then keys", func(t *testing.T) {
		t.Parallel()
		// keyset_textkey's key holds one NULL, which sorts first.
		rows, answers := keysetWalk(t, base+"keyset_textkey?_page_size=1")
		require.Equal(t, []any{"k3", "k1", "k2", "k4", "k5", "k6", "k7", "k8"}, keysetColumn(t, rows, "label"))
		// The NULL row cannot be a position: its link skips one row.
		require.Equal(t, 1, keysetDecode(t, keysetLink(t, answers[0]).Get("_cursor")).Skip)
		// Every later position is a key again.
		requireKeysetCursorLinks(t, answers[1:])
	})

	t.Run("NULL in a text key descending: NULL comes last", func(t *testing.T) {
		t.Parallel()
		// Pages of 3 ordered by the key, NULL at the end.
		rows, answers := keysetWalk(t, base+"keyset_textkey?_order=-id&_page_size=3")
		requireKeysetCursorLinks(t, answers)
		require.Equal(t, []any{"k8", "k7", "k6", "k5", "k4", "k2", "k1", "k3"}, keysetColumn(t, rows, "label"))
	})

	t.Run("COLLATE key: page links", func(t *testing.T) {
		t.Parallel()
		// A NOCASE key gets no cursor; the numbered pages hold every row once.
		rows, answers := keysetWalk(t, base+"keyset_collate?_order=id&_page_size=2")
		requireKeysetPageLinks(t, answers)
		require.Equal(t, []any{"c1", "c2", "c3", "c4", "c5", "c6"}, keysetColumn(t, rows, "label"))
	})
}

// TestSQLiteKeysetLongText: values too long for a cursor still page by cursor.
// The cursor then counts the rows read since the request's own position.
func TestSQLiteKeysetLongText(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase + "keyset_long?_select=id&_order="
	ascending := []any{8.0, 7.0, 6.0, 5.0, 3.0, 2.0, 4.0, 1.0}
	descending := slices.Clone(ascending)
	slices.Reverse(descending)

	for _, tc := range []struct {
		description, order string
		want               []any
	}{
		{"ascending: every row once, long values between short ones", "label", ascending},
		{"descending: every row once, the other way round", "-label", descending},
	} {
		for _, size := range []string{"1", "2", "3"} {
			t.Run(tc.description+", page size "+size, func(t *testing.T) {
				t.Parallel()
				// Follow the links to the end. Expected: every link has a cursor.
				rows, answers := keysetWalk(t, base+tc.order+"&_page_size="+size)
				for i, a := range answers[:len(answers)-1] {
					require.NotEmpty(t, keysetLink(t, a).Get("_cursor"), "page %d", i+1)
				}
				require.Equal(t, tc.want, keysetColumn(t, rows, "id"))
			})
		}
	}

	t.Run("a page that ends on a long value counts its rows", func(t *testing.T) {
		// Rows 8, 7 and 6: 6 is long. Expected: no value, three rows skipped.
		cursor := keysetDecode(t, keysetLink(t, keysetGet(t, base+"label&_page_size=3")).Get("_cursor"))
		require.Empty(t, cursor.Values)
		require.Equal(t, 3, cursor.Skip)
	})
}

// TestSQLiteKeysetWalkUnderChanges: rows inserted or deleted before the position
// neither repeat nor hide other rows. keyset_mut is written only here.
// serial: it changes a table.
func TestSQLiteKeysetWalkUnderChanges(t *testing.T) {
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

// TestSQLiteKeysetFallbacks: reads that cannot use a cursor still get a working
// link by page number, and a counted or empty read gets none.
func TestSQLiteKeysetFallbacks(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase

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
		{"view: page links over the two seeded items", "item_totals?id=$lt.3&_order=id", 1, 2},
	}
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
		answers := helpers.WalkLinks(t, helpers.ServerURL(t)+seedRows, "", 3)
		require.Len(t, answers, 2)
		helpers.RequireTruncated(t, answers[0], true, "unpaged cut")
		helpers.RequireTruncated(t, answers[1], false, "the rest")
		require.Equal(t, helpers.Sequence(1, 10000), helpers.Ints(t, answers[0].Rows(t), "id"))
		require.Equal(t, []int{10001}, helpers.Ints(t, answers[1].Rows(t), "id"))
	})
}

// TestSQLiteKeysetCatalog: catalog listings with another page link by page.
func TestSQLiteKeysetCatalog(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	registry := helpers.RegistryServerURL(t)

	testCases := []struct {
		description string
		url         string
		size        int
	}{
		{"/databases of a two-alias registry pages by number", registry + "/databases", 1},
		{"/tables pages by number", base + "/tables", 7},
		{"/{database}/{schema} pages by number", base + "/shop/main", 7},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			// Follow the listing to its end: page links only, no entry twice.
			rows, answers := keysetWalk(t, tc.url+"?_page_size="+strconv.Itoa(tc.size))
			requireKeysetPageLinks(t, answers)
			seen := map[string]bool{}
			for _, row := range rows {
				require.False(t, seen[row], "listed twice: %s", row)
				seen[row] = true
			}
			// Other tests create zz_ tables meanwhile, so those are not compared.
			for _, row := range keysetRaw(t, keysetGet(t, tc.url)) {
				if !strings.Contains(row, "zz_") {
					require.True(t, seen[row], "walk missed %s", row)
				}
			}
		})
	}

	t.Run("/schemas holds one schema: no further page and no link", func(t *testing.T) {
		// A SQLite file serves only main, so a page of one is the whole listing.
		a := keysetGet(t, base+"/schemas?_page_size=1")
		require.Len(t, a.Rows(t), 1)
		require.Empty(t, a.Header.Values("Link"))
	})
}

// TestSQLiteKeysetRefusals: a cursor that does not belong to the request is a 400
// with the fixed message, and its values never act as SQL.
func TestSQLiteKeysetRefusals(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase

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
		{"cursor on a view", "item_totals?_page_size=1&_cursor=" + plain},
		{"cursor on a table without a key", "keyset_plain?_page_size=5&_cursor=" + plain},
		{"cursor on a table with a float key", "keyset_float?_page_size=5&_cursor=" + plain},
		{"cursor with _groupby", "keyset_items?_groupby=grp&_select=grp&_page_size=2&_cursor=" + plain},
		{"cursor with _count", "keyset_items?_count=*&_cursor=" + plain},
		{"cursor with _distinct", "keyset_items?_distinct=true&_page_size=10&_cursor=" + plain},
		{"cursor with _page_size=0", "keyset_items?_page_size=0&_cursor=" + plain},
		{"SQL text as an integer key value", forged("keyset_items?_page_size=10", "i:' OR 1=1")},
		{"a word as an integer key value", forged("keyset_items?_page_size=10", "i:forged-word")},
		{"a blob value that is not hex", forged("keyset_mixed?_order=v&_page_size=5", "b:forged-blob")},
		{"cursor on the /databases listing", "../../databases?_cursor=" + plain},
		{"cursor on the /schemas listing", "../../schemas?_cursor=" + plain},
		{"cursor on the /tables listing", "../../tables?_cursor=" + plain},
		{"cursor on the /{database}/{schema} listing", "../main?_cursor=" + plain},
	}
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
			require.Empty(t, a.Header.Values("Link"))
		})
	}

	t.Run("SQL text as a text order value is only a value", func(t *testing.T) {
		// Rows with id < 5 ordered by label. The forged position sorts after
		// every label: bound as a value it returns nothing, spliced into SQL
		// its OR would return rows. A leading t: tags a SQLite text value.
		a := keysetGet(t, base+forged("keyset_items?id=$lt.5&_order=label&_page_size=2", "t:zzz' OR '1'='1"))
		require.JSONEq(t, `[]`, string(a.Body))
	})
}

// TestSQLiteKeysetAccess: a link never names a column the caller may not read.
// prestd-acl reads id and name of test7, not surname.
func TestSQLiteKeysetAccess(t *testing.T) {
	t.Parallel()
	base := helpers.SQLiteACLServerURL(t) + keysetBase + "test7?_page_size=1"

	for _, query := range []string{"&_select=id,name", "&_select=name&_order=-name", ""} {
		t.Run("restricted walk "+query+": every row once, no surname in body, link or cursor", func(t *testing.T) {
			// Pages of one row by cursor, compared with one large read.
			large := keysetRaw(t, keysetGet(t, strings.Replace(base, "_page_size=1", "_page_size=100", 1)+query))
			require.GreaterOrEqual(t, len(large), 2)
			rows, answers := keysetWalk(t, base+query)
			requireKeysetCursorLinks(t, answers)
			require.Equal(t, large, rows)
			for _, a := range answers {
				require.NotContains(t, string(a.Body), "surname")
				require.NotContains(t, string(a.Body), "da silva")
				link := helpers.NextLink(a)
				require.NotContains(t, link, "surname")
				if link == "" {
					continue
				}
				for _, value := range keysetDecode(t, keysetLink(t, a).Get("_cursor")).Values {
					require.NotContains(t, *value, "da silva")
				}
			}
		})
	}

	t.Run("ordering by the unreadable column is refused, without a link", func(t *testing.T) {
		// Expected 403: the order alone would tell the caller about surname.
		a := helpers.Fetch(t, http.MethodGet, base+"&_order=surname", "", nil, nil)
		require.Equal(t, http.StatusForbidden, a.Status, "%.300s", a.Body)
		require.Contains(t, string(a.Body), "is not readable on this table")
		require.NotContains(t, string(a.Body), "da silva")
		require.Empty(t, a.Header.Values("Link"))
	})
}

// TestSQLiteKeysetRenderersCORS: the link survives every renderer, and a browser
// may read it. The SQLite stack has no cache server.
func TestSQLiteKeysetRenderersCORS(t *testing.T) {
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
