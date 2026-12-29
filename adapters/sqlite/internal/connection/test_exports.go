package connection

import (
	"errors"

	"github.com/jmoiron/sqlx"
)

func (m *Manager) InjectDBForTest(db *sqlx.DB) error {
	if db == nil {
		return errors.New("sqlite: cannot inject a nil pool")
	}
	m.store(db)
	return nil
}

func SetDBOpenForTest(fn func(dsn string) (*sqlx.DB, error)) func() {
	previous := openDB
	openDB = fn
	return func() { openDB = previous }
}
