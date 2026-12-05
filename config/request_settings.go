package config

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/spf13/viper"
)

// parseRequestSettings reads pg.request_settings, which exposes each request's
// method, path, headers and JWT claims to SQL as transaction-local settings.
// A value that is not a boolean logs a warning and leaves the settings off
// rather than failing startup, so statements run as they do without the key.
func parseRequestSettings(v *viper.Viper) bool {
	const key = "pg.request_settings"
	on, err := strictBool(v, key)
	if err != nil {
		slog.Warn(key+" is not a boolean, request settings are disabled", "err", err)
		return false
	}
	return on
}

// strictBool reads key as configuredBool does, env first, but refuses a config
// file value unless it is a boolean or a string that parses as one, where
// viper's GetBool would read "yes" as false and 1 as true without a word.
func strictBool(v *viper.Viper, key string) (bool, error) {
	if _, ok := lookupConfigEnv(key); ok {
		return configuredBool(v, key)
	}
	switch raw := v.Get(key).(type) {
	case nil:
		return false, nil
	case bool:
		return raw, nil
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return false, fmt.Errorf("invalid %s %q: %w", key, raw, err)
		}
		return b, nil
	default:
		return false, fmt.Errorf("invalid %s %v", key, raw)
	}
}
