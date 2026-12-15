package middlewares_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/prest/prest/v2/app"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover the jwt.default path: JwtMiddleware authenticates the
// request and no AuthMiddleware sits behind it, so JwtMiddleware itself must
// hand the token's user to the ACL and the response cache
// (GHSA-wh3g-mwxc-6g7j).
//
// No server in the compose stack runs jwt.default, so the server is built in process with app.New, the production
// wiring, over the stack's Postgres. helpers.CacheServerURL is only the skip
// guard: outside the docker stack the tests skip.
//
// Config is testdata/prest_cache.toml with environment overrides. test6 rules
// there: everybody reads id and name; test@postgres.rest reads id, name and
// celphone but may only read (no delete).

const (
	jwtIDTestUser = "test@postgres.rest"
	jwtIDUserB    = "cache-scope-user-b@postgres.rest"
	jwtIDTable    = "/prest-test/public/test6"
)

// newJWTDefaultServer starts the in-process server and checks the settings the
// tests depend on, so a wrong environment cannot make them pass for the wrong
// reason. No t.Parallel in callers: t.Setenv forbids it.
func newJWTDefaultServer(t *testing.T) *httptest.Server {
	t.Helper()
	helpers.CacheServerURL(t)
	cacheDir := t.TempDir()
	t.Setenv("PREST_CONF", filepath.Join(helpers.TestdataDir(), "prest_cache.toml"))
	t.Setenv("PREST_DEBUG", "false")
	t.Setenv("PREST_JWT_DEFAULT", "true")
	t.Setenv("PREST_AUTH_ENABLED", "false")
	t.Setenv("PREST_CACHE_STORAGEPATH", cacheDir)

	cfg, err := config.Load()
	require.NoError(t, err)
	require.True(t, cfg.EnableDefaultJWT, "jwt.default must be on")
	require.False(t, cfg.Debug, "debug must be off or JWT is skipped")
	require.False(t, cfg.AuthEnabled, "auth.enabled must be off: this is the jwt.default path")
	require.True(t, cfg.Cache.Enabled, "cache must be on")
	require.True(t, cfg.AccessConf.Restrict, "access.restrict must be on")
	require.Equal(t, cacheDir, cfg.Cache.StoragePath)

	a, err := app.New(cfg)
	require.NoError(t, err)
	srv := httptest.NewServer(a.Handler)
	t.Cleanup(srv.Close)
	return srv
}

type jwtIDResponse struct {
	status      int
	cacheServer string
	body        []byte
}

func jwtIDDo(t *testing.T, method, url, token string) jwtIDResponse {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return jwtIDResponse{status: resp.StatusCode, cacheServer: resp.Header.Get("Cache-Server"), body: body}
}

func (r jwtIDResponse) hasCelphone(t *testing.T) bool {
	t.Helper()
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(r.body, &rows), "body: %s", r.body)
	require.NotEmpty(t, rows)
	_, ok := rows[0]["celphone"]
	return ok
}

func userClaims(name string) map[string]any {
	return map[string]any{"UserInfo": map[string]any{"username": name}}
}

// TestJWTDefault_PerUserRules: under jwt.default each user's own table rule
// applies, whether the token names them by UserInfo.username or by "sub".
// DELETE uses a filter that matches no row, so nothing is deleted either way.
// serial: t.Setenv via newJWTDefaultServer
func TestJWTDefault_PerUserRules(t *testing.T) {
	srv := newJWTDefaultServer(t)

	cases := []struct {
		description  string
		claims       map[string]any
		wantCelphone bool
		wantDelete   int
	}{
		{
			description:  "test@postgres.rest by UserInfo.username: reads celphone, read-only rule refuses DELETE",
			claims:       userClaims(jwtIDTestUser),
			wantCelphone: true,
			wantDelete:   http.StatusUnauthorized,
		},
		{
			description:  "test@postgres.rest by sub alone: same rules as by username",
			claims:       map[string]any{"sub": jwtIDTestUser},
			wantCelphone: true,
			wantDelete:   http.StatusUnauthorized,
		},
		{
			description: "cache-scope-user-b has no user rule: generic fields, DELETE allowed (200, no row matches)",
			claims:      userClaims(jwtIDUserB),
			wantDelete:  http.StatusOK,
		},
		{
			description: "numeric sub names a user with no rule: generic rule, DELETE allowed",
			claims:      map[string]any{"sub": 12345},
			wantDelete:  http.StatusOK,
		},
		{
			description: "token with neither UserInfo nor sub: generic rule, DELETE allowed",
			claims:      map[string]any{},
			wantDelete:  http.StatusOK,
		},
	}
	for i, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			token := helpers.SignToken(t, tc.claims)

			// Read test6 (own page size: no shared cache entry).
			// Expected 200, with celphone only for test@postgres.rest.
			read := jwtIDDo(t, http.MethodGet,
				srv.URL+jwtIDTable+"?_page=1&_page_size="+strconv.Itoa(30+i), token)
			require.Equal(t, http.StatusOK, read.status, "body: %s", read.body)
			assert.Equal(t, tc.wantCelphone, read.hasCelphone(t), "celphone column")

			// DELETE with a filter that matches no row. Expected: 401 for the
			// user whose rule is read-only, 200 for everyone on the generic rule.
			del := jwtIDDo(t, http.MethodDelete, srv.URL+jwtIDTable+"?name=no-such-row", token)
			assert.Equal(t, tc.wantDelete, del.status, "DELETE body: %s", del.body)
		})
	}
}

// TestJWTDefault_CachePerUser: the response cache is scoped by identity under
// jwt.default. A more privileged user's cached response (with celphone) must
// not reach another user or an anonymous caller on the same URL.
// serial: t.Setenv via newJWTDefaultServer
func TestJWTDefault_CachePerUser(t *testing.T) {
	srv := newJWTDefaultServer(t)
	url := srv.URL + jwtIDTable + "?_page=1&_page_size=77"
	tokenA := helpers.SignToken(t, userClaims(jwtIDTestUser))
	tokenB := helpers.SignToken(t, userClaims(jwtIDUserB))

	// First read by test@postgres.rest: 200 with celphone, stored in the cache.
	first := jwtIDDo(t, http.MethodGet, url, tokenA)
	assert.Equal(t, http.StatusOK, first.status, "body: %s", first.body)
	assert.True(t, first.hasCelphone(t), "first read should include celphone")

	t.Run("same user repeats: cache hit with celphone", func(t *testing.T) {
		// Expected 200, Cache-Server: prestd, celphone still present.
		again := jwtIDDo(t, http.MethodGet, url, tokenA)
		assert.Equal(t, http.StatusOK, again.status)
		assert.Equal(t, "prestd", again.cacheServer)
		assert.True(t, again.hasCelphone(t))
	})

	t.Run("other user reads the same URL: own response, no celphone", func(t *testing.T) {
		// Expected 200 computed for user-b: no celphone, not from the cache.
		resp := jwtIDDo(t, http.MethodGet, url, tokenB)
		assert.Equal(t, http.StatusOK, resp.status)
		assert.Empty(t, resp.cacheServer, "must not be served from another user's entry")
		assert.False(t, resp.hasCelphone(t), "celphone belongs to test@postgres.rest only")
	})

	t.Run("request without a token is refused", func(t *testing.T) {
		// Expected 401, never the cached response.
		resp := jwtIDDo(t, http.MethodGet, url, "")
		assert.Equal(t, http.StatusUnauthorized, resp.status)
		assert.Empty(t, resp.cacheServer)
	})
}
