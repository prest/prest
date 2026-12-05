package config

import (
	"log/slog"

	"github.com/spf13/viper"
)

// parseRequestSettings reads pg.request_settings, which exposes each request's
// method, path, headers and JWT claims to SQL as transaction-local settings.
// A value that is not a boolean logs a warning and leaves the settings off
// rather than failing startup, so statements run as they do without the key.
func parseRequestSettings(v *viper.Viper) bool {
	const key = "pg.request_settings"
	on, err := configuredBool(v, key)
	if err != nil {
		slog.Warn(key+" is not a boolean, request settings are disabled", "err", err)
		return false
	}
	return on
}
