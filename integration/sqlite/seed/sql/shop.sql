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

-- Pagination walks (the same data as the other engines' keyset_ tables).
CREATE TABLE keyset_items (
  id INTEGER PRIMARY KEY,
  grp INT,
  amt DECIMAL(10,2),
  created DATETIME,
  label TEXT
);
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 57
)
INSERT INTO keyset_items (id, grp, amt, created, label)
SELECT n, CASE WHEN n % 7 = 0 THEN NULL ELSE n % 5 END, (n % 11) * 10.25,
  datetime('2026-01-01 00:00:00', '+' || (n % 13) || ' minutes'), printf('item-%02d', n)
FROM seq;

-- The key is (b, a): key order differs from column order.
CREATE TABLE keyset_pair (a INTEGER NOT NULL, b INTEGER NOT NULL, label TEXT, PRIMARY KEY (b, a));
WITH RECURSIVE seq (n) AS (
  SELECT 0 UNION ALL SELECT n + 1 FROM seq WHERE n < 19
)
INSERT INTO keyset_pair (a, b, label)
SELECT n / 4 + 1, n % 4 + 1, printf('pair-%02d', n + 1) FROM seq;

CREATE TABLE keyset_float (id REAL PRIMARY KEY, label TEXT);
CREATE TABLE keyset_plain (id INTEGER, label TEXT);
CREATE TABLE keyset_ddl (id INTEGER PRIMARY KEY, alt INTEGER NOT NULL, label TEXT);
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 12
)
INSERT INTO keyset_float (id, label) SELECT n + 0.5, printf('float-%02d', n) FROM seq;
INSERT INTO keyset_plain (id, label) SELECT CAST(id AS INTEGER), printf('plain-%02d', CAST(id AS INTEGER)) FROM keyset_float;
INSERT INTO keyset_ddl (id, alt, label) SELECT CAST(id AS INTEGER), 100 - CAST(id AS INTEGER), printf('ddl-%02d', CAST(id AS INTEGER)) FROM keyset_float;

-- Only the insert and delete test writes here; the gaps leave room on both
-- sides of a position.
CREATE TABLE keyset_mut (id INTEGER PRIMARY KEY, label TEXT);
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 20
)
INSERT INTO keyset_mut (id, label) SELECT n * 10, printf('mut-%02d', n) FROM seq;

-- An untyped order column holding every storage class, with ties.
CREATE TABLE keyset_mixed (id INTEGER PRIMARY KEY, v);
INSERT INTO keyset_mixed (id, v) VALUES
  (1, NULL), (2, 1), (3, 2), (4, 2), (5, 1.5), (6, 2.0), (7, -3), (8, 100),
  (9, 'a'), (10, 'b'), (11, '1'), (12, '2026-10-07T13:45:01Z'),
  (13, x'00'), (14, x'01'), (15, NULL), (16, 2.5);

-- A SQLite text key can hold NULL.
CREATE TABLE keyset_textkey (id TEXT PRIMARY KEY, label TEXT);
INSERT INTO keyset_textkey (id, label) VALUES
  ('alpha', 'k1'), ('beta', 'k2'), (NULL, 'k3'), ('delta', 'k4'),
  ('epsilon', 'k5'), ('gamma', 'k6'), ('omega', 'k7'), ('zeta', 'k8');

-- Values of 3000 bytes do not fit in a cursor. Their last letter decides the
-- order, and the short values sort before, between and after them.
CREATE TABLE keyset_long (id INTEGER PRIMARY KEY, label TEXT);
INSERT INTO keyset_long (id, label) VALUES
  (1, 'z'), (2, replace(hex(zeroblob(1500)), '0', 'm') || 'd'),
  (3, replace(hex(zeroblob(1500)), '0', 'm') || 'c'),
  (4, 'mn'), (5, replace(hex(zeroblob(1500)), '0', 'm') || 'b'),
  (6, replace(hex(zeroblob(1500)), '0', 'm') || 'a'), (7, 'a'), (8, NULL);

-- A key whose collation is not the default gets page links, not cursors.
CREATE TABLE keyset_collate (id TEXT COLLATE NOCASE PRIMARY KEY, label TEXT);
INSERT INTO keyset_collate (id, label) VALUES
  ('a', 'c1'), ('B', 'c2'), ('c', 'c3'), ('D', 'c4'), ('e', 'c5'), ('F', 'c6');
