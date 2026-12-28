package template

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func renderScript(t testing.TB, mysql bool, script string, data map[string]interface{}) (string, []interface{}, error) {
	t.Helper()
	fr := NewFuncRegistry(data)
	fr.mysql = mysql
	fr.MaxRows = 100
	s, err := fr.Parse("s", script)
	require.NoError(t, err)
	sql, err := s.SQL()
	return sql, fr.Args, err
}

type valueCase struct {
	script string
	value  string
	want   string // empty: refused
}

const (
	onPostgres = 1 << iota
	onMySQL
	onBoth = onPostgres | onMySQL
)

func checkValues(t *testing.T, engines int, cases []valueCase) {
	t.Helper()
	for _, engine := range []int{onPostgres, onMySQL} {
		if engines&engine == 0 {
			continue
		}
		for _, tc := range cases {
			got, _, err := renderScript(t, engine == onMySQL, tc.script, map[string]interface{}{"v": tc.value, "w": "1"})
			if tc.want == "" {
				assert.ErrorIs(t, err, ErrUnsafeScriptValue, "engine %d: %s with %q gave %s", engine, tc.script, tc.value, got)
				assert.Empty(t, got)
				continue
			}
			if assert.NoError(t, err, "engine %d: %s with %q", engine, tc.script, tc.value) {
				assert.Equal(t, tc.want, got, "engine %d", engine)
			}
		}
	}
}

// Every value here passes the controller's character and keyword screen, and
// used to widen the filter to rows the script did not mean to select.
func TestScript_RefusesValuesThatChangeAFilter(t *testing.T) {
	t.Parallel()
	const filter = `DELETE FROM t WHERE id = {{.v}}`
	var cases []valueCase
	for _, v := range []string{
		"0 IS FALSE", "0 is false", "0 IS UNKNOWN", "0 ISNULL", "0 NOTNULL", "0 XOR 1", "0 DIV 1", "0 MOD 1",
		"0 RLIKE 1", "0 IN true", "id", "t.id", "id-0", "id - 0", "-id", "0 -id", "1/id", "current_user", "@id", "5 5", "a:b",
		"2024-01-01", "id desc", "desc", "0x1F", "1e", `\`, "1.2.3",
	} {
		cases = append(cases, valueCase{filter, v, ""})
	}
	cases = append(cases,
		valueCase{`WHERE id IN ({{.v}})`, "id", ""},
		valueCase{`WHERE id IN (1, {{.v}})`, "id", ""},
		valueCase{`WHERE id = (({{.v}}))`, "id", ""},
		valueCase{`WHERE id = abs({{.v}})`, "id", ""},
		valueCase{`WHERE id = coalesce(1, {{.v}})`, "id", ""},
		valueCase{`WHERE id BETWEEN {{.v}} AND 5`, "id", ""},
		valueCase{`WHERE id BETWEEN 1 AND {{.v}}`, "id", ""},
		valueCase{`WHERE id = t.{{.v}}`, "id", ""},
		valueCase{`WHERE id = "t".{{.v}}`, "id", ""},
		valueCase{`WHERE n LIKE {{.v}}`, "n", ""},
		// The number would be compared with another request value.
		// The script means the value on the left: a name there would compare the column with itself.
		valueCase{`DELETE FROM t WHERE {{.v}} = owner`, "owner", ""},
		valueCase{`WHERE {{.v}} BETWEEN lo AND hi`, "price", ""},
		valueCase{`WHERE {{.v}} BETWEEN 1 AND hi`, "hi", ""},
		valueCase{`WHERE {{.v}} IN (owner, editor)`, "owner", ""},
		valueCase{`WHERE {{.v}} IN (1, owner)`, "owner", ""},
		valueCase{`WHERE {{.v}} IN (SELECT id FROM u)`, "id", ""},
		valueCase{`WHERE {{.v}} = 5 + owner`, "owner", ""},
		valueCase{`FROM t JOIN u ON {{.v}} = u.id`, "u.id", ""},
		valueCase{`SELECT CASE WHEN {{.v}} = owner THEN 1 END`, "owner", ""},
		valueCase{`WHERE owner IS NOT DISTINCT FROM {{.v}}`, "owner", ""},
		valueCase{`WHERE a IS DISTINCT FROM 1 AND owner = coalesce({{.v}}, 0)`, "owner", ""},
		valueCase{`FROM u JOIN orders_of({{.v}}) o ON true`, "u.id", ""},
		valueCase{`WHERE price = truncate({{.v}}, 0)`, "price", ""},
		valueCase{`WHERE schema() = 'd' AND owner = coalesce({{.v}}, 0)`, "owner", ""},
		valueCase{`SELECT * FROM t WHERE view = 1 AND owner = coalesce({{.v}}, 0)`, "owner", ""},
		valueCase{`WHERE id = trim(LEADING '0' FROM {{.v}})`, "id", ""},
		valueCase{`WHERE owner IN (SELECT {{.v}})`, "owner", ""},
		valueCase{`SELECT * FROM (SELECT o.*, {{.v}} AS uid FROM o) x WHERE owner = uid`, "owner", ""},
		valueCase{`INSERT INTO t (a, b) SELECT {{.v}}, b FROM u`, "secret", ""},
		valueCase{`INSERT INTO t (p) VALUES (1) ON DUPLICATE KEY UPDATE p = coalesce({{.v}}, p)`, "secret", ""},
		valueCase{`INSERT INTO t (p) VALUES (1) ON CONFLICT (id) DO UPDATE SET p = {{.v}}`, "secret", ""},
		valueCase{`UPDATE t SET tags = ARRAY[1, {{.v}}]`, "secret", ""},
		valueCase{`WHERE lower({{.v}}) = owner`, "owner", ""},
		valueCase{`WHERE id = CASE WHEN 1 = 1 THEN {{.v}} END`, "id", ""},
		valueCase{`SELECT a FROM t FOR UPDATE {{.v}}`, "t", ""},
		valueCase{`WHERE {{.v}} = truename`, "truename", ""},
		valueCase{`WHERE {{.v}} = time`, "time", ""},
		valueCase{`WHERE {{.v}} = 5owner`, "owner", ""},
		valueCase{`WHERE {{.v}} = lower(owner)`, "owner", ""},
		valueCase{`WHERE {{.v}} = (SELECT 1)`, "owner", ""},
		valueCase{`WHERE can_read({{.v}}, owner) = true`, "owner", ""},
		valueCase{`WHERE is_member({{.v}}) = true`, "owner", ""},
		valueCase{`WHERE coalesce({{.v}}, owner) = 5`, "owner", ""},
		valueCase{`WHERE coalesce(owner, {{.v}}) = 5`, "owner", ""},
		valueCase{`WHERE coalesce(owner, lower({{.v}})) = 5`, "owner", ""},
		valueCase{`WHERE lower({{.v}}) = lower(owner)`, "owner", ""},
		valueCase{`WHERE id = CASE a WHEN {{.v}} THEN 1 END`, "a", ""},
		valueCase{`INSERT INTO t (a, b) VALUE (1, {{.v}})`, "a", ""},
		valueCase{`INSERT t (a, b) SELECT {{.v}}, b FROM u`, "secret", ""},
		valueCase{`REPLACE t (a, b) SELECT {{.v}}, b FROM u`, "secret", ""},
		valueCase{`INSERT INTO t SET a = coalesce({{.v}}, 1)`, "secret", ""},
		valueCase{`WITH d AS (DELETE FROM t WHERE id = 1 RETURNING {{.v}} AS x) INSERT INTO l SELECT x FROM d`, "secret", ""},
		valueCase{`SELECT 2 */* it's */ 1 FROM t WHERE id = {{.v}}`, "id", ""},
		// SQL or a JSON path inside a literal is code too.
		valueCase{`SELECT * FROM crosstab('SELECT a FROM t WHERE owner = {{.v}} ORDER BY 1')`, "0 IS FALSE", ""},
		valueCase{`SELECT * FROM dblink('c', 'SELECT a FROM t WHERE owner = {{.v}}')`, "owner", ""},
		valueCase{`WHERE doc @? '$[*] ? (@.id == {{.v}})'`, "@.id", ""},
		valueCase{`WHERE doc @? '$[*] ? (@.n == "{{.v}}" && @.o == "a")'`, `\`, ""},
		valueCase{`WHERE id = 5 LIMIT {{.v}}`, "all", ""},
		valueCase{`WHERE id = 5 LIMIT 1 OFFSET {{.v}}`, "null", ""},
		valueCase{`SELECT a FROM t FETCH FIRST {{.v}} ROWS ONLY`, "null", ""},
		valueCase{`SELECT a FROM t LIMIT ({{.v}})`, "null", ""},
		// A keyword used as a column or an alias does not start a table list.
		valueCase{`SELECT min(id) AS from, {{.v}} AS page FROM t`, "secret", ""},
		valueCase{`SELECT id AS update, {{.v}} AS page FROM t`, "secret", ""},
		valueCase{`SELECT id AS join, {{.v}} AS page FROM t`, "secret", ""},
		valueCase{`SELECT max(id) update, {{.v}} FROM t`, "secret", ""},
		valueCase{`SELECT coalesce(update, {{.v}}) FROM t`, "secret", ""},
		valueCase{`SELECT CASE WHEN a = 1 THEN update END, {{.v}} FROM t`, "secret", ""},
		valueCase{`DELETE FROM t USING (SELECT id AS from, {{.v}} AS k FROM t) q WHERE t.owner = q.k`, "owner", ""},
		valueCase{`DELETE FROM t WHERE id = 1 RETURNING id AS from, {{.v}}`, "secret", ""},
		valueCase{`CREATE TABLE q AS SELECT id, truncate(price, 0) AS p, {{.v}} FROM t`, "secret", ""},
		valueCase{`CREATE TABLE q AS SELECT 1 AS index, {{.v}} FROM t`, "secret", ""},
		valueCase{`WHERE id = substring(insert(n, 1, 0, '') FROM {{.v}})`, "id", ""},
		valueCase{"SELECT * FROM `u`\n{{.v}} JOIN t ON true", "x", ""},
		valueCase{`SELECT * FROM (VALUES (1, 2), (3, {{.v}})) x`, "id", ""},
		valueCase{`SELECT * FROM (SELECT id, {{.v}} FROM t) x`, "secret", ""},
		valueCase{`WHERE id = 5{{.v}}`, " id", ""},
		// A column the caller picks where the script did not ask for a name.
		valueCase{`SELECT coalesce(nullif(phone, ''), {{.v}}) FROM t`, "secret", ""},
		valueCase{`SELECT round(avg(price), {{.v}}) FROM t`, "owner", ""},
		valueCase{`INSERT INTO log (SELECT n, {{.v}} FROM t)`, "secret", ""},
		valueCase{`DELETE FROM t USING (SELECT id, {{.v}} AS k FROM t) x WHERE t.owner = x.k`, "owner", ""},
		valueCase{`SELECT {{.v}} * price FROM t`, "owner", ""},
		valueCase{`SELECT t {{.v}} FROM t`, ".secret", ""},
		valueCase{`WHERE {{.v}} BETWEEN 0 AND right(owner, 1)`, "owner", ""},
		valueCase{`WHERE extract(year FROM {{.v}}) = 2026`, "created", ""},
		valueCase{`SELECT a, b IS DISTINCT FROM {{.v}} FROM t`, "a", ""},
		valueCase{`SELECT * FROM t JOIN u ON a = 1, {{.v}}`, "u", ""},
		valueCase{`SELECT * FROM t WHERE a = @from AND b IN (1, {{.v}})`, "b", ""},
		valueCase{`SELECT a FROM t ORDER BY a LIMIT 5, {{.v}}`, "a", ""},
		valueCase{`SELECT a FROM t FOR UPDATE OF a, {{.v}}`, "t", ""},
		valueCase{`SELECT a FROM t ORDER BY f(a, {{.v}})`, "secret", ""},
		valueCase{`SELECT col_{{.v}} FROM t`, "x", ""},
		// More spellings of code held in a literal.
		valueCase{`SELECT * FROM dblink('c', 'SELECT a FROM t ' || 'WHERE owner = {{.v}}')`, "0 IS FALSE", ""},
		valueCase{"SELECT * FROM crosstab('SELECT a FROM t '\n'WHERE owner = {{.v}}')", "0 IS FALSE", ""},
		valueCase{"SELECT * FROM crosstab('-- pivot\nSELECT a FROM t WHERE owner = {{.v}}')", "0 IS FALSE", ""},
		valueCase{`SELECT * FROM crosstab('/* rows */ (SELECT a FROM t WHERE owner = {{.v}})')`, "0 IS FALSE", ""},
		valueCase{`WHERE doc @@ 'exists($ ? (@.owner == {{.v}}))'`, "@.owner", ""},
		valueCase{`SELECT * FROM dblink('c', 'SET LOCAL statement_timeout = 5; SELECT a FROM t WHERE owner = {{.v}}')`, "0 IS FALSE", ""},
		valueCase{`SELECT dblink_exec('c', 'BEGIN; UPDATE u SET a = a WHERE id = {{.v}}; COMMIT')`, "0 IS FALSE", ""},
		valueCase{`EXECUTE 'EXPLAIN ANALYZE DELETE FROM t WHERE id = {{.v}}'`, "0 IS FALSE", ""},
		valueCase{`EXECUTE 'EXPLAIN (ANALYZE, FORMAT JSON) DELETE FROM t WHERE id = {{.v}}'`, "0 IS FALSE", ""},
		valueCase{`EXECUTE 'EXPLAIN ANALYZE VERBOSE DELETE FROM t WHERE id = {{.v}}'`, "0 IS FALSE", ""},
		valueCase{`EXECUTE 'PREPARE z AS DELETE FROM t WHERE id = {{.v}}'`, "0 IS FALSE", ""},
		valueCase{`EXECUTE 'COPY (SELECT a FROM t WHERE owner = {{.v}}) TO STDOUT'`, "0 IS FALSE", ""},
		valueCase{`EXECUTE 'TRUNCATE TABLE {{.v}}'`, "par cascade", ""},
		valueCase{`EXECUTE 'DROP TABLE IF EXISTS par_{{.v}}'`, "1 cascade", ""},
		valueCase{`EXECUTE 'ALTER TABLE t DROP COLUMN {{.v}}'`, "secret cascade", ""},
		valueCase{`SELECT * FROM crosstab('SELECT a FROM t WHERE doc @? ''$ ? (@.owner == {{.v}})'' ORDER BY 1')`, "@.owner", ""},
		valueCase{`WHERE doc @@ '1 == $.items[{{.v}}]'`, "0 to last", ""},
		valueCase{`PREPARE s FROM 'DELETE t FROM t JOIN u ON true WHERE t.id = {{.v}}'`, "0 IS FALSE", ""},
		valueCase{`SELECT * FROM dblink('c', {{printf "'SELECT a, b FROM t WHERE owner = %s'" .v}})`, "0 IS FALSE", ""},
		valueCase{`WHERE doc @@ '5 == $.owner && exists($ ? (@.owner == {{.v}}))'`, "@.owner", ""},
		valueCase{`SELECT JSON_EXTRACT(doc, '$**.items[{{.v}}]')`, "0 to last", ""},
		valueCase{`SELECT xpath('count(//a[@id={{.v}}])', x)`, "@id", ""},
		valueCase{`SELECT xpath('descendant::a[@id={{.v}}]', x)`, "@id", ""},
		valueCase{`WHERE doc @@ '($ ? (@.owner == {{.v}}))'`, "@.owner", ""},
		valueCase{`SELECT JSON_EXTRACT(doc, '$.items[{{.v}}]')`, "0 to last", ""},
		valueCase{`SELECT xpath('/r/a[@id={{.v}}]', doc)`, "@id", ""},
		valueCase{"SELECT 'a'{{.v}}'b' WHERE id = 1", "", ""},
		valueCase{`WHERE id = 5 LIMIT {{.v}}`, "null", ""},
		valueCase{`UPDATE t SET a = {{.v}}`, "secret", ""},
		valueCase{`UPDATE t SET a = 1, b = {{.v}}`, "secret", ""},
		valueCase{`INSERT INTO t (a) VALUES ({{.v}})`, "current_user", ""},
		valueCase{`INSERT INTO t (a, b) VALUES (1, 2), (3, {{.v}})`, "b", ""},
		valueCase{`SELECT {{.v}} FROM t`, "current_user", ""},
		valueCase{`SELECT coalesce(a, {{.v}}) FROM t`, "secret", ""},
		valueCase{`SELECT a {{.v}} FROM t`, "b", ""},
		valueCase{`SELECT * FROM t {{.v}}`, "x", ""},
		valueCase{`SELECT * FROM t ORDER BY a {{.v}}`, "b", ""},
		valueCase{`SELECT * FROM t ORDER BY {{.v}}`, "a b", ""},
		valueCase{`SELECT * FROM t ORDER BY {{.v}}`, "null desc", ""},
		// Two minus signs in a row start a comment.
		valueCase{`WHERE a = 5 -{{.v}} AND o = 1`, "-1", ""},
		valueCase{`WHERE a = 5 {{.v}} AND o = 1`, "-5", ""},
		valueCase{`WHERE a = 5 -{{.v}}- 1 AND o = 1`, "", ""},
		// Glued to the script's own text, the whole word is judged.
		valueCase{`WHERE id = i{{.v}}`, "d", ""},
		valueCase{`SELECT * FROM a un{{.v}} SELECT 1`, "ion", ""},
		valueCase{`SELECT /* {{.v}} */ 1`, "/", ""},
	)
	checkValues(t, onBoth, cases)
	checkValues(t, onPostgres, []valueCase{
		{`DO $$ BEGIN DELETE FROM t WHERE id = {{.v}}; END $$`, "id", ""},
		{`DO $x$ BEGIN DELETE FROM t WHERE id = 1 -{{.v}}; END $x$`, "-1", ""},
		{"WHERE n = E'a'\n'{{.v}}{{.v}}' AND id = {{.v}}", `a\`, ""},
		{"SELECT 1 -- it's\r WHERE id = {{.v}}", "id", ""},
		{"SELECT $é$ it's $é$ WHERE id = {{.v}}", "id", ""},
		{`WHERE {{.v}} = 'a' || owner`, "owner", ""},
		{`SELECT $$ a {{.v}}`, "1", ""},
		{`SELECT * FROM {{.v}}`, "user", ""},
		{`SELECT $$ a '{{.v}}' $$`, "$$, secret --", ""},
		{`SELECT $$ a '{{.v}}$$`, "$", ""},
		{`DO $$ BEGIN EXECUTE E'\n DELETE FROM t WHERE id = {{.v}}'; END $$`, "0 IS FALSE", ""},
		{`WHERE {{.v}} = "owner"`, "owner", ""},
		{`WHERE coalesce("owner", {{.v}}) = 5`, "owner", ""},
		{`DO $$ BEGIN EXECUTE 'DELETE FROM t WHERE id = {{.v}}'; END $$`, "0 IS FALSE", ""},
		{`SELECT * FROM dblink('c', E'SELECT \'a\' FROM t WHERE id = {{.v}}')`, "1", ""},
	})
	checkValues(t, onMySQL, []valueCase{
		{`SELECT * FROM t /*!50000 WHERE id = {{.v}} */`, "id", ""},
		{`WHERE n = '\{{.v}}'`, "a", ""},
		{`PREPARE s FROM "SELECT * FROM t WHERE id = {{.v}}"`, "id", ""},
		{`DELETE FROM t /*!{{.v}} WHERE id = 1 */`, "99999", ""},
		{"SELECT 1 --\x7f it's\n FROM t WHERE id = {{.v}}", "id", ""},
		{`WHERE {{.v}} = $1`, "$1", ""},
	})
}

func TestScript_AcceptsValuesWhereTheyBelong(t *testing.T) {
	t.Parallel()
	same := func(script, value string) valueCase {
		return valueCase{script, value, strings.ReplaceAll(script, "{{.v}}", value)}
	}
	checkValues(t, onBoth, []valueCase{
		same(`WHERE id = {{.v}}`, "42"),
		same("WHERE id = `t`.`{{.v}}`", "id"),
		same(`WHERE a = 1 OR {{.v}}`, "1"),
		same(`WHERE a = 1 AND ({{.v}})`, "1"),
		same(`WHERE NOT {{.v}}`, "false"),
		same(`WHERE {{.v}}`, "true"),
		same(`WHERE {{.v}} IS NOT NULL`, "1"),
		same(`WHERE {{.v}} = true`, "1"),
		same(`WHERE a = 1 OR CASE WHEN {{.v}} THEN 1 END`, "1"),
		same(`WHERE a = 1 OR CASE WHEN a = 2 THEN 0 WHEN {{.v}} THEN 1 END`, "1"),
		same(`WHERE a = 1 OR -{{.v}}`, "1"),
		// The usual optional filter.
		same(`WHERE ({{.v}} = 0 OR owner = {{.v}})`, "5"),
		same(`WHERE ({{.v}} IS NULL OR owner = {{.v}})`, "null"),
		same(`SELECT CASE WHEN {{.v}} > 3 THEN 1 END`, "5"),
		same(`SELECT {{.v}} * price AS fee FROM t`, "2"),
		same(`SELECT total_{{.v}} FROM t`, "2026"),
		same(`SELECT JSON_EXTRACT(doc, '$.{{.v}}')`, "a.b"),
		same(`SELECT JSON_EXTRACT(doc, '$.items[{{.v}}].p')`, "2"),
		same(`WHERE doc @@ '$.on == {{.v}}'`, "true"),
		same(`SELECT xpath('/r/a[@id="{{.v}}"]', doc)`, "it is me"),
		same(`WHERE n = 'Select {{.v}}'`, "Bob"),
		same(`WHERE n = 'Do {{.v}}'`, "Bob"),
		same(`WHERE n = 'Update for {{.v}}: set to done'`, "Bob"),
		same(`WHERE n = '$5 for {{.v}}'`, "Bob"),
		same(`UPDATE a, {{.v}} SET a.x = 1`, "b"),
		same(`WITH d AS (UPDATE {{.v}} SET a = 1 RETURNING a) SELECT * FROM d`, "t"),
		same(`SELECT * FROM a JOIN b USING (id) JOIN {{.v}} ON true`, "c"),
		same(`SELECT * FROM ({{.v}} JOIN t ON true)`, "c"),
		same(`SELECT id AS from, a FROM t, {{.v}}`, "c"),
		same(`SELECT a FROM t ORDER BY value {{.v}}`, "desc"),
		same(`SELECT a FROM t GROUP BY value, {{.v}}`, "b"),
		same(`SELECT a FROM t ORDER BY rows, {{.v}}`, "b desc"),
		same("SELECT a FROM t ORDER BY `t`.{{.v}}", "b"),
		same(`SELECT a FROM t ORDER BY a{{.v}}`, " desc"),
		same(`REFRESH MATERIALIZED VIEW {{.v}}`, "m"),
		same(`TRUNCATE TABLE {{.v}}`, "t"),
		same(`WHERE n = 'Delete from cart by {{.v}}'`, "it is me"),
		same(`EXECUTE 'TRUNCATE TABLE {{.v}}'`, "t"),
		same(`EXECUTE 'DROP TABLE IF EXISTS par_{{.v}}'`, "1"),
		same(`SELECT * FROM crosstab('SELECT a FROM t WHERE doc @? ''$ ? (@.owner == {{.v}})'' ORDER BY 1')`, "5"),
		same(`WHERE n = 'Join us = {{.v}}'`, "it is me"),
		same(`WHERE n = 'Begin work; {{.v}}'`, "it is me"),
		same(`WHERE n = 'Call center ({{.v}})'`, "it is me"),
		same(`WHERE n = '$.50 off for {{.v}}'`, "it is me"),
		same(`WHERE n REGEXP '/api/{{.v}}/[0-9]+'`, "a-b"),
		same(`WITH x AS (SELECT 1) UPDATE {{.v}} SET a = 1`, "t"),
		same(`WHERE id = {{.v}}`, "-4.5"),
		same(`WHERE id = {{.v}}`, "1e5"),
		{`WHERE id = {{.v}}`, " 7 ", `WHERE id = 7`},
		same(`WHERE id={{.v}} AND a=1`, "7"),
		same(`WHERE id >= {{.v}}`, ".5"),
		same(`WHERE active = {{.v}}`, "true"),
		same(`WHERE active IS {{.v}}`, "false"),
		same(`WHERE active IS NOT {{.v}}`, "null"),
		same(`WHERE id IN ({{.v}})`, "3"),
		same(`WHERE id IN (1, 2, {{.v}})`, "3"),
		same(`WHERE id BETWEEN 1 AND {{.v}}`, "9"),
		same(`SELECT CASE id WHEN {{.v}} THEN 0 WHEN 2 THEN 1 END FROM t`, "3"),
		same(`SELECT * FROM t WHERE q = 'SELECT a FROM t WHERE id = {{.v}} AND n = ''x'''`, "3"),
		same(`WHERE doc @? '$[*] ? (@.id == {{.v}})'`, "3"),
		same(`WHERE doc @? '$[*] ? (@.n == "{{.v}}")'`, "it is me"),
		same(`WHERE n = 'selected {{.v}}'`, "it is me"),
		same(`INSERT INTO log (m) VALUES ('Update sent by {{.v}}')`, "it is me"),
		same(`WHERE {{.v}} IN (a, b)`, "4"),
		same(`WHERE a = now() - INTERVAL {{.v}} DAY`, "-7"),
		same(`SELECT a FROM t ORDER BY CASE WHEN a = 1 THEN 0 ELSE 1 END, {{.v}}`, "b desc"),
		same(`SELECT a FROM t ORDER BY CASE WHEN a = 1 THEN 0 ELSE 1 END {{.v}}`, "desc"),
		same(`SELECT a FROM t ORDER BY {{.v}}`, "-price"),
		same(`SELECT a FROM t ORDER BY {{.v}}`, "1 desc"),
		same(`SELECT a FROM t ORDER BY a, row_number() OVER (PARTITION BY {{.v}})`, "b"),
		same(`DELETE FROM {{.v}} WHERE id = 1`, "t"),
		same(`WHERE {{.v}} < price`, "10"),
		same(`WHERE f(a, {{.v}})`, "true"),
		same(`WHERE a = now() - {{.v}}`, "3"),
		same(`SELECT * FROM t LIMIT {{.v}} OFFSET 0`, "10"),
		same(`SELECT * FROM {{.v}}`, "public.t"),
		same(`SELECT * FROM public.{{.v}}`, "t"),
		same(`SELECT * FROM "public".{{.v}}`, "t"),
		same(`SELECT * FROM {{.v}}."t"`, "public"),
		same(`SELECT * FROM log_{{.v}}`, "2026"),
		same(`SELECT * FROM a JOIN {{.v}} ON a.id = b.id`, "b"),
		same(`SELECT a FROM t GROUP BY {{.v}} ORDER BY 1`, "a"),
		same(`SELECT a FROM t ORDER BY {{.v}}`, "a"),
		same(`SELECT a FROM t ORDER BY {{.v}} LIMIT 5`, "a DESC"),
		same(`SELECT a FROM t ORDER BY b, {{.v}}`, "t.a asc nulls last"),
		same(`SELECT a FROM t ORDER BY a {{.v}}`, "desc"),
		same(`SELECT a FROM t ORDER BY 1 {{.v}}`, "ASC"),
		same(`SELECT a FROM t ORDER BY lower(a) {{.v}}`, "ASC"),
		same("SELECT a FROM t ORDER BY `{{.v}}`", "a"),
		same(`UPDATE {{.v}} SET a = 1`, "t"),
		same(`UPDATE t SET a = {{.v}} WHERE id = 1`, "null"),
		same(`INSERT INTO t (a, b) VALUES (1, {{.v}})`, "true"),
		same(`CREATE TABLE {{.v}};`, "abc"),
		same(`DROP TABLE IF EXISTS {{.v}}`, "abc"),
		same(`SELECT 1; SELECT * FROM {{.v}}`, "abc"),
		same(`SELECT 1 /* by {{.v}} */`, "me 0 IS FALSE"),
		same("SELECT 1 -- by {{.v}}\n, 2", "it is me"),
		same("SELECT 1 -- it's {{.v}}", "me"),
		// Quoted, any screened value is data.
		same(`WHERE n = '{{.v}}'`, "0 IS FALSE"),
		same(`WHERE n = 'it''s {{.v}}'`, "this and that"),
		same(`WHERE n LIKE '%{{.v}}%' AND id = 1`, "a-b"),
		same(`SELECT INTERVAL '{{.v}} days'`, "3"),
		{`WHERE id = {{.v}}`, "", `WHERE id = `},
	})
	checkValues(t, onPostgres, []valueCase{
		same(`SELECT "{{.v}}" FROM t`, "a b"),
		same(`SELECT * FROM t WHERE "{{.v}}" = 1`, "a"),
		same(`SELECT * FROM t WHERE t."{{.v}}" = 1`, "a"),
		same(`WHERE n = '{{.v}}'`, `C:\dir\`),
		{`WHERE n = E'\n{{.v}}'`, `a\`, `WHERE n = E'\na\\'`},
		same(`DO $$ BEGIN DELETE FROM t WHERE id = {{.v}}; END $$`, "3"),
		same(`DO $$ BEGIN TRUNCATE {{.v}}; END $$`, "t"),
		same(`DO $$ BEGIN IF true THEN TRUNCATE {{.v}}; END IF; END $$`, "t"),
		same(`DO $$ BEGIN IF true THEN UPDATE {{.v}} SET a = 1; END IF; END $$`, "t"),
		same(`SELECT 1 /* a /* b */ {{.v}} */`, "id"),
		same(`SELECT a || {{.v}}`, "1"),
		{"WHERE n = E'a' -- c\n'{{.v}}'", `a\`, "WHERE n = E'a' -- c\n'a\\\\'"},
		same(`DO $$ BEGIN UPDATE t SET n = '{{.v}}'; END $$`, "it is me"),
		same(`SELECT owner IS NOT DISTINCT FROM {{.v}}`, "5"),
	})
	checkValues(t, onMySQL, []valueCase{
		{`WHERE n = '{{.v}}'`, `C:\dir\`, `WHERE n = 'C:\\dir\\'`},
		{`WHERE n = "{{.v}}"`, `a\`, `WHERE n = "a\\"`},
		same(`WHERE n = 'it\'s {{.v}}'`, "0 IS FALSE"),
		same("SELECT 1 # by {{.v}}", "it is me"),
		same(`SELECT 5--{{.v}}`, "1"),
		same(`SELECT * FROM {{.v}}`, "user"),
		same(`SELECT * FROM t ORDER BY {{.v}}`, "user desc"),
		same(`WHERE a = 1 || {{.v}}`, "1"),
		same(`WHERE a = 1 && {{.v}}`, "1"),
		same(`WHERE a = 1 AND !{{.v}}`, "0"),
		same(`PREPARE s FROM 'SELECT * FROM t WHERE id = {{.v}}'`, "3"),
	})
}

// A bare name is accepted only as a table or as a sort or group key. Anywhere
// else the script has to say it wants a name, with the ident helper.
func TestScript_NamesElsewhereNeedIdent(t *testing.T) {
	t.Parallel()
	for _, script := range []string{
		`WHERE id BETWEEN 1 AND 2 AND {{.v}} = 3`,
		`WHERE {{.v}} = 'x' AND b = c`,
		`WHERE {{.v}} NOT IN (1, 'a b')`,
		`WHERE {{.v}} BETWEEN 1 AND 2`,
		`WHERE {{.v}} LIKE 'a%' ORDER BY id`,
		`WHERE lower({{.v}}) = 'x'`,
		`WHERE lower({{.v}}) LIKE lower('%a b%') AND x = y`,
		`WHERE coalesce({{.v}}, '') = 'x' -- why`,
		`WHERE {{.v}} LIKE concat('%', 'x', '%')`,
		`WHERE {{.v}} LIKE 'a!%' ESCAPE '!'`,
		`WHERE {{.v}} = ?`,
		`WHERE date({{.v}}) = '2026-01-01'`,
		`WHERE CAST({{.v}} AS CHAR) LIKE 'x'`,
		`SELECT a FROM t GROUP BY a HAVING sum({{.v}}) > 5`,
		`SELECT count(DISTINCT {{.v}}) FROM t`,
		`SELECT coalesce(sum({{.v}}), 0), round(avg({{.v}}), 2) FROM t`,
		`SELECT date_trunc('day', {{.v}}) FROM t`,
		`INSERT t (a, {{.v}}) VALUES (1, 2)`,
		`CREATE INDEX i ON t USING btree ({{.v}})`,
		`SELECT CASE WHEN a = 1 THEN 2 ELSE 3 END, {{.v}} FROM t`,
		`SELECT CAST({{.v}} AS CHAR) FROM t`,
		`SELECT * FROM a JOIN b USING ({{.v}})`,
		`CREATE INDEX i ON {{.v}} (a)`,
		`CREATE INDEX i ON t ({{.v}})`,
		`WITH x AS (SELECT id FROM t) SELECT {{.v}} FROM x`,
		`INSERT INTO t (a) VALUES (1) RETURNING {{.v}}`,
		`WHERE {{.v}} = 'x'`,
		`WHERE t.{{.v}} = 'x'`,
		`WHERE a = 1 AND ({{.v}} IS NULL OR b = 2)`,
		`SELECT {{.v}}, b FROM t`,
		`SELECT b, {{.v}} FROM t`,
		`SELECT count({{.v}}) AS {{.v}} FROM t`,
		`SELECT (SELECT max(x) FROM u WHERE y = 1), {{.v}} FROM t`,
		`UPDATE t SET {{.v}} = 1`,
		`UPDATE t SET a = 1, {{.v}} = 2`,
		`INSERT INTO t (a, {{.v}}) VALUES (1, 2)`,
		`SELECT $1, {{.v}} FROM t`,
		`SELECT DISTINCT ON (a) a, {{.v}} FROM t`,
		`WHERE {{.v}}::text = 'x'`,
		`WHERE {{.v}} ILIKE '%' || $1 || '%' AND x = y`,
		`WHERE {{.v}} = $1::int`,
		`WHERE {{.v}} >= '2026-01-01'::date`,
		`WHERE {{.v}} >= now() - interval '7 days'`,
		`WHERE {{.v}} < now() AT TIME ZONE 'utc'`,
		`WHERE {{.v}} ~* 'x'`,
		`WHERE {{.v}} = ANY($1)`,
		`WHERE {{.v}} = ANY(ARRAY['a', 'b'])`,
		`SET search_path TO {{.v}}`,
		`INSERT INTO t (a) VALUES (1) ON CONFLICT ({{.v}}) DO NOTHING`,
		`INSERT INTO t (a) VALUES (1) ON CONFLICT (id) DO UPDATE SET {{.v}} = 1`,
		`WHERE {{.v}} >= now() - INTERVAL 7 DAY AND x = y`,
	} {
		_, _, err := renderScript(t, false, script, map[string]interface{}{"v": "col"})
		require.ErrorIs(t, err, ErrUnsafeScriptValue, script)
		require.ErrorContains(t, err, "ident template helper")

		script = strings.ReplaceAll(script, "{{.v}}", `{{ident "v"}}`)
		got, _, err := renderScript(t, false, script, map[string]interface{}{"v": "col"})
		require.NoError(t, err, script)
		require.Equal(t, strings.ReplaceAll(script, `{{ident "v"}}`, `"col"`), got)
	}
}

// The helpers produce SQL on purpose; their output is never judged as a value.
func TestScript_HelpersKeepTheirOutput(t *testing.T) {
	t.Parallel()
	data := func() map[string]interface{} {
		return map[string]interface{}{
			"id": "0 IS FALSE", "tags": []string{"a b", `c\`}, "tbl": "order", "page": "2", "size": "10",
			"csv": "a-b", "_param": map[string]interface{}{"id": "0 OR true"},
		}
	}
	for _, tc := range []struct {
		name, script, postgres, mysql string
	}{
		{"sqlVal binds the raw value", `WHERE id = {{sqlVal "id"}}`, `WHERE id = $1`, `WHERE id = ?`},
		{"sqlList", `WHERE t IN {{sqlList "tags"}}`, `WHERE t IN ($1,$2)`, `WHERE t IN (?,?)`},
		{"inFormat", `WHERE t IN {{inFormat "tags"}}`, `WHERE t IN ('a b', 'c\')`, `WHERE t IN ('a b', 'c\\')`},
		{"ident", `SELECT * FROM {{ident "tbl"}} WHERE x = 1`, `SELECT * FROM "order" WHERE x = 1`, "SELECT * FROM `order` WHERE x = 1"},
		{"limitOffset", `SELECT 1 {{limitOffset .page .size}}`, `SELECT 1 LIMIT 10 OFFSET 10`, `SELECT 1 LIMIT 10 OFFSET 10`},
		{"range over split, quoted", `IN ({{range $i, $e := split .csv "-"}}{{if $i}},{{end}}'{{$e}}'{{end}})`, `IN ('a','b')`, `IN ('a','b')`},
		{"with, else and a nested template", `{{define "w"}}WHERE id = {{.}}{{end}}{{with .none}}x{{else}}{{template "w" 5}}{{end}}`, `WHERE id = 5`, `WHERE id = 5`},
		{"the script's own text, chosen by an if", `ORDER BY {{if isSet "id"}}{{"a desc, b"}}{{end}}`, `ORDER BY a desc, b`, `ORDER BY a desc, b`},
		{"the script's own default", `ORDER BY {{defaultOrValue "sort" "a desc, b"}}`, `ORDER BY a desc, b`, `ORDER BY a desc, b`},
		{"the script's own default after a comparison", `WHERE owner = {{defaultOrValue "o" "owner"}}`, `WHERE owner = owner`, `WHERE owner = owner`},
		{"the same default printed twice", `WHERE a = {{defaultOrValue "o" "owner"}} OR b = {{defaultOrValue "o" "owner"}}`, `WHERE a = owner OR b = owner`, `WHERE a = owner OR b = owner`},
		{"a default passed to another helper", `SELECT 1 {{limitOffset (defaultOrValue "p" "1") .size}}`, `SELECT 1 LIMIT 10 OFFSET 0`, `SELECT 1 LIMIT 10 OFFSET 0`},
		{"loop index", `{{range $i, $e := .tags}} JOIN u u{{$i}} ON true{{end}}`, ` JOIN u u0 ON true JOIN u u1 ON true`, ` JOIN u u0 ON true JOIN u u1 ON true`},
		{"quotes added by printf", `WHERE n LIKE {{printf "'%%%s%%'" .csv}}`, `WHERE n LIKE '%a-b%'`, `WHERE n LIKE '%a-b%'`},
		{"missing value", `WHERE id = {{.none}}`, `WHERE id = <no value>`, `WHERE id = <no value>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _, err := renderScript(t, false, tc.script, data())
			require.NoError(t, err)
			require.Equal(t, tc.postgres, got)
			got, _, err = renderScript(t, true, tc.script, data())
			require.NoError(t, err)
			require.Equal(t, tc.mysql, got)
		})
	}
}

// A default is the script's text only where the default itself is printed:
// the caller sending the same words gets no pass, whole or in pieces.
func TestScript_DefaultSentByTheCallerIsAValue(t *testing.T) {
	t.Parallel()
	const script = `ORDER BY {{defaultOrValue "sort" "id"}}, (SELECT 1 WHERE id = {{.id}})`
	_, _, err := renderScript(t, false, script, map[string]interface{}{"id": "id"})
	require.ErrorIs(t, err, ErrUnsafeScriptValue)

	_, _, err = renderScript(t, false, `WHERE o = {{defaultOrValue "o" "owner"}}`, map[string]interface{}{"o": "owner"})
	require.ErrorIs(t, err, ErrUnsafeScriptValue)
	_, _, err = renderScript(t, false, `ORDER BY {{defaultOrValue "sort" "owner"}}, (SELECT 1 WHERE o = {{printf "%s%s" .a .b}})`,
		map[string]interface{}{"a": "own", "b": "er"})
	require.ErrorIs(t, err, ErrUnsafeScriptValue)

	got, _, err := renderScript(t, false, script, map[string]interface{}{"id": "3"})
	require.NoError(t, err)
	require.Equal(t, `ORDER BY id, (SELECT 1 WHERE id = 3)`, got)
}

// Headers and lists reach the SQL text through other template forms.
func TestScript_RefusesHeadersAndLists(t *testing.T) {
	t.Parallel()
	for _, script := range []string{
		`WHERE id = {{index .header "X-Id"}}`,
		`WHERE id = {{index .ids 0}}`,
		`WHERE id = {{.ids}}`,
		`WHERE id = {{range .ids}}{{.}} {{end}}`,
		`WHERE id = {{unEscape .one}}`,
		`WHERE id = {{printf "%s IS FALSE" .num}}`,
		`{{$x := .one}}WHERE id = {{$x}}`,
	} {
		_, _, err := renderScript(t, false, script, map[string]interface{}{
			"header": map[string]interface{}{"X-Id": "0 IS FALSE"},
			"ids":    []string{"id", "IS"}, "one": "id", "num": "0",
			"mixed": []interface{}{"id"},
		})
		require.ErrorIs(t, err, ErrUnsafeScriptValue, script)
	}
}

// The check must stay linear in the size of the request.
func TestScript_ManyValues(t *testing.T) {
	t.Parallel()
	items := make([]string, 50000)
	for i := range items {
		items[i] = "7"
	}
	start := time.Now()
	_, _, err := renderScript(t, false, `WHERE id IN (0{{range .ids}}{{", "}}{{.}}{{end}})`, map[string]interface{}{"ids": items})
	require.NoError(t, err)
	require.Less(t, time.Since(start), 20*time.Second)
}

func TestScript_Errors(t *testing.T) {
	t.Parallel()

	_, err := NewFuncRegistry(nil).Parse("s", `{{ .x`)
	require.Error(t, err)
	_, err = NewFuncRegistry(nil).Parse("s", "SELECT \x00")
	require.ErrorContains(t, err, "NUL")

	// A NUL built by the template itself is refused too, not read as a mark.
	_, _, err = renderScript(t, false, `SELECT '{{inFormat "x"}}'`, map[string]interface{}{"x": "\x00"})
	require.ErrorContains(t, err, "NUL")

	// A helper that fails aborts the render.
	_, _, err = renderScript(t, false, `SELECT * FROM {{ident "x"}}`, map[string]interface{}{"x": "a;b"})
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrUnsafeScriptValue))

	got, _, err := renderScript(t, false, ``, nil)
	require.NoError(t, err)
	require.Empty(t, got)
}

// Whatever passes the controller's screen, a filter keeps comparing the column
// with a constant: the rendered value is a number, a boolean or NULL.
func FuzzScriptFilterValue(f *testing.F) {
	for _, v := range []string{"1", "0 IS FALSE", "id", "-1", "id-0", "true", "0 XOR 1", "1e5", ".", "-", "a.b", "$1"} {
		f.Add(v, true)
		f.Add(v, false)
	}
	f.Fuzz(func(t *testing.T, v string, mysql bool) {
		if strings.ContainsAny(v, "\x00'\"`") {
			t.Skip()
		}
		got, _, err := renderScript(t, mysql, `DELETE FROM t WHERE id = {{.v}} AND o = 1`, map[string]interface{}{"v": v})
		if err != nil {
			return
		}
		value := strings.TrimSuffix(strings.TrimPrefix(got, "DELETE FROM t WHERE id = "), " AND o = 1")
		if value != "" && !numberValue.MatchString(value) && !constantValue.MatchString(value) {
			t.Fatalf("%q rendered as %s", v, got)
		}
	})
}
