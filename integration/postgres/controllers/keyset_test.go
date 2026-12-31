package controllers_test

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/integration/helpers"
)

// TestKeysetBodyBytes: an eligible read and an ineligible read of the same rows
// answer the same bytes. An empty _count_first only makes the read ineligible.
func TestKeysetBodyBytes(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		description string
		path        string
	}{
		{"* over a table with a dropped column, an all-NULL column and a column named like the table",
			"keyset_dropped?_order=id"},
		{"column list with a duplicate, in client order",
			"keyset_dropped?_select=note,keyset_dropped,note,id&_order=id"},
		{"only the column named like the table, without the key",
			"keyset_dropped?_select=keyset_dropped&_order=id"},
		{"* over numbers, timestamps and NULLs", "keyset_items?_order=grp,id"},
		{"* over special numerics", "keyset_numeric?_order=id"},
		{"* over special timestamps", "keyset_tstz?_order=id"},
	}
	servers := []struct {
		description string
		url         func(t *testing.T) string
	}{
		{"jsonb_agg on the deployed server", helpers.ServerURL},
		{"json_agg in process", func(t *testing.T) string {
			return keysetServer(t, func(c *config.Prest) { c.JSONAggType = "json_agg" })
		}},
	}
	for _, server := range servers {
		t.Run(server.description, func(t *testing.T) {
			base := server.url(t) + keysetBase
			for _, tc := range testCases {
				t.Run(tc.description, func(t *testing.T) {
					t.Log(tc.description)
					eligible := base + tc.path + "&_page_size=5"
					twin := eligible + "&_count_first="
					a, b := keysetGet(t, eligible), keysetGet(t, twin)
					// Two different code paths: cursor link against page link.
					require.Contains(t, keysetLink(t, a), "_cursor=")
					require.Contains(t, keysetLink(t, b), "_page=2")
					require.Equal(t, string(b.Body), string(a.Body), "first page")
					// Page 2 by cursor and by number: the same bytes again.
					table, _, _ := strings.Cut(tc.path, "?")
					a = keysetGet(t, base+table+keysetLink(t, a))
					b = keysetGet(t, base+table+keysetLink(t, b))
					require.Equal(t, string(b.Body), string(a.Body), "second page")
				})
			}
		})
	}
}

// TestKeysetWideRows: 32 KB out-of-line values walked by an unindexed column
// with ties equal one large read.
func TestKeysetWideRows(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase + "keyset_wide?_order=sort_no"

	// The whole table at once, then pages of 7 by cursor.
	large := keysetRows(t, keysetGet(t, base+"&_page_size=100"))
	rows, answers := keysetWalk(t, base+"&_page_size=7")
	requireLinkKind(t, answers, true)
	require.Equal(t, large, rows)

	type wide struct {
		ID     int    `json:"id"`
		SortNo int    `json:"sort_no"`
		Body   string `json:"body"`
	}
	got := make([]wide, len(rows))
	for i, row := range rows {
		require.NoError(t, json.Unmarshal([]byte(row), &got[i]))
		require.Len(t, got[i].Body, 32768)
		require.Equal(t, (got[i].ID*7)%20, got[i].SortNo)
	}
	require.Len(t, got, 60)
	require.True(t, slices.IsSortedFunc(got, func(x, y wide) int {
		return cmp.Or(cmp.Compare(x.SortNo, y.SortNo), cmp.Compare(x.ID, y.ID))
	}))
}

// TestKeysetOrderedByATextTooLongForACursor: a 32 KB text does not fit in a
// cursor, so the cursor skips by count and the walk still returns every row once.
func TestKeysetOrderedByATextTooLongForACursor(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase + "keyset_wide?_select=id&_order=body"

	// Expected: the rows of one large read, by cursor, with links of a normal size.
	large := keysetRows(t, keysetGet(t, base+"&_page_size=100"))
	require.Len(t, large, 60)
	rows, answers := keysetWalk(t, base+"&_page_size=7")
	requireLinkKind(t, answers, true)
	require.Equal(t, large, rows)
	for _, a := range answers {
		require.Less(t, len(a.Header.Get("Link")), 2048)
	}
}

// TestKeysetTypes: the walk over PostgreSQL types and table kinds equals one
// large read, with the link kind the table allows (AC-2, AC-4, AC-5).
func TestKeysetTypes(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase

	testCases := []struct {
		description string
		path        string
		size        int
		rows        int
		cursor      bool
	}{
		{"uuid key: cursor", "keyset_uuid?_select=id,label", 5, 12, true},
		{"uuid key descending: cursor", "keyset_uuid?_order=-id", 5, 12, true},
		{"timestamptz with infinities, BC, NULLs and ties, ascending", "keyset_tstz?_order=seen_at", 1, 12, true},
		{"timestamptz descending", "keyset_tstz?_order=-seen_at", 1, 12, true},
		{"numeric with NaN, NULLs and values past float precision, ascending", "keyset_numeric?_order=amt", 1, 12, true},
		{"numeric descending", "keyset_numeric?_order=-amt", 1, 12, true},
		{"partitioned table with _order: cursor", "keyset_part?_order=id", 3, 20, true},
		{"partitioned table without _order: page links", "keyset_part?_select=id,label", 7, 20, false},
		{"inheritance parent, id 1 twice: page links", "keyset_parent?_order=id,label", 2, 7, false},
	}
	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			t.Log(tc.description)
			large := keysetRows(t, keysetGet(t, base+tc.path+"&_page_size=100"))
			require.Len(t, large, tc.rows)
			rows, answers := keysetWalk(t, base+tc.path+"&_page_size="+strconv.Itoa(tc.size))
			requireLinkKind(t, answers, tc.cursor)
			if tc.path == "keyset_part?_select=id,label" {
				// Numbered pages of an unordered read: the same set of rows.
				require.ElementsMatch(t, large, rows)
				return
			}
			require.Equal(t, large, rows)
		})
	}
}

// TestKeysetNotValidNulls: PostgreSQL 18 marks the column NOT NULL while old
// rows still hold NULL; a walk ordered by it must still return them.
func TestKeysetNotValidNulls(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + keysetBase + "keyset_notvalid?_select=id,rank&_order="

	var version int
	require.NoError(t, keysetDB(t).QueryRowContext(t.Context(),
		"SELECT current_setting('server_version_num')::int").Scan(&version))
	if version < 180000 {
		t.Skip("NOT VALID not-null constraints need PostgreSQL 18; the seed adds none below it")
	}

	for _, order := range []string{"rank", "-rank"} {
		// One row per page, so a position is taken on every NULL row.
		// Expected ids 3, 6 and 9 among all 9, each once.
		rows, answers := keysetWalk(t, base+order+"&_page_size=1")
		requireLinkKind(t, answers, true)
		require.Len(t, rows, 9)
		require.Equal(t, keysetRows(t, keysetGet(t, base+order+"&_page_size=100")), rows)
		var nulls []int
		seen := map[int]bool{}
		for _, row := range rows {
			var r struct {
				ID   int  `json:"id"`
				Rank *int `json:"rank"`
			}
			require.NoError(t, json.Unmarshal([]byte(row), &r))
			seen[r.ID] = true
			if r.Rank == nil {
				nulls = append(nulls, r.ID)
			}
		}
		require.Len(t, seen, 9)
		require.Equal(t, []int{3, 6, 9}, nulls, order)
	}
}

// TestKeysetViewPageLinks: a view has no key, so it pages by number (AC-5).
// The view is this test's own, named to sort last in the table listing.
func TestKeysetViewPageLinks(t *testing.T) {
	t.Parallel()
	name := helpers.UniqueName(t, "zz_keyset_view")
	db := keysetDB(t)
	_, err := db.Exec("CREATE VIEW public." + pq.QuoteIdentifier(name) + " AS SELECT id, label FROM public.keyset_items")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.Exec("DROP VIEW public." + pq.QuoteIdentifier(name))
		require.NoError(t, err)
	})
	base := helpers.ServerURL(t) + keysetBase + name + "?_order=id"

	// 57 rows in pages of 10: page links only, and the same rows as one read.
	rows, answers := keysetWalk(t, base+"&_page_size=10")
	requireLinkKind(t, answers, false)
	require.Len(t, rows, 57)
	require.Equal(t, keysetRows(t, keysetGet(t, base+"&_page_size=100")), rows)

	// A cursor made on a table is refused on the view. Expected 400.
	_, cursor := splitCursor(t, keysetLink(t,
		keysetGet(t, helpers.ServerURL(t)+keysetBase+"keyset_items?_order=id&_page_size=10")))
	a := helpers.Fetch(t, http.MethodGet, base+"&_page_size=10&_cursor="+cursor, "", nil, nil)
	require.Equal(t, http.StatusBadRequest, a.Status, "%.300s", a.Body)
	require.Contains(t, string(a.Body), "invalid cursor")
}

// renameKeysetKey renames keyset_ddl's key column and restores it afterwards.
// Only tests that run one at a time may use it.
func renameKeysetKey(t *testing.T) (rename, restore func()) {
	t.Helper()
	db := keysetDB(t)
	exec := func(statement string) {
		_, err := db.Exec(statement)
		require.NoError(t, err, statement)
	}
	restore = func() {
		exec(`DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'keyset_ddl' AND column_name = 'ident') THEN
				ALTER TABLE public.keyset_ddl RENAME COLUMN ident TO id;
			END IF;
		END $$`)
	}
	restore()
	t.Cleanup(restore)
	return func() { exec("ALTER TABLE public.keyset_ddl RENAME COLUMN id TO ident") }, restore
}

// requireStaleKeyRecovers runs the scenario on one server: a cached key that no
// longer exists costs one retry, never an error, unless the caller sent a cursor.
func requireStaleKeyRecovers(t *testing.T, server string) {
	t.Helper()
	rename, restore := renameKeysetKey(t)
	base := server + keysetBase
	first := base + "keyset_ddl?_page_size=5"

	// Read twice so the key is cached and current: a cursor link over id.
	keysetGet(t, first)
	old := keysetLink(t, keysetGet(t, first))
	require.Contains(t, old, "_cursor=")

	rename()
	// No cursor: the keyed statement fails, today's SQL answers once.
	// Expected 200, five rows and a page link.
	a := keysetGet(t, first)
	require.Len(t, a.Rows(t), 5)
	require.Contains(t, keysetLink(t, a), "_page=2")

	// The key is looked up again: a cursor over ident, and the walk is whole.
	rows, answers := keysetWalk(t, first)
	requireLinkKind(t, answers, true)
	require.Len(t, rows, 12)

	// The cursor made before the rename belongs to another order. Expected 400.
	refused := helpers.Fetch(t, http.MethodGet, base+"keyset_ddl"+old, "", nil, nil)
	require.Equal(t, http.StatusBadRequest, refused.Status, "%.300s", refused.Body)
	require.Contains(t, string(refused.Body), "invalid cursor")

	// A cursor whose key column disappears after it was made: the statement
	// fails and is not retried. Expected 400.
	current := keysetLink(t, answers[0])
	restore()
	refused = helpers.Fetch(t, http.MethodGet, base+"keyset_ddl"+current, "", nil, nil)
	require.Equal(t, http.StatusBadRequest, refused.Status, "%.300s", refused.Body)
	require.Contains(t, string(refused.Body), "invalid cursor")
}

// TestKeysetStaleAfterDDL: a renamed key is noticed and the read recovers.
// serial: renames the key column of the shared keyset_ddl table.
func TestKeysetStaleAfterDDL(t *testing.T) {
	requireStaleKeyRecovers(t, helpers.ServerURL(t))
}

// TestKeysetStaleWithRequestSettings: with pg.request_settings every statement
// runs in a transaction that the failed one aborts; the retry needs a new one.
// serial: renames the key column of the shared keyset_ddl table.
func TestKeysetStaleWithRequestSettings(t *testing.T) {
	requireStaleKeyRecovers(t, keysetServer(t, func(c *config.Prest) { c.PGRequestSettings = true }))
}

// TestKeysetRequestSettings: a cursor walk works on the deployed
// pg.request_settings server, where each page is its own transaction.
func TestKeysetRequestSettings(t *testing.T) {
	t.Parallel()
	base := helpers.RequestSettingsServerURL(t)
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	table := base + keysetBase + "request_settings_audit"
	note := helpers.UniqueName(t, "keyset")

	t.Cleanup(func() {
		_, err := keysetDB(t).Exec("DELETE FROM public.request_settings_audit WHERE note = $1", note)
		require.NoError(t, err)
	})

	// Five rows of this run's own; the trigger stamps each with the caller.
	for range 5 {
		a := helpers.Fetch(t, http.MethodPost, table, token, map[string]any{"note": note}, nil)
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, a.Status, "%s", a.Body)
	}

	// Pages of 2 by cursor: every row once, stamped with the caller.
	answers := helpers.WalkLinks(t, table+"?note=$eq."+note+"&_page_size=2", token, 5)
	require.Len(t, answers, 3)
	requireLinkKind(t, answers, true)
	var ids []int
	for _, a := range answers {
		for _, row := range a.Rows(t) {
			require.Equal(t, "test@postgres.rest", row["username"])
			ids = append(ids, int(row["id"].(float64)))
		}
	}
	require.Len(t, ids, 5)
	require.True(t, slices.IsSorted(ids))
	require.Len(t, slices.Compact(ids), 5)
}

// TestKeysetGuardFallback: the query guard judges keyed reads as before. A read
// it rejects stays 422 with or without a cursor, and a read it accepts is still
// accepted and can be followed to the end (AC-10, AC-12).
func TestKeysetGuardFallback(t *testing.T) {
	t.Parallel()
	guarded := helpers.QueryGuardServerURL(t)
	open := helpers.ServerURL(t)
	// label has no index, so this read scans the table with or without a key.
	path := keysetBase + "keyset_items?_order=label&_page_size=10"

	// A sequential scan on a table off the allow list. Expected 422 as before:
	// the retry with today's SQL is judged too.
	a := helpers.Fetch(t, http.MethodGet, guarded+path, "", nil, nil)
	require.Equal(t, http.StatusUnprocessableEntity, a.Status, "%.300s", a.Body)

	// The same read with a good cursor from the unguarded server of the same
	// database. Expected 422, not 400: the guard judges the cursor page.
	_, cursor := splitCursor(t, keysetLink(t, keysetGet(t, open+path)))
	a = helpers.Fetch(t, http.MethodGet, guarded+path+"&_cursor="+cursor, "", nil, nil)
	require.Equal(t, http.StatusUnprocessableEntity, a.Status, "%.300s", a.Body)

	// An allow-listed table is accepted as before.
	a = helpers.Fetch(t, http.MethodGet, guarded+keysetBase+"test2?_page_size=1", "", nil, nil)
	require.Equal(t, http.StatusOK, a.Status, "%.300s", a.Body)
}

// The guard can refuse the key-ordered statement and still accept the one pREST
// ran before cursors existed. Such a read must keep answering 200.
func TestKeysetGuardRefusesOnlyTheCursorRead(t *testing.T) {
	t.Parallel()
	// Estimated costs: 0.4 to 0.5 for the first 11 rows in storage order, 1.0 to
	// 2.8 through the primary key index. The limit is between them.
	guarded := keysetCostGuardServer(t, 0.7)
	path := keysetBase + "keyset_items?_page_size=10"

	// Without a guard this read gets a cursor.
	open := keysetGet(t, helpers.ServerURL(t)+path)
	_, cursor := splitCursor(t, keysetLink(t, open))

	// Behind the guard the read runs without the key order. Expected: 200, a full
	// page, and a page link.
	first := keysetGet(t, guarded+path)
	require.Len(t, keysetRows(t, first), 10)
	next := keysetLink(t, first)
	require.Contains(t, next, "_page=2")
	require.NotContains(t, next, "_cursor=")

	// A cursor page has no other statement to fall back to. Expected: the guard's 422.
	a := helpers.Fetch(t, http.MethodGet, guarded+path+"&_cursor="+cursor, "", nil, nil)
	require.Equal(t, http.StatusUnprocessableEntity, a.Status, "%.300s", a.Body)
}
