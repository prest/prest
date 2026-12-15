package connection_test

import (
	"testing"

	"github.com/lib/pq"
	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// Credentials and a database name holding a space, a quote and a backslash
// connect as configured. Unquoted in the connection string, they failed with
// `missing "=" after "ports," in connection info string` (#350).
// serial: creates and drops a cluster-wide role and database, used only by this test
func TestConnect_ValuesThatNeedQuoting(t *testing.T) {
	const (
		role     = "dead ports, role"
		password = `it's a \ secret`
		database = "dead ports, db"
	)
	base := helpers.LoadTestConfig(t)
	admin, err := postgres.DB(base.Adapter)
	require.NoError(t, err)

	exec := func(query string) {
		t.Helper()
		_, execErr := admin.Exec(query)
		require.NoError(t, execErr, query)
	}
	drop := func() {
		exec("DROP DATABASE IF EXISTS " + pq.QuoteIdentifier(database))
		exec("DROP ROLE IF EXISTS " + pq.QuoteIdentifier(role))
	}
	drop() // leftovers of an interrupted run
	t.Cleanup(drop)
	exec("CREATE ROLE " + pq.QuoteIdentifier(role) + " LOGIN PASSWORD " + pq.QuoteLiteral(password))
	exec("CREATE DATABASE " + pq.QuoteIdentifier(database) + " OWNER " + pq.QuoteIdentifier(role))

	// requireSession connects through a fresh adapter and checks which role and
	// database the server sees.
	requireSession := func(t *testing.T, cfg *config.Prest) {
		t.Helper()
		pg := postgres.New(cfg)
		require.NoError(t, postgres.Connect(pg))
		defer postgres.Close(pg) // before the cleanup drops the database

		db, dbErr := postgres.DB(pg)
		require.NoError(t, dbErr)
		var gotRole, gotDatabase string
		require.NoError(t, db.QueryRow("SELECT current_user, current_database()").Scan(&gotRole, &gotDatabase))
		require.Equal(t, role, gotRole)
		require.Equal(t, database, gotDatabase)
	}

	// Single-database mode: the values come from pg.user, pg.pass and pg.database.
	// Expected: the session runs as that role on that database.
	t.Run("pg settings", func(t *testing.T) {
		cfg := *base
		cfg.Adapter = nil
		cfg.PGUser, cfg.PGPass, cfg.PGDatabase = role, password, database
		requireSession(t, &cfg)
	})

	// Registry mode: the same values come from a [[databases]] profile.
	// Expected: the same session, because profiles build their own string.
	t.Run("databases profile", func(t *testing.T) {
		cfg := *base
		cfg.Adapter = nil
		cfg.Databases = []config.DatabaseConf{{Alias: "quoted", User: role, Pass: password, Database: database}}
		cfg.PGDatabase = "quoted"
		requireSession(t, &cfg)
	})
}
