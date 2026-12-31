package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The pagination scenarios depend on these tables, row counts and NULL rows, so
// the fixture is loaded with the real driver into a temporary file.
func TestShopFixtureLoadsKeysetTables(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shop.db")
	require.NoError(t, create(ctx, path, file{script: "shop.sql"}, open))
	db, err := open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	cases := []struct {
		description string
		query       string
		want        int
	}{
		{"keyset_items has 57 rows", "SELECT COUNT(*) FROM keyset_items", 57},
		{"keyset_items has 8 NULL groups", "SELECT COUNT(*) FROM keyset_items WHERE grp IS NULL", 8},
		{"keyset_pair has 20 rows", "SELECT COUNT(*) FROM keyset_pair", 20},
		{"keyset_pair keys b before a", "SELECT pk FROM pragma_table_info('keyset_pair') WHERE name = 'b'", 1},
		{"keyset_float has 12 rows", "SELECT COUNT(*) FROM keyset_float", 12},
		{"keyset_plain has no key", "SELECT COUNT(*) FROM pragma_table_info('keyset_plain') WHERE pk > 0", 0},
		{"keyset_plain has 12 rows", "SELECT COUNT(*) FROM keyset_plain", 12},
		{"keyset_mut has 20 rows", "SELECT COUNT(*) FROM keyset_mut", 20},
		{"keyset_ddl has 12 rows", "SELECT COUNT(*) FROM keyset_ddl", 12},
		{"keyset_mixed has 16 rows", "SELECT COUNT(*) FROM keyset_mixed", 16},
		{"keyset_mixed holds all five classes", "SELECT COUNT(DISTINCT typeof(v)) FROM keyset_mixed", 5},
		{"keyset_textkey has 8 rows", "SELECT COUNT(*) FROM keyset_textkey", 8},
		{"keyset_textkey has one NULL key", "SELECT COUNT(*) FROM keyset_textkey WHERE id IS NULL", 1},
		{"keyset_collate has 6 rows", "SELECT COUNT(*) FROM keyset_collate", 6},
		{"keyset_long has 4 values of 3001 bytes", "SELECT COUNT(*) FROM keyset_long WHERE length(label) = 3001", 4},
		{"there is no restricted table", "SELECT COUNT(*) FROM sqlite_schema WHERE name = 'keyset_secret'", 0},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			var got int
			require.NoError(t, db.QueryRowContext(ctx, tc.query).Scan(&got))
			require.Equal(t, tc.want, got)
		})
	}
}
