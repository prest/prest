package sqlgen

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQuoteIdent(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for name, want := range map[string]string{
		"id":          `"id"`,
		"main.items":  `"main"."items"`,
		"my-table":    `"my-table"`,
		"2024":        `"2024"`,
		"a--b":        `"a--b"`,
		"caf\u00e9":   "\"caf\u00e9\"",
		"a.b-c.order": `"a"."b-c"."order"`,
	} {
		got, err := QuoteIdent(name)
		require.NoError(t, err, name)
		require.Equal(t, want, got)
		got, err = b.QuoteIdentifier(name)
		require.NoError(t, err, name)
		require.Equal(t, want, got)
	}
	for _, name := range append([]string{"", "a.", "a b", strings.Repeat("a", 64)}, injections...) {
		got, err := QuoteIdent(name)
		require.ErrorIs(t, err, errInvalidIdentifier, name)
		require.Empty(t, got)
	}
	require.Equal(t, "?", b.Placeholder(7))
}

// QuoteIdent takes every name a table may have. A name from the request must also
// be a plain identifier, so each of these passes one and not the other.
func TestQuoteRequestName(t *testing.T) {
	t.Parallel()
	b := testBuilder()

	for _, tc := range []struct{ description, name string }{
		{"hyphen", "my-col"},
		{"comment marker", "a--b"},
		{"digits only", "2024"},
		{"leading digit", "1a"},
		{"letter outside ASCII", "caf\u00e9"},
		{"hyphen after a dot", "items.my-col"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			_, err := QuoteIdent(tc.name)
			require.NoError(t, err)
			got, err := quoteRequestName(tc.name)
			require.ErrorIs(t, err, errInvalidIdentifier)
			require.Empty(t, got)
			require.Empty(t, b.GroupByClause(request("_groupby", tc.name)))
		})
	}

	got, err := quoteRequestName("items.id")
	require.NoError(t, err)
	require.Equal(t, `"items"."id"`, got)
}

// SQLite has no backslash escape, so only the quote is doubled.
func TestQuoteLiteral(t *testing.T) {
	t.Parallel()
	require.Equal(t, `''`, QuoteLiteral(""))
	require.Equal(t, `'it''s'`, QuoteLiteral("it's"))
	require.Equal(t, `'\'' OR 1=1'`, QuoteLiteral(`\' OR 1=1`))
}

func TestTableRef(t *testing.T) {
	t.Parallel()
	require.Equal(t, `"main"."items"`, TableRef("main", "items"))
	require.Equal(t, `"main"."my-items"`, TableRef("main", "my-items"))
	require.Equal(t, `"main".""`, TableRef("main", "a.b"))
	require.Equal(t, `"".""`, TableRef(`x" --`, "sqlite_master\x00"))
}
