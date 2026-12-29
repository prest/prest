package main

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"

	_ "github.com/ncruces/go-sqlite3/driver"
)

//go:embed sql/*.sql
var fixtures embed.FS

type file struct {
	path   string
	script string
	wal    bool
}

var files = []file{
	{path: "prestd/shop.db", script: "shop.sql"},
	{path: "prestd-wal/shop.db", script: "shop.sql", wal: true},
	{path: "prestd-auth/shop.db", script: "shop.sql"},
	{path: "prestd-queries/shop.db", script: "shop.sql"},
	{path: "prestd-registry/shop.db", script: "shop.sql"},
	{path: "prestd-registry/other.db", script: "other.sql"},
	{path: "prestd-acl/shop.db", script: "shop.sql"},
	{path: "prestd-readonly/shop.db", script: "shop.sql"},
	{path: "tests/shop.db", script: "shop.sql"},
}

type opener func(path string) (*sql.DB, error)

func main() {
	dir := os.Getenv("PREST_SQLITE_DATA_DIR")
	if dir == "" {
		dir = "/data"
	}
	if err := seed(context.Background(), dir, open); err != nil {
		log.Fatal(err)
	}
}

func open(path string) (*sql.DB, error) {
	dsn := url.URL{Scheme: "file", OmitHost: true, Path: path}
	return sql.Open("sqlite3", dsn.String())
}

func seed(ctx context.Context, dir string, open opener) error {
	for _, f := range files {
		if err := create(ctx, filepath.Join(dir, f.path), f, open); err != nil {
			return fmt.Errorf("seed %s: %w", f.path, err)
		}
		log.Printf("seeded %s: integrity_check ok, foreign_key_check empty, wal=%t", f.path, f.wal)
	}
	return nil
}

func create(ctx context.Context, path string, f file, open opener) (err error) {
	script, err := fixtures.ReadFile("sql/" + f.script)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err = os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	db, err := open(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	db.SetMaxOpenConns(1)

	if _, err = db.ExecContext(ctx, string(script)); err != nil {
		return err
	}
	if f.wal {
		if err = expect(ctx, db, "PRAGMA journal_mode=WAL", "wal"); err != nil {
			return err
		}
	}
	if err = expect(ctx, db, "PRAGMA integrity_check", "ok"); err != nil {
		return err
	}
	return expect(ctx, db, "SELECT COUNT(*) FROM pragma_foreign_key_check", "0")
}

func expect(ctx context.Context, db *sql.DB, query, want string) error {
	var got string
	if err := db.QueryRowContext(ctx, query).Scan(&got); err != nil {
		return fmt.Errorf("%s: %w", query, err)
	}
	if got != want {
		return fmt.Errorf("%s: got %q, want %q", query, got, want)
	}
	return nil
}
