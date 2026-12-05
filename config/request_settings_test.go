package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// parseRequestSettingsFile parses a config file holding toml, with both env
// names of pg.request_settings unset unless the caller sets them afterwards.
func parseRequestSettingsFile(t *testing.T, toml string, env map[string]string) *Prest {
	t.Helper()
	conf := filepath.Join(t.TempDir(), "prest.toml")
	require.NoError(t, os.WriteFile(conf, []byte(toml), 0600))
	t.Setenv("PREST_CONF", conf)
	unsetEnvForTest(t, "PREST_PG_REQUEST_SETTINGS")
	unsetEnvForTest(t, "PREST_DB_REQUEST_SETTINGS")
	for k, val := range env {
		t.Setenv(k, val)
	}
	v, configPath := viperCfg()
	cfg := &Prest{}
	requireParse(t, v, cfg, configPath)
	return cfg
}

func TestParseRequestSettings(t *testing.T) {
	t.Run("off by default", func(t *testing.T) {
		cfg := parseRequestSettingsFile(t, "", nil)
		require.False(t, cfg.PGRequestSettings)
	})

	t.Run("config file turns it on", func(t *testing.T) {
		cfg := parseRequestSettingsFile(t, "[pg]\nrequest_settings = true\n", nil)
		require.True(t, cfg.PGRequestSettings)
	})

	t.Run("PREST_PG_REQUEST_SETTINGS overrides the config file", func(t *testing.T) {
		cfg := parseRequestSettingsFile(t, "[pg]\nrequest_settings = false\n",
			map[string]string{"PREST_PG_REQUEST_SETTINGS": "true"})
		require.True(t, cfg.PGRequestSettings)
	})

	t.Run("PREST_DB_REQUEST_SETTINGS is read before the legacy name", func(t *testing.T) {
		cfg := parseRequestSettingsFile(t, "[pg]\nrequest_settings = true\n",
			map[string]string{"PREST_DB_REQUEST_SETTINGS": "false", "PREST_PG_REQUEST_SETTINGS": "true"})
		require.False(t, cfg.PGRequestSettings)
	})

	t.Run("an env value that is not a boolean warns and leaves it off", func(t *testing.T) {
		logs := captureSlog(t)
		cfg := parseRequestSettingsFile(t, "[pg]\nrequest_settings = true\n",
			map[string]string{"PREST_PG_REQUEST_SETTINGS": "yes please"})
		require.False(t, cfg.PGRequestSettings)
		require.Contains(t, logs.String(), "pg.request_settings is not a boolean")
	})

	// viper's GetBool reads "yes please" as false and 1 as true without a
	// word, so the config file value is read strictly too.
	for name, toml := range map[string]string{
		"a string": "[pg]\nrequest_settings = \"yes please\"\n",
		"a number": "[pg]\nrequest_settings = 1\n",
	} {
		t.Run("a config file value that is "+name+" warns and leaves it off", func(t *testing.T) {
			logs := captureSlog(t)
			cfg := parseRequestSettingsFile(t, toml, nil)
			require.False(t, cfg.PGRequestSettings)
			require.Contains(t, logs.String(), "pg.request_settings is not a boolean")
		})
	}

	t.Run("a quoted boolean in the config file is read", func(t *testing.T) {
		logs := captureSlog(t)
		cfg := parseRequestSettingsFile(t, "[pg]\nrequest_settings = \"true\"\n", nil)
		require.True(t, cfg.PGRequestSettings)
		require.NotContains(t, logs.String(), "pg.request_settings")
	})

	// A MySQL root engine can still serve Postgres registry entries, so the
	// key is read before the engine split.
	t.Run("read with a mysql engine", func(t *testing.T) {
		cfg := parseRequestSettingsFile(t,
			"engine = \"mysql\"\n[pg]\nurl = \"mysql://u:p@127.0.0.1:3306/shop\"\nrequest_settings = true\n", nil)
		require.Equal(t, EngineMySQL, cfg.Engine)
		require.True(t, cfg.PGRequestSettings)
	})
}
