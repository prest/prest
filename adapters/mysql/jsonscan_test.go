package mysql

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// The helper count is always the last column and is dropped by index, so a
// user column with the helper's name stays in the body.
func TestScanJSONRowsDropsHelperByIndex(t *testing.T) {
	t.Parallel()
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })

	mock.ExpectQuery("SELECT").WillReturnRows(
		sqlmock.NewRows([]string{"id", "COUNT(*) OVER ()", "COUNT(*) OVER ()"}).
			AddRow(int64(1), "user value", int64(2)).
			AddRow(int64(2), "other", int64(2)))
	rows, err := raw.Query("SELECT")
	require.NoError(t, err)
	buf, count, err := scanCountedRows(rows, nil, 5, nil)
	require.NoError(t, rows.Close())
	require.NoError(t, err)
	require.Equal(t, 2, count)
	require.Equal(t, `[{"COUNT(*) OVER ()":"user value","id":1},{"COUNT(*) OVER ()":"other","id":2}]`, string(buf))

	// Mapped names replace the column-list aliases by position.
	mock.ExpectQuery("SELECT").WillReturnRows(
		sqlmock.NewRows([]string{"prest_c1", "prest_c2", "COUNT(*) OVER ()"}).
			AddRow(int64(1), int64(7), int64(1)))
	rows, err = raw.Query("SELECT")
	require.NoError(t, err)
	buf, count, err = scanCountedRows(rows, []string{"id", "id"}, 5, nil)
	require.NoError(t, rows.Close())
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, `[{"id":7}]`, string(buf))

	// No rows means count 0 and an empty array.
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"id", "COUNT(*) OVER ()"}))
	rows, err = raw.Query("SELECT")
	require.NoError(t, err)
	buf, count, err = scanCountedRows(rows, nil, 5, nil)
	require.NoError(t, rows.Close())
	require.NoError(t, err)
	require.Equal(t, 0, count)
	require.Equal(t, "[]", string(buf))
	require.NoError(t, mock.ExpectationsWereMet())
}

// A driver that sends more rows than the outer LIMIT allows is treated as an
// overflow, never as a truncated success; malformed shapes are errors.
func TestScanCountedRowsFailsClosed(t *testing.T) {
	t.Parallel()
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })

	// Three rows against max 2, with a count that understates them.
	mock.ExpectQuery("SELECT").WillReturnRows(
		sqlmock.NewRows([]string{"id", "COUNT(*) OVER ()"}).
			AddRow(int64(1), int64(1)).AddRow(int64(2), int64(1)).AddRow(int64(3), int64(1)))
	rows, err := raw.Query("SELECT")
	require.NoError(t, err)
	_, count, err := scanCountedRows(rows, nil, 2, nil)
	require.NoError(t, rows.Close())
	require.NoError(t, err)
	require.Equal(t, 3, count)

	// A count below the rows received is raised to the rows received.
	mock.ExpectQuery("SELECT").WillReturnRows(
		sqlmock.NewRows([]string{"id", "COUNT(*) OVER ()"}).
			AddRow(int64(1), int64(0)).AddRow(int64(2), int64(0)))
	rows, err = raw.Query("SELECT")
	require.NoError(t, err)
	_, count, err = scanCountedRows(rows, nil, 5, nil)
	require.NoError(t, rows.Close())
	require.NoError(t, err)
	require.Equal(t, 2, count)

	// No helper column at all.
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{}))
	rows, err = raw.Query("SELECT")
	require.NoError(t, err)
	_, _, err = scanCountedRows(rows, nil, 5, nil)
	require.NoError(t, rows.Close())
	require.Error(t, err)

	// Mapped names that do not match the columns.
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"a", "COUNT(*) OVER ()"}))
	rows, err = raw.Query("SELECT")
	require.NoError(t, err)
	_, _, err = scanCountedRows(rows, []string{"a", "b"}, 5, nil)
	require.NoError(t, rows.Close())
	require.Error(t, err)

	// A count that does not scan as an integer.
	mock.ExpectQuery("SELECT").WillReturnRows(
		sqlmock.NewRows([]string{"id", "COUNT(*) OVER ()"}).AddRow(int64(1), "x"))
	rows, err = raw.Query("SELECT")
	require.NoError(t, err)
	_, _, err = scanCountedRows(rows, nil, 5, nil)
	require.NoError(t, rows.Close())
	require.Error(t, err)

	// A row error part way.
	mock.ExpectQuery("SELECT").WillReturnRows(
		sqlmock.NewRows([]string{"id", "COUNT(*) OVER ()"}).
			AddRow(int64(1), int64(2)).AddRow(int64(2), int64(2)).RowError(1, errors.New("row boom")))
	rows, err = raw.Query("SELECT")
	require.NoError(t, err)
	_, _, err = scanCountedRows(rows, nil, 5, nil)
	require.NoError(t, rows.Close())
	require.Error(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestNormalizeBytesBinaryKindsAsHex(t *testing.T) {
	t.Parallel()
	raw := []byte{0xde, 0xad, 0xbe, 0xef, 0x00}
	for _, kind := range []string{"BLOB", "BINARY", "VARBINARY", "BIT", "GEOMETRY"} {
		require.Equal(t, `\xdeadbeef00`, normalizeBytes(raw, kind), kind)
	}
}

func TestNormalizeBytesTextKindsStayStrings(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"TEXT", "VARCHAR", "CHAR", ""} {
		require.Equal(t, "héllo", normalizeBytes([]byte("héllo"), kind), kind)
	}
	require.Equal(t, "9.50", normalizeBytes([]byte("9.50"), "DECIMAL"))
	require.Equal(t, json.RawMessage(`{"a":1}`), normalizeBytes([]byte(`{"a":1}`), "JSON"))
}

func TestNormalizeBytesIntegerKindsAsNumber(t *testing.T) {
	t.Parallel()
	got := normalizeBytes([]byte("18446744073709551615"), "UNSIGNED BIGINT")
	require.Equal(t, json.Number("18446744073709551615"), got)
	out, err := json.Marshal(map[string]any{"n": got})
	require.NoError(t, err)
	require.JSONEq(t, `{"n":18446744073709551615}`, string(out))
	require.Equal(t, `{"n":18446744073709551615}`, string(out))

	for _, kind := range []string{"TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT", "UNSIGNED INT"} {
		require.Equal(t, json.Number("-42"), normalizeBytes([]byte("-42"), kind), kind)
	}
	// Non-digit payloads are not trusted as numbers.
	require.Equal(t, "12a", normalizeBytes([]byte("12a"), "INT"))
	require.Equal(t, "-", normalizeBytes([]byte("-"), "INT"))
	require.Equal(t, "", normalizeBytes([]byte(""), "INT"))
}

func TestNormalizeScannedTimeByKind(t *testing.T) {
	t.Parallel()
	whole := time.Date(2024, 3, 5, 14, 7, 9, 0, time.UTC)
	frac := time.Date(2024, 3, 5, 14, 7, 9, 123000000, time.UTC)

	require.Equal(t, "2024-03-05", normalizeScanned(whole, "DATE"))
	require.Equal(t, "2024-03-05T14:07:09", normalizeScanned(whole, "DATETIME"))
	require.Equal(t, "2024-03-05T14:07:09.123", normalizeScanned(frac, "DATETIME"))
	require.Equal(t, "2024-03-05T14:07:09+00:00", normalizeScanned(whole, "TIMESTAMP"))
	require.Equal(t, "2024-03-05T14:07:09.123+00:00", normalizeScanned(frac, "timestamp"))
	require.Equal(t, frac.Format(time.RFC3339Nano), normalizeScanned(frac, ""))

	// TIMESTAMP values are normalized to UTC before formatting.
	est := time.FixedZone("EST", -5*3600)
	require.Equal(t, "2024-03-05T19:07:09+00:00", normalizeScanned(whole.In(est).Add(5*time.Hour), "TIMESTAMP"))
}
