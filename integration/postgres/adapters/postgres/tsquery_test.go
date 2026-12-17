package postgres_test

import (
	"database/sql"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// preFixTsquerySQL is the SQL shape the :tsquery filter produced before the
// value was bound, for the payload `\') OR 1=1--`. Under
// standard_conforming_strings=off the backslash escapes the quote, so the text
// closes the literal and the rest runs as SQL.
const preFixTsquerySQL = `name @@ to_tsquery('\'') OR 1=1--')`

const tsqueryCountPrefix = `SELECT count(*) FROM "prest-test"."public"."test_jsonb_bug" WHERE `

// tsqueryTx opens a read-only transaction with standard_conforming_strings=off
// and proves the setting took effect, so a pass cannot be vacuous.
func tsqueryTx(t *testing.T, tx *sql.Tx) {
	t.Helper()
	_, err := tx.Exec("SET LOCAL standard_conforming_strings = off")
	require.NoError(t, err)
	var scs string
	require.NoError(t, tx.QueryRow("SHOW standard_conforming_strings").Scan(&scs))
	require.Equal(t, "off", scs)
}

func TestTsqueryStandardConformingStringsOff(t *testing.T) {
	t.Parallel()
	testCfg := setupTestDB(t)

	begin := func(t *testing.T) *sql.Tx {
		t.Helper()
		tx, err := testCfg.Adapter.GetTransaction()
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback() })
		tsqueryTx(t, tx)
		return tx
	}

	// The control proves this session reproduces the advisory bypass: the
	// pre-fix SQL shape matches both goku rows without matching anything.
	t.Run("control: pre-fix SQL shape leaks both rows", func(t *testing.T) {
		tx := begin(t)
		var count int
		require.NoError(t, tx.QueryRow(tsqueryCountPrefix+preFixTsquerySQL).Scan(&count))
		require.Equal(t, 2, count)
	})

	run := func(t *testing.T, query string) (int, error) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "/prest-test/public/test_jsonb_bug?"+query, nil)
		require.NoError(t, err)
		where, values, err := testCfg.Adapter.WhereByRequest(req, 1)
		require.NoError(t, err)
		tx := begin(t)
		var count int
		err = tx.QueryRow(tsqueryCountPrefix+where, values...).Scan(&count)
		return count, err
	}
	filter := func(key, value string) string {
		return url.Values{key: {value}}.Encode()
	}

	// Ordinary tsquery text, with and without a config, keeps matching.
	for _, tc := range []struct{ description, key string }{
		{"plain value matches both goku rows", "name:tsquery"},
		{"value with $english config matches both goku rows", "name$english:tsquery"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			count, err := run(t, filter(tc.key, "goku"))
			require.NoError(t, err)
			require.Equal(t, 2, count)
		})
	}

	// The advisory payloads are now bound text: either to_tsquery parses them
	// and nothing matches, or it rejects them with its own tsquery error.
	for _, payload := range []string{`$eq.\' OR 1=1--`, `$eq.\') OR 1=1--`} {
		t.Run("payload "+payload+" is data, not SQL", func(t *testing.T) {
			count, err := run(t, filter("name:tsquery", payload))
			if err != nil {
				require.Contains(t, err.Error(), "tsquery")
				require.NotContains(t, err.Error(), "syntax error at or near")
				return
			}
			require.Equal(t, 0, count)
		})
	}
}
