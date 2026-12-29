package sqlgen

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A bare target is read from the routed schema, the one the ACL checks
// (GHSA-69h6-wm35-gwfh).
func TestJoinByRequestInSchema(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	const on = ":tags.id:$eq:items.id"
	for _, tc := range []struct {
		name   string
		schema string
		joins  []string
		want   []string
		err    error
	}{
		{"bare target takes the routed schema", "main", []string{"inner:tags" + on},
			[]string{` INNER JOIN "main"."tags" ON "tags"."id" = "items"."id" `}, nil},
		{"qualified target keeps its own schema", "main", []string{"left:other.tags" + on},
			[]string{` LEFT JOIN "other"."tags" ON "tags"."id" = "items"."id" `}, nil},
		{"no schema", "", []string{"right:tags" + on},
			[]string{` RIGHT JOIN "tags" ON "tags"."id" = "items"."id" `}, nil},
		{"full join", "main", []string{"full:tags" + on},
			[]string{` FULL JOIN "main"."tags" ON "tags"."id" = "items"."id" `}, nil},
		{"two joins, another operator", "main", []string{"cross:tags:tags.id:$ne:items.id", "", "inner:brands:brands.id:$lte:items.brand"},
			[]string{` CROSS JOIN "main"."tags" ON "tags"."id" != "items"."id" `, ` INNER JOIN "main"."brands" ON "brands"."id" <= "items"."brand" `}, nil},
		{"like", "main", []string{"inner:tags:tags.n:$nlike:items.p"},
			[]string{` INNER JOIN "main"."tags" ON "tags"."n" NOT LIKE "items"."p" ESCAPE '\' `}, nil},
		{"bare and qualified spellings collide", "main", []string{"inner:tags" + on, "left:main.tags" + on}, nil, errInvalidJoin},
		{"spellings collide in any case", "main", []string{"inner:tags" + on, "left:TAGS" + on}, nil, errInvalidJoin},
		{"a dotted target is refused", "main", []string{"inner:a.b.c" + on}, nil, errInvalidIdentifier},
		{"a dotted target is refused without a schema", "", []string{"inner:a.b.c" + on}, nil, errInvalidIdentifier},
		{"unsafe schema is refused", `main"."x`, []string{"inner:tags" + on}, nil, errInvalidIdentifier},
		{"unknown kind", "main", []string{"side:tags" + on}, nil, errInvalidJoin},
		{"argument count", "main", []string{"inner:tags:tags.id:$eq"}, nil, errJoinArgs},
		{"unqualified operand", "main", []string{"inner:tags:id:$eq:items.id"}, nil, errInvalidJoin},
		// SQLite reads "x IN name" as a subquery on the table called name.
		{"in", "main", []string{"inner:tags:tags.id:$in:items.id"}, nil, errInvalidJoin},
		{"nin", "main", []string{"inner:tags:tags.id:$nin:items.id"}, nil, errInvalidJoin},
		{"any", "main", []string{"inner:tags:tags.id:$any:items.id"}, nil, errInvalidJoin},
		{"value-less", "main", []string{"inner:tags:tags.id:$null:items.id"}, nil, errInvalidJoin},
		{"unsupported", "main", []string{"inner:tags:tags.id:$contains:items.id"}, nil, errUnsupported},
		{"no join", "main", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var pairs []string
			for _, j := range tc.joins {
				pairs = append(pairs, "_join", j)
			}
			got, err := b.JoinByRequestInSchema(request(pairs...), tc.schema)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, got)
			if tc.schema == "" {
				got, err = b.JoinByRequest(request(pairs...))
				require.ErrorIs(t, err, tc.err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}
