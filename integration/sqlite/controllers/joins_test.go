package sqlite_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const joinTest7 = ":test7.id:$eq:items.id"

// items and test7 both have id and name: the join answers one key per name.
func TestSQLiteJoins(t *testing.T) {
	t.Parallel()
	items := helpers.ServerURL(t) + "/shop/main/items"
	for _, kind := range []string{"inner", "left", "right", "full"} {
		got := rows(t, items+"?_join="+kind+":test7"+joinTest7, kind+" join")
		require.Contains(t, column(got, "surname"), "da silva", kind)
		for _, key := range []string{"id", "name", "qty", "surname"} {
			require.Contains(t, got[0], key, kind)
		}
	}
	// Qualified columns pick one side of the equal names; main is the only
	// qualifier a target may carry.
	for _, target := range []string{"test7", "main.test7"} {
		got := rows(t, items+q("_select", "items.name,test7.surname", "items.id", "1", "_join", "inner:"+target+joinTest7), target)
		require.Equal(t, []map[string]any{{"name": "ada", "surname": "da silva"}}, got)
	}
}

func TestSQLiteJoinOutsideDatabaseIs403(t *testing.T) {
	t.Parallel()
	server := helpers.ServerURL(t)
	registry := helpers.RegistryServerURL(t)
	for _, target := range []string{
		server + "/shop/main/items?_join=inner:other.tags:tags.id:$eq:items.id",
		server + "/shop/main/items?_join=inner:shop.test7" + joinTest7,
		server + "/shop/main/items?_join=inner:temp.test7" + joinTest7,
		server + "/shop/main/items?_join=inner:shop.main.test7" + joinTest7,
		registry + "/store/main/items?_join=inner:archive.tags:tags.id:$eq:items.id",
		server + "/shop/main/items?_join=inner:test7" + joinTest7 + "&_join=inner:other.tags:tags.id:$eq:items.id",
	} {
		require.Contains(t, expect(t, http.MethodGet, target, nil, http.StatusForbidden, target), "is not readable")
	}
	// The same refusal holds for writes.
	url := server + "/shop/main/items?name=$eq.nope&_join=inner:other.tags:tags.id:$eq:items.id"
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		require.Contains(t, expect(t, method, url, map[string]any{"name": "x"}, http.StatusForbidden, method), "is not readable")
	}
}

func TestSQLiteJoinFollowsTheRoute(t *testing.T) {
	t.Parallel()
	// test7 is not in the archive file, so a bare target there is not found
	// rather than reaching the store file.
	registry := helpers.RegistryServerURL(t)
	expect(t, http.MethodGet, registry+"/archive/main/tags?_join=left:test7:test7.id:$eq:tags.id", nil, http.StatusNotFound, "bare target on archive")
}

func TestSQLiteGroupByHaving(t *testing.T) {
	t.Parallel()
	table := helpers.ServerURL(t) + "/shop/main/conc"
	run := helpers.UniqueName(t, "group")
	cleanup(t, table, "run", run)
	expect(t, http.MethodPost, helpers.ServerURL(t)+"/batch/shop/main/conc",
		[]map[string]any{{"run": run, "a": "x", "n": 1}, {"run": run, "a": "x", "n": 2}, {"run": run, "a": "y", "n": 10}},
		http.StatusCreated, "seed")
	group := func(having string) []map[string]any {
		groupBy := "a"
		if having != "" {
			groupBy += "->>having:" + having
		}
		return rows(t, table+q("run", run, "_select", "a,sum:n", "_groupby", groupBy, "_order", "a"), having)
	}
	x := map[string]any{"a": "x", "sum": float64(3)}
	y := map[string]any{"a": "y", "sum": float64(10)}
	require.Equal(t, []map[string]any{x, y}, group(""))
	require.Equal(t, []map[string]any{y}, group("sum:n:$gt:5"))
	require.Equal(t, []map[string]any{x}, group("sum:n:$eq:3"))
	require.Equal(t, []map[string]any{x}, group("sum:n:$eq:3.0"))
	// A text value always compares greater than a sum.
	require.Empty(t, group("sum:n:$gt:abc"))
}
