package app_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/app"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/controllers"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/plugins"
	"github.com/prest/prest/v2/router"
)

const routeTestJWTKey = "route-test-secret-key-0123456789-ab"

// parseRecorder counts every call that parses a request body or reaches the
// database, so a test can prove an oversize body never got that far.
type parseRecorder struct {
	*queryRegistryAdapter
	calls atomic.Int32
}

func (p *parseRecorder) ParseInsertRequest(r *http.Request) (string, string, []interface{}, error) {
	p.calls.Add(1)
	return p.queryRegistryAdapter.ParseInsertRequest(r)
}

func (p *parseRecorder) ParseBatchInsertRequest(r *http.Request) (string, string, []interface{}, error) {
	p.calls.Add(1)
	return p.queryRegistryAdapter.ParseBatchInsertRequest(r)
}

func (p *parseRecorder) SetByRequest(r *http.Request, id int) (string, []interface{}, error) {
	p.calls.Add(1)
	return p.queryRegistryAdapter.SetByRequest(r, id)
}

var _ adapters.QueryRegistry = (*parseRecorder)(nil)

// routeTestConfig builds an in-process config with tiny body limits and the
// query registry admin routes on, so every body-reading route is registered.
func routeTestConfig(t *testing.T, maxBody int64, auth bool) (*config.Prest, *parseRecorder) {
	t.Helper()
	db, _ := newDBAdapter(t)
	rec := &parseRecorder{queryRegistryAdapter: &queryRegistryAdapter{dbAdapter: db}}
	cfg := &config.Prest{
		Adapter:                  rec,
		PGDatabase:               "prest",
		HTTPMaxBodyBytes:         maxBody,
		HTTPMaxInflightBodyBytes: maxBody,
		HTTPReadTimeout:          5,
		HTTPMaxBatchRecords:      config.DefaultHTTPMaxBatchRecords,
		QueriesConf: config.QueriesConf{
			RegisterEnabled: true,
			Storage:         config.QueriesStorageDatabase,
		},
	}
	if auth {
		cfg.AuthEnabled = true
		cfg.AuthSchema = "public"
		cfg.AuthTable = "prest_users"
		cfg.JWTKey = routeTestJWTKey
		cfg.JWTAlgo = "HS256"
		cfg.EnableDefaultJWT = true
	}
	return cfg, rec
}

func routeTestToken(t *testing.T) string {
	t.Helper()
	sig, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.HS256, Key: []byte(routeTestJWTKey)},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)
	token, err := jwt.Signed(sig).Claims(map[string]any{
		"nbf": jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		"exp": jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).Serialize()
	require.NoError(t, err)
	return token
}

type routeRequest struct {
	method  string
	path    string
	body    string
	chunked bool
	token   string
}

func (rr routeRequest) do(h http.Handler) *httptest.ResponseRecorder {
	var body io.Reader = strings.NewReader(rr.body)
	if rr.chunked {
		// A plain io.Reader hides the length, so the request has no Content-Length.
		body = io.MultiReader(strings.NewReader(rr.body))
	}
	req := httptest.NewRequest(rr.method, rr.path, body)
	req.Header.Set("Content-Type", "application/json")
	if rr.token != "" {
		req.Header.Set("Authorization", "Bearer "+rr.token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// oversizeBody is a JSON object a little larger than limit bytes.
func oversizeBody(limit int) string {
	return `{"pad":"` + strings.Repeat("a", limit) + `"}`
}

func TestRouteOversize(t *testing.T) {
	t.Parallel()
	const limit = 1024

	cases := []struct {
		description string
		auth        bool
		withToken   bool
		req         routeRequest
		want        int
		parseCalls  bool
	}{
		{
			description: "auth disabled: oversize insert answers 413 before the adapter parses it",
			req:         routeRequest{method: http.MethodPost, path: "/prest/public/test"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth disabled: oversize batch insert answers 413",
			req:         routeRequest{method: http.MethodPost, path: "/batch/prest/public/test"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth disabled: oversize PUT update answers 413",
			req:         routeRequest{method: http.MethodPut, path: "/prest/public/test?id=1"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth disabled: oversize PATCH update answers 413",
			req:         routeRequest{method: http.MethodPatch, path: "/prest/public/test?id=1"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth disabled: oversize MCP JSON-RPC call answers 413",
			req:         routeRequest{method: http.MethodPost, path: "/_mcp"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth disabled: oversize plugin call answers 413",
			req:         routeRequest{method: http.MethodPost, path: "/_PLUGIN/x/y"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth disabled: oversize registry create answers 413",
			req:         routeRequest{method: http.MethodPost, path: "/_QUERIES/registry"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth disabled: oversize chunked insert (no Content-Length) answers 413",
			req:         routeRequest{method: http.MethodPost, path: "/prest/public/test", chunked: true},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth enabled: oversize POST /auth answers 413, not 401",
			auth:        true,
			req:         routeRequest{method: http.MethodPost, path: "/auth"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth enabled: oversize insert with a valid token answers 413",
			auth:        true,
			withToken:   true,
			req:         routeRequest{method: http.MethodPost, path: "/prest/public/test"},
			want:        http.StatusRequestEntityTooLarge,
		},
		{
			description: "auth enabled: oversize chunked insert without a token answers 401",
			auth:        true,
			req:         routeRequest{method: http.MethodPost, path: "/prest/public/test", chunked: true},
			want:        http.StatusUnauthorized,
		},
	}

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			cfg, rec := routeTestConfig(t, limit, tc.auth)
			if tc.auth {
				// The /auth table migration runs at startup when auth is on.
				cfg.AuthMigrateOnStartup = false
			}
			got, err := app.New(cfg)
			require.NoError(t, err)

			tc.req.body = oversizeBody(2 * limit)
			if tc.withToken {
				tc.req.token = routeTestToken(t)
			}
			w := tc.req.do(got.Handler)

			assert.Equal(t, tc.want, w.Code, w.Body.String())
			if tc.want == http.StatusRequestEntityTooLarge {
				assert.Contains(t, w.Body.String(), `"error"`)
			}
			assert.Zero(t, rec.calls.Load(), "an oversize body must not reach a body parser")
		})
	}
}

// TestRouteOversizeEveryBodyRoute walks the real router and sends every route
// that can take a body through App.Handler with an oversize body; a route
// added later without the cap fails here.
func TestRouteOversizeEveryBodyRoute(t *testing.T) {
	t.Parallel()
	const limit = 1024

	cfg, rec := routeTestConfig(t, limit, true)
	got, err := app.New(cfg)
	require.NoError(t, err)

	deps := controllers.NewDepsFromConfig(cfg)
	h := controllers.NewHandlers(deps, cfg)
	plg := plugins.New(cfg)
	walked := mux.NewRouter().StrictSlash(true)
	router.RegisterRoutes(walked, cfg, h,
		middlewares.NewCRUDStack(cfg, plg),
		middlewares.NewQueryStack(cfg, middlewares.ScriptPermsFromAdapter(cfg.Adapter)),
		middlewares.NewAdminQueryStack(cfg), plg)

	type target struct{ method, path string }
	var targets []target
	require.NoError(t, walked.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		tmpl, err := route.GetPathTemplate()
		if err != nil {
			return nil
		}
		methods, err := route.GetMethods()
		if err != nil {
			methods = []string{http.MethodPost}
		}
		path := tmpl
		for strings.Contains(path, "{") {
			open := strings.Index(path, "{")
			end := strings.Index(path, "}")
			path = path[:open] + "x" + path[end+1:]
		}
		for _, m := range methods {
			switch m {
			case http.MethodPost, http.MethodPut, http.MethodPatch:
				targets = append(targets, target{m, path})
			}
		}
		return nil
	}))

	paths := map[string]bool{}
	for _, tg := range targets {
		paths[tg.path] = true
	}
	for _, must := range []string{"/auth", "/_mcp", "/batch/x/x/x"} {
		require.True(t, paths[must], "router walk is missing %s: %v", must, paths)
	}

	token := routeTestToken(t)
	for _, tg := range targets {
		t.Run(tg.method+" "+tg.path, func(t *testing.T) {
			w := routeRequest{
				method: tg.method, path: tg.path, token: token,
				body: oversizeBody(2 * limit),
			}.do(got.Handler)
			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		})
	}
	assert.Zero(t, rec.calls.Load())
}

// valueDenseBody is {"a":[{},{},...]} of about n bytes: few bytes, many
// decoded values, so the byte cap passes but the decoded size is large.
func valueDenseBody(n int) string {
	return `{"a":[` + strings.Repeat("{},", n/3) + `{}]}`
}

func manyKeysBody(keys int) string {
	var b strings.Builder
	b.WriteString("{")
	for i := 0; i < keys; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"k` + strconv.Itoa(i) + `":1`)
	}
	b.WriteString("}")
	return b.String()
}

// TestRouteCharge charges the in-flight budget through the real adapters:
// the decode of a body under the byte cap is itself charged, so a value-dense
// body or a record with too many keys is refused with 413 on the app path.
// Serial: stubs the package-level Postgres connect function.
func TestRouteCharge(t *testing.T) {
	const mib = 1 << 20
	stubPostgresFallbackConnect(t)

	cfg := connectablePrest("prest")
	cfg.HTTPMaxBodyBytes = mib
	cfg.HTTPMaxInflightBodyBytes = mib
	cfg.HTTPReadTimeout = 5
	cfg.HTTPMaxBatchRecords = config.DefaultHTTPMaxBatchRecords
	got, err := app.New(cfg)
	require.NoError(t, err)

	mcpFilters := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"prest.select_table",` +
		`"arguments":{"database":"prest","schema":"public","table":"test","filters":` +
		valueDenseBody(600<<10) + `}}}`

	cases := []struct {
		description string
		req         routeRequest
		wantMessage string
	}{
		{
			description: "insert with a 600 KiB value-dense body is refused: its decoded size exceeds the 1 MiB budget",
			req:         routeRequest{method: http.MethodPost, path: "/prest/public/test", body: valueDenseBody(600 << 10)},
			wantMessage: "request body is too large to process",
		},
		{
			description: "MCP tools/call with 600 KiB of value-dense filters is refused for the same reason",
			req:         routeRequest{method: http.MethodPost, path: "/_mcp", body: mcpFilters},
			wantMessage: "request body is too large to process",
		},
		{
			description: "insert with 4097 keys is refused by the column cap",
			req:         routeRequest{method: http.MethodPost, path: "/prest/public/test", body: manyKeysBody(4097)},
			wantMessage: "record exceeds the limit of 4096 columns",
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			require.Less(t, len(tc.req.body), mib, "the body must pass the byte cap")
			w := tc.req.do(got.Handler)
			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), tc.wantMessage)
		})
	}
}

// TestRouteRenderReserve proves through App.Handler that a body-carrying
// request with a non-JSON renderer reserves its render memory once the body
// has arrived, and is refused before any SQL when the budget cannot cover it.
func TestRouteRenderReserve(t *testing.T) {
	t.Parallel()
	const smallInsert = `{"mock":"a"}`
	path := "/prest/public/test?_renderer=xml"

	t.Run("4 MiB budget: an xml insert is refused with 413 and the adapter is never called", func(t *testing.T) {
		cfg, rec := routeTestConfig(t, 1<<20, false)
		cfg.HTTPMaxInflightBodyBytes = 4 << 20
		got, err := app.New(cfg)
		require.NoError(t, err)

		w := routeRequest{method: http.MethodPost, path: path, body: smallInsert}.do(got.Handler)

		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "request body is too large to process")
		assert.Zero(t, rec.calls.Load(), "the insert must not be parsed or run when the reserve is refused")
	})

	t.Run("default budget: the same small xml insert is rendered as XML", func(t *testing.T) {
		cfg, rec := routeTestConfig(t, 1<<20, false)
		cfg.HTTPMaxInflightBodyBytes = config.DefaultHTTPMaxInflightBodyBytes
		rec.queryRegistryAdapter.dbAdapter.Mock.AddItem([]byte(`{"id":1,"name":"a"}`), nil, false)
		got, err := app.New(cfg)
		require.NoError(t, err)

		w := routeRequest{method: http.MethodPost, path: path, body: smallInsert}.do(got.Handler)

		assert.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		assert.Contains(t, w.Header().Get("Content-Type"), "xml")
		assert.Empty(t, w.Header().Get("Prest-Renderer-Fallback"))
		assert.Contains(t, w.Body.String(), "<")
	})
}
