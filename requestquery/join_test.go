package requestquery_test

import (
	"net/http"
	"testing"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/requestquery"
	"github.com/stretchr/testify/require"
)

// legacyJoinBuilder implements JoinByRequest and not SchemaJoinBuilder, as an
// adapter outside this repository may. It answers the _join values it was given.
type legacyJoinBuilder struct{ groupByStringBuilder }

func (legacyJoinBuilder) JoinByRequest(r *http.Request) ([]string, error) {
	return r.URL.Query()["_join"], nil
}

type schemaJoinBuilder struct{ legacyJoinBuilder }

func (schemaJoinBuilder) JoinByRequestInSchema(_ *http.Request, schema string) ([]string, error) {
	return []string{"in " + schema}, nil
}

// Whatever the adapter implements, a bare target may never reach SQL as a bare
// name, which the database would resolve through search_path
// (GHSA-69h6-wm35-gwfh).
func TestJoinFromRequest(t *testing.T) {
	t.Parallel()

	const on = ":customers.id:$eq:orders.customer_id"
	for _, tc := range []struct {
		name    string
		builder adapters.RequestQueryBuilder
		schema  string
		query   string
		want    []string
		err     error
	}{
		{"the port receives the schema", schemaJoinBuilder{}, "my-api", "_join=inner:customers" + on, []string{"in my-api"}, nil},
		{"legacy: a bare target is qualified", legacyJoinBuilder{}, "api", "_join=inner:customers" + on,
			[]string{"inner:api.customers" + on}, nil},
		{"legacy: only bare targets change, in order", legacyJoinBuilder{}, "api", "_join=left:other.items" + on + "&_join=inner:customers" + on,
			[]string{"left:other.items" + on, "inner:api.customers" + on}, nil},
		{"legacy: a malformed clause is left for the adapter to reject", legacyJoinBuilder{}, "api", "_join=inner:customers",
			[]string{"inner:customers"}, nil},
		{"legacy: no join", legacyJoinBuilder{}, "my-api", "", nil, nil},
		{"legacy: a qualified target needs no routed schema", legacyJoinBuilder{}, "my-api", "_join=inner:other.customers" + on,
			[]string{"inner:other.customers" + on}, nil},
		{"legacy: a schema _join cannot spell is refused", legacyJoinBuilder{}, "my-api", "_join=inner:customers" + on,
			nil, requestquery.ErrInvalidJoinTarget},
		{"legacy: more than two parts is refused", legacyJoinBuilder{}, "api", "_join=inner:a.b.c" + on, nil, requestquery.ErrInvalidJoinTarget},
		{"port: a bare target without a routed schema is refused", schemaJoinBuilder{}, "", "_join=inner:customers" + on, nil, requestquery.ErrInvalidJoinTarget},
		{"port: more than two parts is refused", schemaJoinBuilder{}, "api", "_join=inner:a.b.c" + on, nil, requestquery.ErrInvalidJoinTarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req, err := http.NewRequest(http.MethodGet, "/?"+tc.query, nil)
			require.NoError(t, err)
			joins, err := requestquery.JoinFromRequest(tc.builder, req, tc.schema)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, joins)
			require.Equal(t, tc.query, req.URL.RawQuery, "the caller's request must not change")
		})
	}
}
