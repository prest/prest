package requestquery_test

import (
	"net/http"
	"net/url"
	"regexp"
	"testing"

	"github.com/prest/prest/v2/access"
	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/mysql"
	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/requestquery"
)

// joinEngine is one adapter's pure join builder and request-column lister.
// The adapters are built with New only: no Connect, DB or Ping is called, so
// no database is opened.
type joinEngine struct {
	name    string
	builder adapters.RequestQueryBuilder
	lister  adapters.RequestColumnsLister
	target  *regexp.Regexp
}

func joinEngines(t testing.TB) []joinEngine {
	pg := postgres.New(&config.Prest{})
	my := mysql.New(&config.Prest{})
	engines := []joinEngine{
		{name: "postgres", target: regexp.MustCompile(`JOIN "([^"]*)"(?:\."([^"]*)")? ON `)},
		{name: "mysql", target: regexp.MustCompile("JOIN `([^`]*)`(?:\\.`([^`]*)`)? ON ")},
	}
	for i, a := range []adapters.Adapter{pg, my} {
		lister, ok := a.(adapters.RequestColumnsLister)
		if !ok {
			t.Fatalf("%s adapter does not list request columns", engines[i].name)
		}
		engines[i].builder = a
		engines[i].lister = lister
	}
	return engines
}

// FuzzJoinTargetSchemaMatchesSQL pins F2: for any _join values the read path
// accepts, every JOIN the engine emits is schema-qualified, and its schema and
// table are the ones RequestColumns reports for that clause (a blank schema
// defaulted to the request schema, as controllers/read_fields.go does), so the
// reserved-schema decision on the target is the decision on the SQL.
func FuzzJoinTargetSchemaMatchesSQL(f *testing.F) {
	f.Add("inner:pg_catalog.pg_class:test.id:$eq:pg_class.oid", "", "public")
	f.Add("inner:pg_class:test.id:$eq:pg_class.oid", "", "public")
	f.Add("inner:pg_class:test.id:$eq:pg_class.oid", "", "pg_catalog")
	f.Add("left:PG_CATALOG.x:t.a:$eq:x.b", "", "public")
	f.Add("inner:a.b.c:test.id:$eq:c.id", "", "public")
	f.Add("inner:information_schema.tables:t.a:$eq:tables.b", "left:mysql.user:t.a:$eq:user.b", "app")
	f.Add("inner:performance_schema.threads:t.a:$eq:threads.b", "", "")
	f.Add("inner:x:t.a:$eq:x.b", "", "sch-ema")
	f.Add("inner:x:t.a:$eq:x.b", "inner:_timescaledb_catalog.y:t.a:$eq:y.b", "SYS")
	engines := joinEngines(f)
	f.Fuzz(func(t *testing.T, join1, join2, schema string) {
		// The controller rejects a path schema that is not a safe segment
		// before it builds joins (controllers/helpers.go validatePathSegments).
		if schema != "" && !ident.IsSafeSegment(schema) {
			t.Skip()
		}
		q := url.Values{}
		for _, j := range []string{join1, join2} {
			if j != "" {
				q.Add("_join", j)
			}
		}
		r, err := http.NewRequest(http.MethodGet, "/db/"+schema+"/test?"+q.Encode(), nil)
		if err != nil {
			t.Skip()
		}
		for _, e := range engines {
			values, err := requestquery.JoinFromRequest(e.builder, r, schema)
			if err != nil {
				continue
			}
			cols, err := e.lister.RequestColumns(r)
			if err != nil {
				t.Fatalf("%s: RequestColumns: %v", e.name, err)
			}
			if len(values) != len(cols.JoinTargets) {
				t.Fatalf("%s: %d JOINs but %d join targets (%q, %+v)", e.name, len(values), len(cols.JoinTargets), values, cols.JoinTargets)
			}
			for i, v := range values {
				m := e.target.FindStringSubmatch(v)
				if m == nil || m[2] == "" {
					t.Fatalf("%s: JOIN without a schema qualifier: %q", e.name, v)
				}
				sqlSchema, sqlTable := m[1], m[2]
				target := cols.JoinTargets[i]
				if target.Schema == "" {
					target.Schema = schema
				}
				if target.Table != sqlTable || target.Schema != sqlSchema {
					t.Fatalf("%s: SQL joins %q.%q but the target is %q.%q (%q)", e.name, sqlSchema, sqlTable, target.Schema, target.Table, v)
				}
				if access.SystemSchema(sqlSchema) != access.SystemSchema(target.Schema) {
					t.Fatalf("%s: reserved-schema decision differs for %q and %q", e.name, sqlSchema, target.Schema)
				}
			}
		}
	})
}
