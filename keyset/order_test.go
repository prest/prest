package keyset

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func plainColumns(names ...string) map[string]Column {
	columns := map[string]Column{}
	for _, name := range names {
		columns[name] = Column{Kind: "int8"}
	}
	return columns
}

func numbered(prefix string, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	return names
}

func TestOrder(t *testing.T) {
	t.Parallel()

	items := Table{Key: []string{"id"}, Columns: plainColumns("id", "grp", "name")}
	pair := Table{Key: []string{"b", "a"}, Columns: plainColumns("a", "b", "c")}
	chunked := items
	chunked.Unordered = true
	wide := numbered("c", MaxTerms)
	full := Table{Key: []string{"id"}, Columns: plainColumns(append(wide, "id")...)}

	cases := []struct {
		name  string
		table Table
		raw   string
		want  []Term // nil means the read is not eligible
	}{
		{"no order gives the key", items, "", []Term{{"id", false}}},
		{"a composite key keeps the index order", pair, "", []Term{{"b", false}, {"a", false}}},
		{"the key is appended ascending", items, "-grp", []Term{{"grp", true}, {"id", false}}},
		{"mixed directions", items, "grp,-name", []Term{{"grp", false}, {"name", true}, {"id", false}}},
		{"a key column in the order keeps its place and direction", items, "-id,grp", []Term{{"id", true}, {"grp", false}}},
		{"only the missing key columns are appended", pair, "c,-a", []Term{{"c", false}, {"a", true}, {"b", false}}},
		{"a repeated column keeps its first direction", items, "grp,-grp,grp", []Term{{"grp", false}, {"id", false}}},
		{"a column repeated with the table name", items, "-items.grp,grp", []Term{{"grp", true}, {"id", false}}},
		{"the table prefix", items, "-items.grp,items.id", []Term{{"grp", true}, {"id", false}}},
		{"repeats do not count against the cap", items, strings.Repeat("grp,", 40) + "id", []Term{{"grp", false}, {"id", false}}},
		{"unordered table with an order", chunked, "grp", []Term{{"grp", false}, {"id", false}}},

		{"unordered table without an order", chunked, "", nil},
		{"another table", items, "other.grp", nil},
		{"a schema before the table", items, "public.items.grp", nil},
		{"a path below the column", items, "items.grp.x", nil},
		{"the prefix in another case", items, "Items.grp", nil},
		{"the column in another case", items, "Grp", nil},
		{"an unknown column", items, "missing", nil},
		{"an empty term", items, "grp,", nil},
		{"only a minus", items, "-", nil},
		{"two minus signs", items, "--grp", nil},
		{"a space", items, "grp, id", nil},
		{"no key", Table{Columns: plainColumns("grp")}, "grp", nil},
		{"a key column without a usable type", Table{Key: []string{"id"}, Columns: plainColumns("grp")}, "grp", nil},
		{"the zero table", Table{}, "", nil},
		{"one term over the cap once the key is added", full, strings.Join(wide, ","), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			order, ok := tc.table.Order(tc.raw, "items")
			require.Equal(t, tc.want != nil, ok)
			require.Equal(t, tc.want, order)
		})
	}

	t.Run("exactly the cap", func(t *testing.T) {
		t.Parallel()
		order, ok := full.Order(strings.Join(wide[:MaxTerms-1], ","), "items")
		require.True(t, ok)
		require.Len(t, order, MaxTerms)
	})
	// A dotted column name reads as a path in the request, so only the key may hold one.
	t.Run("a dotted column name", func(t *testing.T) {
		t.Parallel()
		dotted := Table{Key: []string{"a.b"}, Columns: plainColumns("a.b", "c")}
		order, ok := dotted.Order("c", "items")
		require.True(t, ok)
		require.Equal(t, []Term{{"c", false}, {"a.b", false}}, order)
		for _, raw := range []string{"a.b", "items.a.b"} {
			_, ok = dotted.Order(raw, "items")
			require.False(t, ok, raw)
		}
	})
}

func TestOrderLeavesTheTableAlone(t *testing.T) {
	t.Parallel()

	key := append(make([]string, 0, 8), "b", "a")
	table := Table{Key: key, Columns: plainColumns("a", "b", "c")}
	_, ok := table.Order("-c", "items")
	require.True(t, ok)
	require.Equal(t, []string{"b", "a"}, table.Key)
	require.Equal(t, []string{"b", "a", "", ""}, key[:4])
}

func TestPositions(t *testing.T) {
	t.Parallel()

	table := Table{Key: []string{"b", "a"}, Columns: plainColumns("a", "b", "c")}
	order, ok := table.Order("-c", "items")
	require.True(t, ok)
	v := new("1")
	cases := []struct {
		name  string
		table Table
		order []Term
		p     Position
		want  bool
	}{
		{"every value", table, order, Position{v, v, v}, true},
		{"a NULL outside the key", table, order, Position{nil, v, v}, true},
		{"a NULL in the first key column", table, order, Position{v, nil, v}, false},
		{"a NULL in the last key column", table, order, Position{v, v, nil}, false},
		{"no position", table, order, nil, false},
		{"too few values", table, order, Position{v, v}, false},
		{"too many values", table, order, Position{v, v, v, v}, false},
		{"an order without the whole key", table, order[:2], Position{v, v}, false},
		{"no key", Table{}, nil, nil, false},
		{"no key with an order", Table{}, order, Position{v, v, v}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.table.Positions(tc.order, tc.p))
		})
	}
}
