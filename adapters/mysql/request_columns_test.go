package mysql

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prest/prest/v2/internal/reqcols"
	"github.com/prest/prest/v2/requestcolumns"
	"github.com/stretchr/testify/require"
)

// TestRequestColumns lists the shared positions, _join ON operands included,
// and the _join targets;
// MySQL has no _korder, so it adds nothing for it.
func TestRequestColumns(t *testing.T) {
	t.Parallel()

	a := New(testCfg()).(*Adapter)
	r := httptest.NewRequest(http.MethodGet, "/shop/shop/items?name=$eq.x&_order=-id"+
		"&_join=inner:tags:items.id:$eq:tags.id", nil)
	got, err := a.RequestColumns(r)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"name", "id", "items.id", "tags.id"}, got.Columns)
	require.Equal(t, []string{"tags"}, got.JoinTables)
	require.Equal(t, []requestcolumns.JoinTarget{{Table: "tags"}}, got.JoinTargets)
}

// TestRequestColumns_GroupByArithmeticArg locks in that a column inside an
// arithmetic function argument is listed for the ACL check
// (GHSA-p3g9-5vc2-f2f9).
func TestRequestColumns_GroupByArithmeticArg(t *testing.T) {
	t.Parallel()

	got, err := New(testCfg()).(*Adapter).RequestColumns(
		httptest.NewRequest(http.MethodGet, "/shop/shop/items?_count=*&_groupby=abs(salary-1)", nil))
	require.NoError(t, err)
	require.Contains(t, got.Columns, "salary")
}

// TestRequestColumns_MatchesBuilders guards against drift between the lister
// and the MySQL SQL builders.
func TestRequestColumns_MatchesBuilders(t *testing.T) {
	t.Parallel()

	a := New(testCfg()).(*Adapter)
	for _, query := range []string{
		"name=$eq.1&items.qty=$gt.1",
		"meta->>k:jsonb=$eq.v",
		"meta->>k:jsonb:1=$eq.v",
		"_or=a=$eq.1 OR b.c=$eq.2",
		"_or=OR a=$eq.1",
		"_count=name,id",
		"_groupby=name,qty",
		"_groupby=name->>having:sum:qty:$gt:1",
		"_groupby=lower(name)",
		"_order=-qty,name",
		"_join=inner:shop.tags:items.id:$like:tags.a&_join=left:v:v.c:$gt:items.d",
	} {
		t.Run(query, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/shop/shop/items?"+strings.ReplaceAll(query, " ", "%20"), nil)
			refs, err := a.RequestColumns(r)
			require.NoError(t, err)
			require.NotEmpty(t, refs.Columns)

			where, _, err := a.WhereByRequest(r, 1)
			require.NoError(t, err)
			count, err := a.CountByRequest(r)
			require.NoError(t, err)
			order, err := a.OrderByRequest(r)
			require.NoError(t, err)
			joins, err := a.JoinByRequest(r)
			require.NoError(t, err)
			sql := strings.Join(append(joins, where, count, a.GroupByClause(r), order), " ")

			for _, col := range refs.Columns {
				quoted, err := quoteIdent(col)
				require.NoError(t, err)
				require.True(t, strings.Contains(sql, quoted) || strings.Contains(sql, "("+col+")"),
					"column %q listed but not in builder SQL %q", col, sql)
			}
		})
	}
}

// TestSplitTopLevelOrGroup_MatchesReqcols: a group this builder sees and the
// ACL check does not is a bypass, so both splitters must agree.
func TestSplitTopLevelOrGroup_MatchesReqcols(t *testing.T) {
	t.Parallel()

	for _, v := range []string{
		"a=$eq.1", "OR a=$eq.1", "or a=$eq.1", "|| a=$eq.1", "||OR a=$eq.1", "|| OR a=$eq.1",
		"OR OR a=$eq.1", "a=$eq.1 OR b=$eq.2", "a=$eq.1 OR", "a=$eq.1||b=$eq.2", "a=$eq.1\tOR\tb=$eq.2",
		"a=$eq.'x OR y' OR b=$eq.2", `a=$eq."p||q"||b=$eq.2`, "a=$eq.'it''s' OR b=$eq.1",
		"a=$eq.'open OR b=$eq.1", "ORa=$eq.1", "", "OR", "OR ",
	} {
		require.ElementsMatch(t, splitTopLevelOrGroup(v), reqcols.SplitTopLevelOrGroup(v), "%q", v)
	}
}
