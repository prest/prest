package timescaledb

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

type hyperRow struct {
	ID    int    `json:"id"`
	TS    string `json:"ts"`
	Label string `json:"label"`
}

// TestTimescaleKeysetWalk: a hypertable has a cursor only with _order, because
// its chunks give no order of their own; an ordinary table keeps its cursor.
func TestTimescaleKeysetWalk(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t) + "/prest-test/public/"

	testCases := []struct {
		description string
		path        string
		rows        int
		cursor      bool
		order       func(a, b hyperRow) int
	}{
		{"hypertable without _order: page links", "keyset_hyper?_select=id,ts,label", 30, false, nil},
		{"hypertable _order=id: ties across chunks broken by (id, ts)", "keyset_hyper?_order=id", 30, true,
			func(a, b hyperRow) int { return cmp.Or(cmp.Compare(a.ID, b.ID), strings.Compare(a.TS, b.TS)) }},
		{"hypertable _order=-ts: newest first across chunks", "keyset_hyper?_order=-ts", 30, true,
			func(a, b hyperRow) int { return strings.Compare(b.TS, a.TS) }},
		{"hypertable _order=id,-ts without the key in _select", "keyset_hyper?_order=id,-ts&_select=label", 30, true, nil},
		{"ordinary table without _order: cursor", "keyset_items?_select=id,label", 57, true,
			func(a, b hyperRow) int { return cmp.Compare(a.ID, b.ID) }},
	}
	for _, tc := range testCases {
		for _, size := range []int{1, 7} {
			t.Run(tc.description+"/size "+strconv.Itoa(size), func(t *testing.T) {
				t.Parallel()
				t.Log(tc.description)
				// One large read, then the walk of the next links.
				large := hyperRows(t, helpers.WalkLinks(t, base+tc.path+"&_page_size=100", "", 1))
				answers := helpers.WalkLinks(t, base+tc.path+"&_page_size="+strconv.Itoa(size), "", 100)
				require.Len(t, answers, (tc.rows+size-1)/size, "the page size is not applied")
				for i, a := range answers[:len(answers)-1] {
					require.Len(t, a.Rows(t), size, "page %d", i+1)
					next := helpers.NextLink(a)
					require.Equal(t, tc.cursor, strings.Contains(next, "_cursor="), "page %d: %s", i+1, next)
					require.Equal(t, !tc.cursor, strings.Contains(next, "_page="), "page %d: %s", i+1, next)
				}
				rows := hyperRows(t, answers)
				require.Len(t, rows, tc.rows)
				if !tc.cursor {
					// An unordered read: the same set of rows.
					require.ElementsMatch(t, large, rows)
					return
				}
				require.Equal(t, large, rows)
				if tc.order != nil {
					require.True(t, slices.IsSortedFunc(large, tc.order), "%v", large)
				}
			})
		}
	}
}

func hyperRows(t *testing.T, answers []helpers.Answer) []hyperRow {
	t.Helper()
	var rows []hyperRow
	for i, a := range answers {
		var page []hyperRow
		require.NoError(t, json.Unmarshal(a.Body, &page), "%.300s", a.Body)
		require.NotEmpty(t, page, "page %d is empty", i+1)
		rows = append(rows, page...)
	}
	return rows
}
