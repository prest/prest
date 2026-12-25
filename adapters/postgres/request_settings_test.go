package postgres

import (
	"context"
	"errors"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	pctx "github.com/prest/prest/v2/context"
)

// testRequestSettings are the settings middlewares.RequestSettings stores for
// a request; applyRequestSettings binds them in name order.
var testRequestSettings = pctx.RequestSettings{
	pctx.RequestMethodSetting:    "POST",
	pctx.RequestPathSetting:      "/db/public/users",
	pctx.RequestHeadersSetting:   `{"x-tenant":"acme"}`,
	pctx.RequestJWTClaimsSetting: `{"sub":"42"}`,
}

var setConfigSQL = regexp.QuoteMeta(`SELECT set_config($1, $2, true), set_config($3, $4, true), ` +
	`set_config($5, $6, true), set_config($7, $8, true)`)

func requestSettingsCtx() context.Context {
	return pctx.WithRequestSettings(context.Background(), testRequestSettings)
}

// expectRequestSettings expects the transaction a statement runs in when the
// request carries settings: BEGIN, then every setting applied local to it.
func expectRequestSettings(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectExec(setConfigSQL).
		WithArgs(
			"request.headers", `{"x-tenant":"acme"}`,
			"request.jwt.claims", `{"sub":"42"}`,
			"request.method", "POST",
			"request.path", "/db/public/users").
		WillReturnResult(sqlmock.NewResult(0, 0))
}

// Every statement entry point the table and _QUERIES routes use runs in a
// transaction that applies the request settings before the statement, and
// commits once its result has been read.
func TestRequestSettings_StatementsRunInTransaction(t *testing.T) {
	t.Parallel()

	insertSQL := `INSERT INTO "db"."public"."users"("name") VALUES($1)`
	tests := []struct {
		name   string
		expect func(mock sqlmock.Sqlmock)
		run    func(a *postgres, ctx context.Context) adapters.Scanner
		want   string
	}{
		{
			name: "QueryCtx",
			expect: func(mock sqlmock.Sqlmock) {
				expectCapped(mock, "SELECT 1", 10000).
					ExpectQuery().
					WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.QueryCtx(ctx, "SELECT 1")
			},
			want: `[1]`,
		},
		{
			name: "QueryCountCtx",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(`SELECT COUNT\(\*\) FROM users`).
					ExpectQuery().
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.QueryCountCtx(ctx, "SELECT COUNT(*) FROM users")
			},
			want: `{"count":3}`,
		},
		{
			name: "InsertCtx",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(`INSERT INTO "db"."public"."users"`).
					ExpectQuery().
					WithArgs("alice").
					WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).AddRow(int64(1), []byte(`{"name":"alice"}`)))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.InsertCtx(ctx, insertSQL, "alice")
			},
			want: `{"name":"alice"}`,
		},
		{
			name: "BatchInsertValuesCtx",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(`INSERT INTO "db"."public"."users"`).
					ExpectQuery().
					WithArgs("a", "b").
					WillReturnRows(sqlmock.NewRows([]string{"n", "j"}).
						AddRow(int64(2), []byte(`{"name":"a"}`)).
						AddRow(int64(2), []byte(`{"name":"b"}`)))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.BatchInsertValuesCtx(ctx, `INSERT INTO "db"."public"."users"("name") VALUES($1),($2)`, "a", "b")
			},
			want: `[{"name":"a"},{"name":"b"}]`,
		},
		{
			name: "BatchInsertCopyCtx",
			expect: func(mock sqlmock.Sqlmock) {
				prep := mock.ExpectPrepare(`COPY "public"."users"`)
				prep.ExpectExec().WithArgs("alice").WillReturnResult(sqlmock.NewResult(0, 1))
				prep.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 0))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.BatchInsertCopyCtx(ctx, "db", "public", "users", []string{"name"}, "alice")
			},
		},
		{
			name: "UpdateCtx",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(`UPDATE "db"."public"."users"`).
					ExpectExec().
					WithArgs("bob", 1).
					WillReturnResult(sqlmock.NewResult(0, 1))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.UpdateCtx(ctx, `UPDATE "db"."public"."users" SET "name"=$1 WHERE "id"=$2`, "bob", 1)
			},
			want: `{"rows_affected":1}`,
		},
		{
			name: "UpdateCtx with RETURNING",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(`UPDATE "db"."public"."users"`).
					ExpectQuery().
					WithArgs("bob", 1).
					WillReturnRows(sqlmock.NewRows([]string{"n", "name"}).AddRow(int64(1), "bob"))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.UpdateCtx(ctx, `UPDATE "db"."public"."users" SET "name"=$1 WHERE "id"=$2 RETURNING "name"`, "bob", 1)
			},
			want: `[{"name":"bob"}]`,
		},
		{
			name: "DeleteCtx",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare(`DELETE FROM "db"."public"."users"`).
					ExpectExec().
					WithArgs(1).
					WillReturnResult(sqlmock.NewResult(0, 1))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.DeleteCtx(ctx, `DELETE FROM "db"."public"."users" WHERE "id"=$1`, 1)
			},
			want: `{"rows_affected":1}`,
		},
		{
			name: "ExecuteScriptsCtx GET",
			expect: func(mock sqlmock.Sqlmock) {
				expectCapped(mock, "SELECT current_setting('request.jwt.claims', true)::json->>'sub' AS sub", 10000).
					ExpectQuery().
					WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[{"sub":"42"}]`)))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.ExecuteScriptsCtx(ctx, "GET", "SELECT current_setting('request.jwt.claims', true)::json->>'sub' AS sub", nil)
			},
			want: `[{"sub":"42"}]`,
		},
		{
			name: "ExecuteScriptsCtx POST",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
				expectWrapRefused(mock, "INSERT INTO audit(note) VALUES($1)")
				mock.ExpectExec(exactSQL(rollbackSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
				bare := mock.ExpectPrepare(`INSERT INTO audit`)
				mock.ExpectExec(exactSQL(savepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
				expectDescribed(mock, "INSERT INTO audit(note) VALUES($1)", nil)
				mock.ExpectExec(exactSQL(releaseSavepointSQL)).WillReturnResult(sqlmock.NewResult(0, 0))
				bare.ExpectExec().
					WithArgs("note").
					WillReturnResult(sqlmock.NewResult(0, 1))
			},
			run: func(a *postgres, ctx context.Context) adapters.Scanner {
				return a.ExecuteScriptsCtx(ctx, "POST", "INSERT INTO audit(note) VALUES($1)", []interface{}{"note"})
			},
			want: `{"rows_affected":1}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			adapter, mock := withSQLMock(t)
			expectRequestSettings(mock)
			tt.expect(mock)
			mock.ExpectCommit()

			sc := tt.run(adapter, requestSettingsCtx())
			require.NoError(t, sc.Err())
			if tt.want != "" {
				require.JSONEq(t, tt.want, string(sc.Bytes()))
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// Without settings in the context the statement runs on the pool directly,
// as it did before pg.request_settings: no transaction, no set_config.
func TestRequestSettings_NoneRunsWithoutTransaction(t *testing.T) {
	t.Parallel()

	for name, ctx := range map[string]context.Context{
		"no settings":    context.Background(),
		"empty settings": pctx.WithRequestSettings(context.Background(), pctx.RequestSettings{}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			adapter, mock := withSQLMock(t)
			expectCapped(mock, "SELECT 1", 10000).
				ExpectQuery().
				WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))

			sc := adapter.QueryCtx(ctx, "SELECT 1")
			require.NoError(t, sc.Err())
			require.Equal(t, "[1]", string(sc.Bytes()))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A failure anywhere in the transaction is the request's error, and the
// transaction is rolled back rather than committed.
func TestRequestSettings_Failures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		expect  func(mock sqlmock.Sqlmock)
		wantErr string
	}{
		{
			name: "begin fails",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin().WillReturnError(errors.New("begin failed"))
			},
			wantErr: "begin failed",
		},
		{
			name: "set_config fails",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectExec(setConfigSQL).WillReturnError(errors.New("set_config failed"))
				mock.ExpectRollback()
			},
			wantErr: "set_config failed",
		},
		{
			name: "statement fails",
			expect: func(mock sqlmock.Sqlmock) {
				expectRequestSettings(mock)
				expectCapped(mock, "SELECT 1", 10000).
					ExpectQuery().
					WillReturnError(errors.New("permission denied for table users"))
				mock.ExpectRollback()
			},
			wantErr: "permission denied",
		},
		{
			name: "statement fails and rollback fails",
			expect: func(mock sqlmock.Sqlmock) {
				expectRequestSettings(mock)
				expectCapped(mock, "SELECT 1", 10000).
					WillReturnError(errors.New("prepare failed"))
				mock.ExpectRollback().WillReturnError(errors.New("rollback failed"))
			},
			wantErr: "prepare failed",
		},
		{
			name: "commit fails",
			expect: func(mock sqlmock.Sqlmock) {
				expectRequestSettings(mock)
				expectCapped(mock, "SELECT 1", 10000).
					ExpectQuery().
					WillReturnRows(sqlmock.NewRows([]string{"json_agg"}).AddRow([]byte(`[1]`)))
				mock.ExpectCommit().WillReturnError(errors.New("commit failed"))
			},
			wantErr: "commit failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			adapter, mock := withSQLMock(t)
			tt.expect(mock)

			sc := adapter.QueryCtx(requestSettingsCtx(), "SELECT 1")
			require.ErrorContains(t, sc.Err(), tt.wantErr)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// COPY already runs in its own transaction; the settings are applied to it,
// and a failure there rolls the copy back before any row is sent.
func TestRequestSettings_BatchInsertCopySetConfigFails(t *testing.T) {
	t.Parallel()

	adapter, mock := withSQLMock(t)
	mock.ExpectBegin()
	mock.ExpectExec(setConfigSQL).WillReturnError(errors.New("set_config failed"))
	mock.ExpectRollback()

	sc := adapter.BatchInsertCopyCtx(requestSettingsCtx(), "db", "public", "users", []string{"name"}, "alice")
	require.ErrorContains(t, sc.Err(), "set_config failed")
	require.NoError(t, mock.ExpectationsWereMet())
}
