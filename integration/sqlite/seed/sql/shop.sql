-- The MySQL fixtures' tables (integration/mysql/db-init.sh) in SQLite's dialect.
CREATE TABLE items (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT,
  qty INT DEFAULT 0,
  meta JSON,
  flag BOOLEAN,
  raw BLOB,
  created_at DATETIME,
  day DATE,
  big BIGINT
);
INSERT INTO items (name, qty, meta, flag, raw, created_at, day)
VALUES ('ada', 2, json_object('kind', 'hat'), TRUE, x'DEADBEEF', '2026-10-07 13:45:01.123', '2026-10-07');
INSERT INTO items (name, qty, flag) VALUES (NULL, 3, FALSE);

-- A view with an expression column, which has no declared type.
CREATE VIEW item_totals AS SELECT id, name, qty * 2 AS double_qty FROM items;

-- An untyped column keeps each value's own storage class.
CREATE TABLE untyped (id INTEGER PRIMARY KEY, v);
INSERT INTO untyped (v) VALUES (1), ('1'), ('a'), (2.5);

CREATE TABLE owners (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE pets (
  id INTEGER PRIMARY KEY,
  owner_id INTEGER NOT NULL REFERENCES owners (id),
  name TEXT
);
INSERT INTO owners (id, name) VALUES (1, 'grace');
INSERT INTO pets (id, owner_id, name) VALUES (1, 1, 'rex');

-- A view left behind by its dropped table: listings must survive it.
CREATE TABLE dropped (x INTEGER);
CREATE VIEW stale_view AS SELECT x FROM dropped;
DROP TABLE dropped;

-- Same shape as the adapter's auth table. Password is bcrypt("s3cret").
CREATE TABLE prest_users (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT,
  username TEXT UNIQUE,
  password TEXT,
  metadata JSON
);
INSERT INTO prest_users (name, username, password)
VALUES ('Ada', 'ada', '$2a$10$/Vn89FdYAhur6fRHZt/cL.kIaGgtT8U36BDFjYy8CWArdkHFyJife');
-- Queries-server admin (prest_queries.toml uses encrypt = "md5"): md5("123456").
INSERT INTO prest_users (name, username, password)
VALUES ('Queries Admin', 'test@postgres.rest', 'e10adc3949ba59abbe56e057f20f883e');

-- Used by the shared fulltable templates and the registry lifecycle helper.
CREATE TABLE test7 (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT,
  surname TEXT
);
INSERT INTO test7 (name, surname) VALUES ('gopher', 'da silva'), ('gopher2', 'x');

-- One row above the default http.max_rows (10000), so the cap is observable.
CREATE TABLE max_rows_seed (id INTEGER PRIMARY KEY, grp INT, ts DATETIME);
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 10001
)
INSERT INTO max_rows_seed (id, grp, ts)
SELECT n, n % 10, datetime('2026-01-01 00:00:00', '+' || n || ' minutes') FROM seq;

CREATE TABLE max_rows_write_seed (id INTEGER PRIMARY KEY, flag INT DEFAULT 0);
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 10001
)
INSERT INTO max_rows_write_seed (id) SELECT n FROM seq;

-- Text keys for the insert read-back tests.
CREATE TABLE readback_keys (id TEXT PRIMARY KEY, v TEXT);
INSERT INTO readback_keys (id, v)
VALUES ('#first', 'seed-#first'), ('alpha', 'seed-alpha'), ('beta', 'seed-beta'),
  ('gamma', 'seed-gamma'), ('delta', 'seed-delta'), ('epsilon', 'seed-epsilon'),
  ('zeta', 'seed-zeta');

-- Rows of the concurrency and large batch tests, told apart by run.
CREATE TABLE conc (
  id INTEGER PRIMARY KEY,
  run TEXT,
  n INTEGER,
  a TEXT DEFAULT 'da',
  b TEXT DEFAULT 'db',
  c INTEGER DEFAULT 7
);

-- Scratch table of the lock and script tests; the lock tests write to it while
-- a second connection holds the lock.
CREATE TABLE lock_probe (id INTEGER PRIMARY KEY, v TEXT);
