-- Tables of the pagination walks (integration keyset_test.go files).
CREATE TABLE public.keyset_items (
    id int PRIMARY KEY,
    grp int,
    amt numeric(10,2),
    created timestamp,
    label text
);
INSERT INTO public.keyset_items (id, grp, amt, created, label)
SELECT n, CASE WHEN n % 7 = 0 THEN NULL ELSE n % 5 END, (n % 11) * 10.25,
    TIMESTAMP '2026-01-01 00:00:00' + (n % 13) * INTERVAL '1 minute', 'item-' || lpad(n::text, 2, '0')
FROM generate_series(1, 57) AS n;

-- The key is (b, a): key order differs from column order.
CREATE TABLE public.keyset_pair (
    a int,
    b int,
    label text,
    PRIMARY KEY (b, a)
);
INSERT INTO public.keyset_pair (a, b, label)
SELECT n / 4 + 1, n % 4 + 1, 'pair-' || lpad((n + 1)::text, 2, '0')
FROM generate_series(0, 19) AS n;

CREATE TABLE public.keyset_float (id double precision PRIMARY KEY, label text);
INSERT INTO public.keyset_float (id, label)
SELECT n + 0.5, 'float-' || lpad(n::text, 2, '0') FROM generate_series(1, 12) AS n;

CREATE TABLE public.keyset_plain (id int, label text);
INSERT INTO public.keyset_plain (id, label)
SELECT n, 'plain-' || lpad(n::text, 2, '0') FROM generate_series(1, 12) AS n;

-- The restricted configs leave the key out of this table's readable fields.
CREATE TABLE public.keyset_secret (id int PRIMARY KEY, grp int, label text);
INSERT INTO public.keyset_secret (id, grp, label)
SELECT n, n % 4, 'locked-' || lpad(n::text, 2, '0') FROM generate_series(1, 23) AS n;

-- Only the insert and delete test writes here; the gaps leave room on both
-- sides of a position.
CREATE TABLE public.keyset_mut (id int PRIMARY KEY, label text);
INSERT INTO public.keyset_mut (id, label)
SELECT n * 10, 'mut-' || lpad(n::text, 2, '0') FROM generate_series(1, 20) AS n;

-- Only the stale-key test alters this table.
CREATE TABLE public.keyset_ddl (id int PRIMARY KEY, alt int NOT NULL, label text);
INSERT INTO public.keyset_ddl (id, alt, label)
SELECT n, 100 - n, 'ddl-' || lpad(n::text, 2, '0') FROM generate_series(1, 12) AS n;

-- Wide rows kept out of line, ordered by an unindexed column with ties.
CREATE TABLE public.keyset_wide (id int PRIMARY KEY, sort_no int NOT NULL, body text NOT NULL);
ALTER TABLE public.keyset_wide ALTER COLUMN body SET STORAGE EXTERNAL;
INSERT INTO public.keyset_wide (id, sort_no, body)
SELECT n, (n * 7) % 20, repeat(chr(65 + n % 26), 32768) FROM generate_series(1, 60) AS n;

-- NULL rows that a NOT VALID not-null constraint (PostgreSQL 18) leaves behind.
CREATE TABLE public.keyset_notvalid (id int PRIMARY KEY, rank int);
INSERT INTO public.keyset_notvalid (id, rank)
SELECT n, CASE WHEN n % 3 = 0 THEN NULL ELSE n % 4 END FROM generate_series(1, 9) AS n;
DO $$
BEGIN
    IF current_setting('server_version_num')::int >= 180000 THEN
        EXECUTE 'ALTER TABLE public.keyset_notvalid ADD CONSTRAINT keyset_notvalid_rank_nn NOT NULL rank NOT VALID';
    END IF;
END
$$;

CREATE TABLE public.keyset_uuid (id uuid PRIMARY KEY, label text);
INSERT INTO public.keyset_uuid (id, label)
SELECT md5(n::text)::uuid, 'uuid-' || lpad(n::text, 2, '0') FROM generate_series(1, 12) AS n;

CREATE TABLE public.keyset_tstz (id int PRIMARY KEY, seen_at timestamptz);
INSERT INTO public.keyset_tstz (id, seen_at) VALUES
    (1, '-infinity'), (2, 'infinity'), (3, NULL), (4, '2026-01-01 00:00:00+00'),
    (5, '2026-01-01 00:00:00.000001+00'), (6, '2026-01-01 00:00:00+00'), (7, 'infinity'),
    (8, '2025-12-31 23:59:59.999999+00'), (9, NULL), (10, '-infinity'),
    (11, '0044-03-15 12:00:00+00 BC'), (12, '2026-06-30 12:00:00-03');

CREATE TABLE public.keyset_numeric (id int PRIMARY KEY, amt numeric);
INSERT INTO public.keyset_numeric (id, amt) VALUES
    (1, 'NaN'), (2, 0), (3, NULL), (4, 12345678901234567890.000000001),
    (5, 12345678901234567890.000000002), (6, -1.5), (7, 'NaN'), (8, 1.50),
    (9, 1.5), (10, NULL), (11, -12345678901234567890), (12, 0.1);

-- A dropped column, a column named like its table and an all-NULL column.
CREATE TABLE public.keyset_dropped (id int PRIMARY KEY, gone text, keyset_dropped text, note text);
INSERT INTO public.keyset_dropped (id, gone, keyset_dropped)
SELECT n, 'gone', 'same-' || lpad(n::text, 2, '0') FROM generate_series(1, 12) AS n;
ALTER TABLE public.keyset_dropped DROP COLUMN gone;

CREATE TABLE public.keyset_part (id int PRIMARY KEY, label text) PARTITION BY RANGE (id);
CREATE TABLE public.keyset_part_low PARTITION OF public.keyset_part FOR VALUES FROM (1) TO (11);
CREATE TABLE public.keyset_part_high PARTITION OF public.keyset_part FOR VALUES FROM (11) TO (21);
INSERT INTO public.keyset_part (id, label)
SELECT n, 'part-' || lpad(n::text, 2, '0') FROM generate_series(1, 20) AS n;

-- The parent's key does not cover its child: id 1 is there twice.
CREATE TABLE public.keyset_parent (id int PRIMARY KEY, label text);
CREATE TABLE public.keyset_child () INHERITS (public.keyset_parent);
INSERT INTO public.keyset_parent (id, label)
SELECT n, 'parent-' || n FROM generate_series(1, 5) AS n;
INSERT INTO public.keyset_child (id, label) VALUES (1, 'child-1'), (6, 'child-6');
