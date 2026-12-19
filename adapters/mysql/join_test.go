package mysql

import (
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/stretchr/testify/require"
)

// A bare target is read from the routed schema, the one the ACL checks
// (GHSA-69h6-wm35-gwfh).
func TestJoinByRequestInSchema(t *testing.T) {
	t.Parallel()

	const on = ":tags.id:$eq:items.id"
	for _, tc := range []struct {
		name   string
		schema string
		query  string
		want   []string
		err    error
	}{
		{"bare target takes the routed schema", "shop", "_join=inner:tags" + on,
			[]string{" INNER JOIN `shop`.`tags` ON `tags`.`id` = `items`.`id` "}, nil},
		{"qualified target keeps its own schema", "shop", "_join=inner:other.tags" + on,
			[]string{" INNER JOIN `other`.`tags` ON `tags`.`id` = `items`.`id` "}, nil},
		{"routed schema with a hyphen", "my-shop", "_join=left:tags" + on,
			[]string{" LEFT JOIN `my-shop`.`tags` ON `tags`.`id` = `items`.`id` "}, nil},
		{"bare and qualified spellings of one table collide", "shop",
			"_join=inner:tags" + on + "&_join=left:shop.tags" + on, nil, errInvalidJoin},
		{"a dotted target is refused", "shop", "_join=inner:a.b.c" + on, nil, errInvalidIdentifier},
		{"unsafe schema is refused", "shop`.`x", "_join=inner:tags" + on, nil, errInvalidIdentifier},
		{"no join", "shop", "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, _ := withMock(t)
			joins, err := adapters.SchemaJoinBuilder(a).JoinByRequestInSchema(req("/t?"+tc.query), tc.schema)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, joins)
		})
	}
}
