package connection

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/config"
)

// decode reads a DSN the way SQLite does: the text between "file:" and the
// first "?" or "#", percent-decoded.
func decode(t *testing.T, dsn string) (string, url.Values) {
	t.Helper()
	rest, ok := strings.CutPrefix(dsn, "file:")
	require.True(t, ok, dsn)
	require.False(t, strings.HasPrefix(rest, "//"), "no authority part: %s", dsn)
	require.NotContains(t, rest, "#")
	path, query, ok := strings.Cut(rest, "?")
	require.True(t, ok, dsn)
	path, err := url.PathUnescape(path)
	require.NoError(t, err)
	values, err := url.ParseQuery(query)
	require.NoError(t, err)
	return path, values
}

func TestBuildDSN(t *testing.T) {
	t.Parallel()
	paths := map[string]string{
		"plain":              "/data/shop.db",
		"space and fragment": "/data/a#b 1.db",
		"percent":            "/data/100%.db",
		"percent escape":     "/data/a%2Fb%00.db",
		"question mark":      "/data/a?mode=rwc&cache=shared.db",
		"plus and ampersand": "/data/a+b&c=d.db",
		"unicode":            "/data/ação.db",
		"backslash on unix":  `/data/a\b.db`,
		"windows drive":      `C:\Users\Jane Doe\a#b.db`,
		"windows slashes":    "C:/data/100%.db",
		"windows share":      `\\server\share\shop.db`,
	}
	for name, path := range paths {
		for _, readOnly := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				dsn, err := BuildDSN(path, readOnly)
				require.NoError(t, err)
				gotPath, query := decode(t, dsn)
				require.Equal(t, path, gotPath)
				mode := "rw"
				if readOnly {
					mode = "ro"
				}
				require.Equal(t, url.Values{
					"mode":     {mode},
					"_txlock":  {"immediate"},
					"_timefmt": {"rfc3339"},
				}, query)
			})
		}
	}
}

func TestBuildDSN_RefusesUnusablePaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"", "/data/shop.db\x00.txt"} {
		dsn, err := BuildDSN(path, false)
		require.ErrorIs(t, err, config.ErrSQLiteConfig)
		require.Empty(t, dsn)
	}
}
