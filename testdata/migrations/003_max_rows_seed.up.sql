CREATE TABLE public.max_rows_seed (
    id int PRIMARY KEY,
    grp int,
    ts timestamptz
);

INSERT INTO public.max_rows_seed (id, grp, ts)
SELECT g, g % 10, TIMESTAMPTZ '2026-01-01 00:00:00+00' + (g || ' minutes')::interval
FROM generate_series(1, 10001) AS g;

CREATE TABLE public.max_rows_write_seed (
    id int PRIMARY KEY,
    flag int DEFAULT 0
);

INSERT INTO public.max_rows_write_seed (id)
SELECT g FROM generate_series(1, 10001) AS g;
