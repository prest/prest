#!/usr/bin/env bash
# Seed MySQL 8.0+ for pREST: app user, two databases, auto-inc / text / int / JSON.
set -euo pipefail

host="${MYSQL_HOST:-mysql}"
port="${MYSQL_PORT:-3306}"

export MYSQL_PWD="${MYSQL_ROOT_PASSWORD:?root password is required}"
mysql -h "$host" -P "$port" -u root <<'SQL'
CREATE DATABASE IF NOT EXISTS shop;
CREATE DATABASE IF NOT EXISTS other;
-- hidden is granted to the app user but served by no prestd: listings must
-- never name it.
CREATE DATABASE IF NOT EXISTS hidden;
CREATE USER IF NOT EXISTS 'prest'@'%' IDENTIFIED BY 'prest';
GRANT ALL PRIVILEGES ON shop.* TO 'prest'@'%';
GRANT ALL PRIVILEGES ON other.* TO 'prest'@'%';
GRANT ALL PRIVILEGES ON hidden.* TO 'prest'@'%';
FLUSH PRIVILEGES;
SQL

export MYSQL_PWD="${PREST_PG_PASS:?app password is required}"
mysql -h "$host" -P "$port" -u "${PREST_PG_USER:?app user is required}" shop <<'SQL'
-- flag/raw/created_at/day/big cover boolean filters, binary-as-hex, date and
-- datetime formatting, and integers above 2^53. qty DEFAULT 0 backs the
-- heterogeneous-batch test (a missing key takes the column default).
CREATE TABLE IF NOT EXISTS items (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  name TEXT,
  qty INT DEFAULT 0,
  meta JSON,
  flag BOOLEAN,
  raw VARBINARY(8),
  created_at DATETIME(3),
  day DATE,
  big BIGINT
);
INSERT INTO items (name, qty, meta, flag, raw, created_at, day)
SELECT 'ada', 2, JSON_OBJECT('kind', 'hat'), TRUE, x'DEADBEEF', '2026-10-07 13:45:01.123', '2026-10-07'
WHERE NOT EXISTS (SELECT 1 FROM items WHERE name = 'ada');
-- A NULL-name, false-flag row for $null / $false without a trailing dot.
INSERT INTO items (name, qty, flag)
SELECT NULL, 3, FALSE
WHERE NOT EXISTS (SELECT 1 FROM items WHERE name IS NULL AND qty = 3);
-- Same DDL as the adapter's EnsureAuthTable. Password is bcrypt("s3cret").
CREATE TABLE IF NOT EXISTS prest_users (
  `id` BIGINT AUTO_INCREMENT PRIMARY KEY,
  `name` TEXT,
  `username` TEXT,
  `password` TEXT,
  `metadata` JSON,
  UNIQUE KEY `username` (`username`(255))
);
INSERT INTO prest_users (name, username, password)
SELECT 'Ada', 'ada', '$2a$10$/Vn89FdYAhur6fRHZt/cL.kIaGgtT8U36BDFjYy8CWArdkHFyJife'
WHERE NOT EXISTS (SELECT 1 FROM prest_users WHERE username = 'ada');
-- Queries-server admin (prest_queries.toml uses encrypt = "md5"): md5("123456").
INSERT INTO prest_users (name, username, password)
SELECT 'Queries Admin', 'test@postgres.rest', 'e10adc3949ba59abbe56e057f20f883e'
WHERE NOT EXISTS (SELECT 1 FROM prest_users WHERE username = 'test@postgres.rest');
-- Same shape as testdata/schema.sql test7, for the shared fulltable templates and
-- the registry lifecycle helper.
CREATE TABLE IF NOT EXISTS test7 (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  name TEXT,
  surname TEXT
);
INSERT INTO test7 (name, surname)
SELECT 'gopher', 'da silva'
WHERE NOT EXISTS (SELECT 1 FROM test7 WHERE name = 'gopher');
-- Second row so {{limitOffset .page .size}} has a page 2.
INSERT INTO test7 (name, surname)
SELECT 'gopher2', 'x'
WHERE NOT EXISTS (SELECT 1 FROM test7 WHERE name = 'gopher2');
-- One row above the default http.max_rows (10000), so the cap is observable.
-- max_rows_write_seed backs the RETURNING-over-cap refusal tests.
SET SESSION cte_max_recursion_depth = 20000;
CREATE TABLE IF NOT EXISTS max_rows_seed (
  id INT PRIMARY KEY,
  grp INT,
  ts DATETIME
);
INSERT INTO max_rows_seed (id, grp, ts)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 10001
)
SELECT n, n % 10, TIMESTAMP('2026-01-01 00:00:00') + INTERVAL n MINUTE FROM seq
WHERE NOT EXISTS (SELECT 1 FROM max_rows_seed);
CREATE TABLE IF NOT EXISTS max_rows_write_seed (
  id INT PRIMARY KEY,
  flag INT DEFAULT 0
);
INSERT INTO max_rows_write_seed (id)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 10001
)
SELECT n FROM seq
WHERE NOT EXISTS (SELECT 1 FROM max_rows_write_seed);
-- VARCHAR key with only non-numeric values: MySQL compares such a key with the
-- integer a JSON boolean binds to (false -> 0) numerically, so every row here
-- matches `id = 0`. '#first' sorts before '0', so it is the row such a lookup
-- finds first. Backs the insert read-back tests.
CREATE TABLE IF NOT EXISTS readback_keys (
  id VARCHAR(64) PRIMARY KEY,
  v VARCHAR(64)
);
INSERT INTO readback_keys (id, v)
SELECT k, CONCAT('seed-', k) FROM (
  SELECT '#first' AS k UNION ALL SELECT 'alpha' UNION ALL SELECT 'beta' UNION ALL SELECT 'gamma'
  UNION ALL SELECT 'delta' UNION ALL SELECT 'epsilon' UNION ALL SELECT 'zeta'
) seeds
WHERE NOT EXISTS (SELECT 1 FROM readback_keys);
-- ENUM key: a boolean is stored as the member with that index (true -> 'low'),
-- not as the text '1', which is another member here.
CREATE TABLE IF NOT EXISTS readback_enum_keys (
  id ENUM('low', 'high', '1') PRIMARY KEY,
  v VARCHAR(64)
);
INSERT INTO readback_enum_keys (id, v)
SELECT '1', 'seed-1' WHERE NOT EXISTS (SELECT 1 FROM readback_enum_keys);
-- Pagination walks (integration/mysql keyset_test.go).
CREATE TABLE IF NOT EXISTS keyset_items (
  id INT PRIMARY KEY,
  grp INT,
  amt DECIMAL(10,2),
  created DATETIME,
  label VARCHAR(64)
);
INSERT INTO keyset_items (id, grp, amt, created, label)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 57
)
SELECT n, IF(n % 7 = 0, NULL, n % 5), (n % 11) * 10.25,
  TIMESTAMP('2026-01-01 00:00:00') + INTERVAL (n % 13) MINUTE, CONCAT('item-', LPAD(n, 2, '0')) FROM seq
WHERE NOT EXISTS (SELECT 1 FROM keyset_items);
-- The key is (b, a): key order differs from column order.
CREATE TABLE IF NOT EXISTS keyset_pair (
  a INT,
  b INT,
  label VARCHAR(64),
  PRIMARY KEY (b, a)
);
INSERT INTO keyset_pair (a, b, label)
WITH RECURSIVE seq (n) AS (
  SELECT 0 UNION ALL SELECT n + 1 FROM seq WHERE n < 19
)
SELECT n DIV 4 + 1, n % 4 + 1, CONCAT('pair-', LPAD(n + 1, 2, '0')) FROM seq
WHERE NOT EXISTS (SELECT 1 FROM keyset_pair);
CREATE TABLE IF NOT EXISTS keyset_float (id DOUBLE PRIMARY KEY, label VARCHAR(64));
INSERT INTO keyset_float (id, label)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 12
)
SELECT n + 0.5, CONCAT('float-', LPAD(n, 2, '0')) FROM seq
WHERE NOT EXISTS (SELECT 1 FROM keyset_float);
CREATE TABLE IF NOT EXISTS keyset_plain (id INT, label VARCHAR(64));
INSERT INTO keyset_plain (id, label)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 12
)
SELECT n, CONCAT('plain-', LPAD(n, 2, '0')) FROM seq
WHERE NOT EXISTS (SELECT 1 FROM keyset_plain);
-- prest_mysql_listing.toml leaves the key out of this table's readable fields.
CREATE TABLE IF NOT EXISTS keyset_locked (id INT PRIMARY KEY, grp INT, label VARCHAR(64));
INSERT INTO keyset_locked (id, grp, label)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 23
)
SELECT n, n % 4, CONCAT('locked-', LPAD(n, 2, '0')) FROM seq
WHERE NOT EXISTS (SELECT 1 FROM keyset_locked);
-- Only the insert and delete test writes here; the gaps leave room on both
-- sides of a position.
CREATE TABLE IF NOT EXISTS keyset_mut (id INT PRIMARY KEY, label VARCHAR(64));
INSERT INTO keyset_mut (id, label)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 20
)
SELECT n * 10, CONCAT('mut-', LPAD(n, 2, '0')) FROM seq
WHERE NOT EXISTS (SELECT 1 FROM keyset_mut);
-- Only the stale-key test alters this table.
CREATE TABLE IF NOT EXISTS keyset_ddl (id INT PRIMARY KEY, alt INT NOT NULL, label VARCHAR(64));
INSERT INTO keyset_ddl (id, alt, label)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 12
)
SELECT n, 100 - n, CONCAT('ddl-', LPAD(n, 2, '0')) FROM seq
WHERE NOT EXISTS (SELECT 1 FROM keyset_ddl);
-- TIMESTAMP values on both sides of the 2024-11-03 06:00 UTC clock change,
-- written in UTC.
CREATE TABLE IF NOT EXISTS keyset_timestamp (id INT PRIMARY KEY, seen_at TIMESTAMP(6) NULL);
SET time_zone = '+00:00';
INSERT INTO keyset_timestamp (id, seen_at)
SELECT * FROM (
  SELECT 1 AS id, '2024-11-03 04:30:00' AS seen_at UNION ALL SELECT 2, '2024-11-03 05:00:00'
  UNION ALL SELECT 3, '2024-11-03 05:30:00' UNION ALL SELECT 4, '2024-11-03 05:30:00'
  UNION ALL SELECT 5, '2024-11-03 05:59:59.999999' UNION ALL SELECT 6, '2024-11-03 06:00:00'
  UNION ALL SELECT 7, '2024-11-03 06:30:00' UNION ALL SELECT 8, '2024-11-03 06:30:00.000001'
  UNION ALL SELECT 9, '2024-11-03 07:00:00' UNION ALL SELECT 10, NULL
  UNION ALL SELECT 11, '2024-11-03 07:30:00' UNION ALL SELECT 12, NULL
) seeds
WHERE NOT EXISTS (SELECT 1 FROM keyset_timestamp);
CREATE TABLE IF NOT EXISTS keyset_bigint (id BIGINT UNSIGNED PRIMARY KEY, label VARCHAR(64));
INSERT INTO keyset_bigint (id, label)
SELECT * FROM (
  SELECT 1 AS id, 'u1' AS label UNION ALL SELECT 2, 'u2' UNION ALL SELECT 9007199254740993, 'u3'
  UNION ALL SELECT 9223372036854775806, 'u4' UNION ALL SELECT 9223372036854775807, 'u5'
  UNION ALL SELECT 9223372036854775808, 'u6' UNION ALL SELECT 9223372036854775809, 'u7'
  UNION ALL SELECT 18446744073709551614, 'u8' UNION ALL SELECT 18446744073709551615, 'u9'
) seeds
WHERE NOT EXISTS (SELECT 1 FROM keyset_bigint);
-- Neighbouring keys that a double cannot tell apart.
CREATE TABLE IF NOT EXISTS keyset_decimal (id DECIMAL(20,5) PRIMARY KEY, label VARCHAR(64));
INSERT INTO keyset_decimal (id, label)
SELECT * FROM (
  SELECT CAST('-123456789012345.00002' AS DECIMAL(20,5)) AS id, 'd1' AS label
  UNION ALL SELECT CAST('-123456789012345.00001' AS DECIMAL(20,5)), 'd2'
  UNION ALL SELECT CAST('-0.00001' AS DECIMAL(20,5)), 'd3' UNION ALL SELECT CAST('0' AS DECIMAL(20,5)), 'd4'
  UNION ALL SELECT CAST('0.00001' AS DECIMAL(20,5)), 'd5'
  UNION ALL SELECT CAST('123456789012345.00001' AS DECIMAL(20,5)), 'd6'
  UNION ALL SELECT CAST('123456789012345.00002' AS DECIMAL(20,5)), 'd7'
  UNION ALL SELECT CAST('123456789012345.00003' AS DECIMAL(20,5)), 'd8'
  UNION ALL SELECT CAST('999999999999999.99999' AS DECIMAL(20,5)), 'd9'
) seeds
WHERE NOT EXISTS (SELECT 1 FROM keyset_decimal);
-- 16 byte keys, two of them differing only in the last byte.
CREATE TABLE IF NOT EXISTS keyset_binary (id BINARY(16) PRIMARY KEY, label VARCHAR(64));
INSERT INTO keyset_binary (id, label)
WITH RECURSIVE seq (n) AS (
  SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 10
)
SELECT * FROM (
  SELECT UNHEX(LEFT(SHA2(n, 256), 32)) AS id, CONCAT('bin-', LPAD(n, 2, '0')) AS label FROM seq
  UNION ALL SELECT UNHEX('00000000000000000000000000000000'), 'bin-zero'
  UNION ALL SELECT UNHEX('00000000000000000000000000000001'), 'bin-one'
) seeds
WHERE NOT EXISTS (SELECT 1 FROM keyset_binary);
SQL

mysql -h "$host" -P "$port" -u "${PREST_PG_USER}" other <<'SQL'
CREATE TABLE IF NOT EXISTS tags (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  name TEXT
);
SQL

mysql -h "$host" -P "$port" -u "${PREST_PG_USER}" hidden <<'SQL'
CREATE TABLE IF NOT EXISTS secret (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  name TEXT
);
SQL
