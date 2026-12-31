package timescaledb

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/keyset"
)

type keysetAdapter struct {
	*mockgen.MockAdapter
	*mockgen.MockKeysetReader
}

func (k keysetAdapter) EXPECT() *mockgen.MockKeysetReaderMockRecorder {
	return k.MockKeysetReader.EXPECT()
}

func TestKeysetDelegates(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	inner := keysetAdapter{mockgen.NewMockAdapter(ctrl), mockgen.NewMockKeysetReader(ctrl)}
	a := &Adapter{Adapter: inner}
	ref := keyset.Ref{Database: "db", Schema: "public", Table: "metrics"}
	read := keyset.Read{Ref: ref, Page: "LIMIT 1 OFFSET 0"}
	boom := errors.New("boom")

	inner.EXPECT().KeysetTable(gomock.Any(), ref).Return(keyset.Table{Key: []string{"id"}}, boom)
	inner.EXPECT().KeysetSelect(read).Return(keyset.Statement{SQL: "SELECT 1"}, boom)
	inner.EXPECT().KeysetStale(ref, boom).Return(true)

	table, err := a.KeysetTable(context.Background(), ref)
	require.ErrorIs(t, err, boom)
	require.Equal(t, []string{"id"}, table.Key)
	st, err := a.KeysetSelect(read)
	require.ErrorIs(t, err, boom)
	require.Equal(t, "SELECT 1", st.SQL)
	require.True(t, a.KeysetStale(ref, boom))
}

// A wrapped adapter without the port has no usable key, so its reads keep
// their page links.
func TestKeysetWithoutReader(t *testing.T) {
	t.Parallel()
	a := &Adapter{Adapter: mockgen.NewMockAdapter(gomock.NewController(t))}

	table, err := a.KeysetTable(context.Background(), keyset.Ref{})
	require.NoError(t, err)
	require.Zero(t, table)
	_, err = a.KeysetSelect(keyset.Read{})
	require.ErrorIs(t, err, ErrNoKeysetReader)
	require.False(t, a.KeysetStale(keyset.Ref{}, errors.New("boom")))
}

// Only the TimescaleDB adapter asks for hypertables: the catalog does not
// exist on a plain PostgreSQL server.
func TestKeysetLookupChecksHypertables(t *testing.T) {
	t.Parallel()
	cfg := &config.Prest{PGDatabase: "ts", PGHost: "localhost", PGPort: 5432, PGUser: "u", PGSSLMode: "disable"}
	cases := map[string]struct {
		base func(adapters.Adapter) adapters.Adapter
		new  func(*config.Prest) adapters.Adapter
		want string
	}{
		"timescaledb": {
			base: func(a adapters.Adapter) adapters.Adapter { return a.(*Adapter).Adapter },
			new:  New,
			want: "timescaledb_information.hypertables",
		},
		"postgres": {
			base: func(a adapters.Adapter) adapters.Adapter { return a },
			new:  func(c *config.Prest) adapters.Adapter { return postgres.New(c) },
			want: "c.relkind = 'p' OR false",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			a := tc.new(cfg)
			require.NoError(t, postgres.InjectDBExported(tc.base(a), sqlx.NewDb(db, "sqlmock")))
			t.Cleanup(func() { postgres.Close(tc.base(a)) })
			mock.ExpectQuery(tc.want).WithArgs("public", "metrics").
				WillReturnRows(sqlmock.NewRows([]string{"attname", "kind", "nullable", "readable", "key_order", "unordered"}).
					AddRow("time", "timestamptz", false, true, 1, true))

			table, err := a.(adapters.KeysetReader).KeysetTable(context.Background(), keyset.Ref{Schema: "public", Table: "metrics"})
			require.NoError(t, err)
			require.True(t, table.Unordered)
			require.Equal(t, []string{"time"}, table.Key)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
