-- CREATE TABLES
CREATE TABLE test(id serial, name text);
CREATE TABLE "Reply"(id serial, name text);
CREATE TABLE "TestCase"(id serial, name text);
CREATE TABLE test2(name text, number integer);
CREATE TABLE test3(id serial, name text UNIQUE);
CREATE TABLE test4(id serial primary key, name text UNIQUE);
CREATE TABLE test5(id serial, name text, celphone text);
CREATE TABLE test6(id serial primary key, name text, celphone text);
CREATE TABLE test7(id serial, name text, surname text);
CREATE TABLE test8(nameforjoin text);
CREATE TABLE test_readonly_access(id serial, name text);
CREATE TABLE test_write_and_delete_access(id serial, name text);
CREATE TABLE test_list_only_id(id serial, name text);
CREATE TABLE test_deleteonly_access(id serial, name text);
CREATE TABLE test_jsonb_bug(id serial NOT NULL, name text, data jsonb);
CREATE TABLE testjson(name text, data jsonb);
CREATE TABLE testarray(id serial, data character varying(250)[]);
CREATE TABLE test_empty_table(id serial, data character varying(250)[]);
CREATE TABLE test_group_by_table(id serial, name text, age integer, salary int);
-- Read limited to id, name in prest.toml; ssn and salary stay hidden (GHSA-p3g9-5vc2-f2f9).
CREATE TABLE groupby_restricted(id serial PRIMARY KEY, name text, ssn text, salary int);
CREATE TABLE prest_users(id serial, username text, password text);

-- Inserts
INSERT INTO test (name) VALUES ('prest tester');
INSERT INTO groupby_restricted(name, ssn, salary) VALUES ('alice', '123-45-6789', 1000), ('bob', '555-00-1111', 2000);
INSERT INTO "Reply" (name) VALUES ('prest tester');
INSERT INTO "TestCase" (name) VALUES ('prest tester');
INSERT INTO test (name) VALUES ('tester02');
INSERT INTO test2 (name, number) VALUES ('tester02', 2);
INSERT INTO test3 (name) VALUES ('prest');
INSERT INTO test3 (name) VALUES ('prest tester');
INSERT INTO test7 (name, surname) VALUES ('gopher', 'da silva');
INSERT INTO test_readonly_access (name) VALUES ('test01');
INSERT INTO test_write_and_delete_access (name) VALUES ('test01');
INSERT INTO test_list_only_id (name) VALUES ('test01');
INSERT INTO test_deleteonly_access (name) VALUES ('test01');
INSERT INTO test_jsonb_bug (name, data) VALUES('goku', '{"techniques": ["kamehameha", "kaioken", "genki-dama"]}');
INSERT INTO test_jsonb_bug (name, data) VALUES('goku', '{"description": "testing"}');
INSERT INTO testarray (id, data) VALUES(100, '{"Gohan","Goten"}');

INSERT INTO test_group_by_table(name, age, salary) VALUES('joao', 20, 1250);
INSERT INTO test_group_by_table(name, age, salary) VALUES('maria', 19, 3999);
INSERT INTO test_group_by_table(name, age, salary) VALUES('gopher', 20, 100);
INSERT INTO test_group_by_table(name, age, salary) VALUES('guitarra humana', 19, 3998);
INSERT INTO prest_users(username, password) VALUES('test@postgres.rest', 'e10adc3949ba59abbe56e057f20f883e');

-- Seed row and second user for the cache per-identity scoping integration
-- test (see testdata/prest_cache.toml and cache_scope_test.go). test6 is
-- otherwise unused. cache-scope-user-b has no [[access.users]] override in
-- prest_cache.toml, so it falls back to the generic (more restricted) field
-- permissions on test6 -- unlike test@postgres.rest, which is granted an
-- extra column there.
INSERT INTO test6(name, celphone) VALUES('cache-scope-test', '5551234');
INSERT INTO prest_users(username, password) VALUES('cache-scope-user-b@postgres.rest', 'e10adc3949ba59abbe56e057f20f883e');

-- Views
CREATE TABLE table_to_view(id serial, name text, celphone text);
INSERT INTO table_to_view (name, celphone) VALUES ('gopher', '8888888');
CREATE VIEW view_test AS SELECT name AS player from table_to_view;

-- Restricted join fixtures (issue #364). The tables and columns mirror the
-- issue report: department is queried, employee is joined and readable, and
-- employee_secret is write-only in prest.toml, so a join against it is refused.
CREATE TABLE employee(id serial primary key not null, name text);
CREATE TABLE department(d_id serial primary key not null, dept text not null, emp_id int references employee(id));
CREATE TABLE employee_secret(emp_id int, ssn text);
CREATE TABLE employee_badge(emp_id int, badge text);
INSERT INTO employee (name) VALUES ('gopher'), ('rustacean');
INSERT INTO department (dept, emp_id) VALUES ('Computer', 1), ('Maths', 2);
INSERT INTO employee_secret (emp_id, ssn) VALUES (1, 'ssn-top-secret-1'), (2, 'ssn-top-secret-2');
INSERT INTO employee_badge (emp_id, badge) VALUES (1, 'badge-001'), (2, 'badge-002');

-- Same table names in two schemas (GHSA-69h6-wm35-gwfh): join_api and join-api
-- expose views without ssn over the public tables, which prest.toml never
-- grants. A bare _join target must stay in the routed schema instead of
-- reaching public through search_path. join_public_only exists only in public.
CREATE TABLE join_customers(id int primary key, name text, ssn text);
CREATE TABLE join_orders(id int primary key, customer_id int, item text);
CREATE TABLE join_public_only(id int primary key, note text);
INSERT INTO join_customers (id, name, ssn) VALUES (1, 'carol', 'ssn-canary-carol');
INSERT INTO join_orders (id, customer_id, item) VALUES (1, 1, 'book');
INSERT INTO join_public_only (id, note) VALUES (1, 'note-canary-public');
-- One table whose name has dots, which Postgres also finds through search_path.
CREATE TABLE public."join_api.dotted.note"(id int primary key, note text);
INSERT INTO public."join_api.dotted.note" (id, note) VALUES (1, 'note-canary-dotted');
CREATE SCHEMA join_api;
CREATE VIEW join_api.join_customers AS SELECT id, name FROM public.join_customers;
CREATE VIEW join_api.join_orders AS SELECT id, customer_id, item FROM public.join_orders;
CREATE SCHEMA "join-api";
CREATE VIEW "join-api".join_customers AS SELECT id, name FROM public.join_customers;
CREATE VIEW "join-api".join_orders AS SELECT id, customer_id, item FROM public.join_orders;

-- Batch/number fixtures (integration/postgres/controllers/batch_numbers_test.go):
-- heterogeneous batch records prove an omitted key falls back to the column
-- DEFAULT, including a NOT NULL column (c); big and nums cover UseNumber
-- precision and numeric arrays.
CREATE TABLE batch_defaults(id serial PRIMARY KEY, a text, b text DEFAULT 'dflt', c text NOT NULL DEFAULT 'req', big bigint, nums int[]);

-- Filter values holding "$word." sequences must reach the database unchanged.
CREATE TABLE where_operator_values(id serial PRIMARY KEY, name text);

-- Writes with _returning whose statement fails in the database (unique and
-- check violations, a filter value of the wrong type) must answer 400.
CREATE TABLE returning_errors(id serial PRIMARY KEY, code text UNIQUE, qty int CHECK (qty >= 0));

-- Write-field allowlist fixtures (GHSA-h25q-9rmj-646h). role is the privilege
-- column a field-restricted caller must neither set nor see echoed back.
-- write_fields_restricted: read+write limited to id, name.
-- write_only_restricted: write+delete, no read, no fields -> any column may be
-- written, none may appear in a write response or be named by a filter.
CREATE TABLE write_fields_restricted(id serial PRIMARY KEY, name text, role text NOT NULL DEFAULT 'user');
INSERT INTO write_fields_restricted(name) VALUES ('alice');
CREATE TABLE write_only_restricted(id serial PRIMARY KEY, name text, role text NOT NULL DEFAULT 'user');
-- delete_fields_restricted: delete only, so no filter may name a column, not
-- even the listed id and name.
CREATE TABLE delete_fields_restricted(id serial PRIMARY KEY, name text, role text NOT NULL DEFAULT 'user');

-- pg.request_settings fixtures (integration/postgres/controllers/request_settings_test.go).
-- The trigger stamps every written row with the method and the /auth user of
-- the request, as an audit trigger would; the view reads the settings of the
-- request that selects it.
CREATE TABLE request_settings_audit(id serial PRIMARY KEY, note text, username text, method text);
CREATE FUNCTION request_settings_stamp() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.username := current_setting('request.jwt.claims', true)::json->'UserInfo'->>'username';
    NEW.method := current_setting('request.method', true);
    RETURN NEW;
END
$$;
CREATE TRIGGER request_settings_stamp BEFORE INSERT OR UPDATE ON request_settings_audit
    FOR EACH ROW EXECUTE FUNCTION request_settings_stamp();
CREATE VIEW request_settings_view AS SELECT
    current_setting('request.method', true) AS method,
    current_setting('request.path', true) AS path,
    current_setting('request.headers', true)::json->>'x-tenant' AS tenant,
    current_setting('request.jwt.claims', true)::json->'UserInfo'->>'username' AS username;

-- Cache + pg.request_settings fixtures (integration/suites/controllers). The
-- view filters rows on the request's tenant_id claim, standing in for an RLS
-- policy: the test role is a superuser, and superusers bypass RLS.
CREATE TABLE request_settings_tenant_rows(id serial PRIMARY KEY, tenant_id text NOT NULL, note text);
INSERT INTO request_settings_tenant_rows(tenant_id, note) VALUES ('t1', 't1 row'), ('t2', 't2 row');
CREATE VIEW request_settings_tenant_view AS
    SELECT id, tenant_id, note FROM request_settings_tenant_rows
    WHERE tenant_id = current_setting('request.jwt.claims', true)::json->>'tenant_id';

-- Writable views over relations a caller never names: a refused write must not
-- echo the inner view or base table back in its error text.
CREATE TABLE refusal_base(id serial PRIMARY KEY, name text);
CREATE VIEW refusal_hidden_filter AS SELECT * FROM refusal_base WHERE name <> 'blocked' WITH CHECK OPTION;
CREATE VIEW refusal_rw AS SELECT * FROM refusal_hidden_filter WITH CASCADED CHECK OPTION;
CREATE VIEW refusal_hidden_distinct AS SELECT DISTINCT id, name FROM refusal_base;
CREATE VIEW refusal_rw_nested AS SELECT * FROM refusal_hidden_distinct;
