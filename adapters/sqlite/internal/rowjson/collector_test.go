package rowjson

import (
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"unsafe"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestCollectorKeepsCallOrder(t *testing.T) {
	t.Parallel()
	c := NewCollector(NoCharge)
	n, err := c.Add(queryRows(t, typedRows("INTEGER", int64(2), int64(1))))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	n, err = c.Add(queryRows(t, typedRows("INTEGER")))
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = c.Add(queryRows(t, typedRows("INTEGER", int64(3))))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	buf, err := c.Bytes()
	require.NoError(t, err)
	require.Equal(t, `[{"v":2},{"v":1},{"v":3}]`, string(buf))
}

func TestCollectorEmpty(t *testing.T) {
	t.Parallel()
	buf, err := NewCollector(NoCharge).Bytes()
	require.NoError(t, err)
	require.Equal(t, `[]`, string(buf))
}

func TestCollectorFailureAddsNothing(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	calls := 0
	c := NewCollector(func(int64) error {
		calls++
		if calls == 4 {
			return refused
		}
		return nil
	})
	_, err := c.Add(queryRows(t, typedRows("INTEGER", int64(1))))
	require.NoError(t, err)

	n, err := c.Add(queryRows(t, typedRows("INTEGER", int64(2), int64(3))))
	require.ErrorIs(t, err, refused)
	require.Zero(t, n)

	n, err = c.Add(queryRows(t, failingAtEnd()))
	require.ErrorIs(t, err, errConstraint)
	require.Zero(t, n)

	buf, err := c.Bytes()
	require.NoError(t, err)
	require.Equal(t, `[{"v":1}]`, string(buf))
}

func record(columns ...string) *sqlmock.Rows {
	names := make([]string, len(columns))
	values := make([]driver.Value, len(columns))
	for i, name := range columns {
		names[i] = strings.Clone(name)
		values[i] = int64(i)
	}
	return sqlmock.NewRows(names).AddRow(values...)
}

func chargesOf(t *testing.T, c *Collector, charges *[]int64, rows *sqlmock.Rows) []int64 {
	t.Helper()
	*charges = nil
	_, err := c.Add(queryRows(t, rows))
	require.NoError(t, err)
	return *charges
}

func TestCollectorChargesHeaderOnce(t *testing.T) {
	t.Parallel()
	var charges []int64
	c := NewCollector(func(n int64) error {
		charges = append(charges, n)
		return nil
	})
	first := chargesOf(t, c, &charges, record("a", "b"))
	require.Len(t, first, 2)
	require.Equal(t, int64(512+2*256), first[0])
	row := first[1]
	for range 20 {
		require.Equal(t, []int64{row}, chargesOf(t, c, &charges, record("a", "b")))
	}

	wider := chargesOf(t, c, &charges, record("a", "b", "c", "d"))
	require.Len(t, wider, 2)
	require.Equal(t, int64(2*256), wider[0])

	require.Equal(t, []int64{row}, chargesOf(t, c, &charges, record("a", "b")))

	renamed := chargesOf(t, c, &charges, record("e", "f"))
	require.Len(t, renamed, 2)
	require.Equal(t, int64(2*256), renamed[0])
}

func TestCollectorSharesColumnNames(t *testing.T) {
	t.Parallel()
	c := NewCollector(NoCharge)
	for range 2 {
		_, err := c.Add(queryRows(t, record("column")))
		require.NoError(t, err)
	}
	var keys []*byte
	for _, row := range c.out {
		for name := range row {
			keys = append(keys, unsafe.StringData(name))
		}
	}
	require.Len(t, keys, 2)
	require.Same(t, keys[0], keys[1])
}

func TestCollectorRefusedHeaderIncreaseAddsNothing(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	refuse := false
	var charges []int64
	c := NewCollector(func(n int64) error {
		if refuse {
			return refused
		}
		charges = append(charges, n)
		return nil
	})
	chargesOf(t, c, &charges, record("a"))

	refuse = true
	n, err := c.Add(queryRows(t, record("a", "b")))
	require.ErrorIs(t, err, refused)
	require.Zero(t, n)

	refuse = false
	require.Equal(t, int64(256), chargesOf(t, c, &charges, record("a", "b"))[0])
	require.Len(t, c.out, 2)
}
