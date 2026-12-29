package connection

import (
	"fmt"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
)

const (
	busyTimeout   = 5 * time.Second
	moduleListSQL = `PRAGMA module_list`
)

type authorizerFunc = func(action sqlite3.AuthorizerActionCode, name3rd, name4th, schema, inner string) sqlite3.AuthorizerReturnCode

type session interface {
	Limit(id sqlite3.LimitCategory, value int) int
	Config(op sqlite3.DBConfig, arg ...bool) (bool, error)
	BusyTimeout(timeout time.Duration) error
	SetAuthorizer(cb authorizerFunc) error
}

func harden(c *sqlite3.Conn) error {
	return applyHardening(c, func() ([]string, error) { return moduleNames(c) })
}

func applyHardening(s session, modules func() ([]string, error)) error {
	s.Limit(sqlite3.LIMIT_ATTACHED, 0)
	settings := []struct {
		name string
		op   sqlite3.DBConfig
		want bool
	}{
		{"defensive", sqlite3.DBCONFIG_DEFENSIVE, true},
		{"trusted_schema", sqlite3.DBCONFIG_TRUSTED_SCHEMA, false},
		{"foreign_keys", sqlite3.DBCONFIG_ENABLE_FKEY, true},
	}
	for _, setting := range settings {
		got, err := s.Config(setting.op, setting.want)
		if err != nil {
			return fmt.Errorf("sqlite setting %s: %w", setting.name, err)
		}
		if got != setting.want {
			return fmt.Errorf("sqlite setting %s did not take effect", setting.name)
		}
	}
	if err := s.BusyTimeout(busyTimeout); err != nil {
		return fmt.Errorf("sqlite setting busy_timeout: %w", err)
	}
	names, err := modules()
	if err != nil {
		return fmt.Errorf("sqlite module list: %w", err)
	}
	if err := s.SetAuthorizer(newAuthorizer(names)); err != nil {
		return fmt.Errorf("sqlite authorizer: %w", err)
	}
	return nil
}

func moduleNames(c *sqlite3.Conn) ([]string, error) {
	stmt, _, err := c.Prepare(moduleListSQL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	var names []string
	for stmt.Step() {
		names = append(names, stmt.ColumnText(0))
	}
	return names, stmt.Err()
}

func newAuthorizer(modules []string) authorizerFunc {
	refused := make(map[string]struct{}, len(modules))
	for _, name := range modules {
		refused[strings.ToLower(name)] = struct{}{}
	}
	return func(action sqlite3.AuthorizerActionCode, name3rd, _, _, _ string) sqlite3.AuthorizerReturnCode {
		switch action {
		case sqlite3.AUTH_ATTACH, sqlite3.AUTH_DETACH:
			return sqlite3.AUTH_DENY
		case sqlite3.AUTH_READ:
			if _, ok := refused[strings.ToLower(name3rd)]; ok {
				return sqlite3.AUTH_DENY
			}
		case sqlite3.AUTH_PRAGMA:
			switch strings.ToLower(name3rd) {
			case "query_only", "defer_foreign_keys", "table_list", "table_xinfo":
			default:
				return sqlite3.AUTH_DENY
			}
		}
		return sqlite3.AUTH_OK
	}
}
