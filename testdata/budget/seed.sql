-- Seed for the prest-budget database, served with http.max_rows = 20.
-- 12 tables with one column each: 12 table rows + 12 column rows = 24 > 20,
-- while schema "small" is 2 table rows + 12 column rows = 14 (the column
-- lookup is not schema-scoped).

CREATE TABLE public.b01 (id int);
CREATE TABLE public.b02 (id int);
CREATE TABLE public.b03 (id int);
CREATE TABLE public.b04 (id int);
CREATE TABLE public.b05 (id int);
CREATE TABLE public.b06 (id int);
CREATE TABLE public.b07 (id int);
CREATE TABLE public.b08 (id int);
CREATE TABLE public.b09 (id int);
CREATE TABLE public.b10 (id int);

CREATE SCHEMA small;
CREATE TABLE small.s1 (id int);
CREATE TABLE small.s2 (id int);

INSERT INTO small.s1 (id) SELECT generate_series(1, 30);
