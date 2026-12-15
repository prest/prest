package controllers_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests prove, through real HTTP routing and a real database, that a
// verified token's user decides what it can read, and that the response cache
// answers only after authentication and the ACL checks (GHSA-wh3g-mwxc-6g7j):
//
//   - a response cached for a token without a username is never served to a
//     request without a token;
//   - script routes are cached only after the script ACL ran;
//   - the standard "sub" claim names the user when UserInfo.username is absent,
//     and a malformed "sub" is refused;
//   - an empty entry in queries.register_admins grants nothing.
//
// Servers: prestd-cache (testdata/prest_cache.toml: auth, cache, ACL) for the
// cache tests, prestd-queries (testdata/prest_queries.toml) for the registry.
// Every test uses its own query string, because the cache rule matches on the
// path alone and two tests sharing a URL would share an entry.

const (
	idCacheTestUser = "test@postgres.rest"
	idCacheUserB    = "cache-scope-user-b@postgres.rest"
	idCacheTable    = "/prest-test/public/test6"
	idCacheScript   = "/_QUERIES/timezone/session"
)

// idResponse is one HTTP response, decoded as far as the tests need.
type idResponse struct {
	status      int
	cacheServer string
	body        []byte
}

// idGet sends a GET with an optional Bearer token. The shared helpers either
// return no response headers or match the body by substring, and these tests
// need the status, the Cache-Server header and the body of the same response.
func idGet(t *testing.T, url, token string) idResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return idResponse{status: resp.StatusCode, cacheServer: resp.Header.Get("Cache-Server"), body: body}
}

// hasColumn reports whether the first row of a 200 table response carries col.
func (r idResponse) hasColumn(t *testing.T, col string) bool {
	t.Helper()
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(r.body, &rows), "body: %s", r.body)
	require.NotEmpty(t, rows)
	_, ok := rows[0][col]
	return ok
}

// TestIdentityCache_AnonymousRefusedAfterPriming covers the cached bypass: a
// valid token that carries no username fills the cache entry, and a request
// with no token must still be refused instead of served from that entry.
func TestIdentityCache_AnonymousRefusedAfterPriming(t *testing.T) {
	t.Parallel()
	base := helpers.CacheServerURL(t)
	noUser := helpers.SignToken(t, map[string]any{})

	cases := []struct {
		description string
		url         string
	}{
		{"table route: filtered rows of test6", base + idCacheTable + "?_page=1&_page_size=11"},
		{"script route: timezone/session probe", base + idCacheScript + "?case=anonymous-after-priming"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// A token without a username reads the URL: a valid request, 200,
			// and the response is stored in the cache.
			prime := idGet(t, tc.url, noUser)
			require.Equal(t, http.StatusOK, prime.status, "priming: %s", prime.body)

			// The same token again: expected to be a cache hit (200 with
			// Cache-Server: prestd), which proves the entry exists.
			hit := idGet(t, tc.url, noUser)
			require.Equal(t, http.StatusOK, hit.status)
			require.Equal(t, "prestd", hit.cacheServer, "second call should be served from the cache")

			// The same URL with no token at all. Expected 401 and no
			// Cache-Server header: authentication is checked before the cache,
			// so the cached entry must stay out of reach.
			anon := idGet(t, tc.url, "")
			assert.Equal(t, http.StatusUnauthorized, anon.status, "anonymous request: %s", anon.body)
			assert.Empty(t, anon.cacheServer, "anonymous request must not be answered from the cache")
		})
	}
}

// TestIdentityCache_ScriptCachedAfterACL shows two things for a script route:
// an allowed user's repeat call is cached, and a user the script ACL denies
// still gets a refusal although an entry exists for the same URL.
func TestIdentityCache_ScriptCachedAfterACL(t *testing.T) {
	t.Parallel()
	base := helpers.CacheServerURL(t)
	allowed := helpers.SignToken(t, map[string]any{"UserInfo": map[string]any{"username": idCacheTestUser}})
	denied := helpers.SignToken(t, map[string]any{"UserInfo": map[string]any{"username": idCacheUserB}})
	url := base + idCacheScript + "?case=script-after-acl"

	// First call by the allowed user: 200, stored in the cache.
	first := idGet(t, url, allowed)
	require.Equal(t, http.StatusOK, first.status, "first call: %s", first.body)

	t.Run("allowed user's repeat call is a cache hit", func(t *testing.T) {
		// Expected 200 with Cache-Server: prestd. A script response cached
		// only after the ACL check passed is safe to reuse for the same user.
		again := idGet(t, url, allowed)
		assert.Equal(t, http.StatusOK, again.status)
		assert.Equal(t, "prestd", again.cacheServer)
	})

	t.Run("user denied by the script ACL is refused despite the entry", func(t *testing.T) {
		// cache-scope-user-b has an empty permission list on this script.
		// Expected 401 and no cache header: the ACL runs before the cache.
		resp := idGet(t, url, denied)
		assert.Equal(t, http.StatusUnauthorized, resp.status, "body: %s", resp.body)
		assert.Empty(t, resp.cacheServer)
	})

	t.Run("request without a token is refused", func(t *testing.T) {
		// Expected 401 and no cache header.
		resp := idGet(t, url, "")
		assert.Equal(t, http.StatusUnauthorized, resp.status)
		assert.Empty(t, resp.cacheServer)
	})
}

// TestIdentityCache_SubjectClaim covers the standard "sub" claim under
// AuthMiddleware. test@postgres.rest has an extra column (celphone) on test6
// that every other user lacks, so the column shows which identity was applied.
func TestIdentityCache_SubjectClaim(t *testing.T) {
	t.Parallel()
	base := helpers.CacheServerURL(t)
	cases := []struct {
		description  string
		claims       map[string]any
		wantStatus   int
		checkColumn  bool
		wantCelphone bool
	}{
		{
			description:  "sub alone names test@postgres.rest: 200 with celphone",
			claims:       map[string]any{"sub": idCacheTestUser},
			wantStatus:   http.StatusOK,
			checkColumn:  true,
			wantCelphone: true,
		},
		{
			description: "UserInfo.username wins over sub: 200 without celphone",
			claims: map[string]any{
				"sub":      idCacheTestUser,
				"UserInfo": map[string]any{"username": idCacheUserB},
			},
			wantStatus:  http.StatusOK,
			checkColumn: true,
		},
		{
			description: "numeric sub is accepted and names a user with no rule: 200 without celphone",
			claims:      map[string]any{"sub": 12345},
			wantStatus:  http.StatusOK,
			checkColumn: true,
		},
		{
			description: "object sub is a malformed token: 401",
			claims:      map[string]any{"sub": map[string]any{"name": idCacheTestUser}},
			wantStatus:  http.StatusUnauthorized,
		},
	}
	for i, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Distinct page size per case: its own cache entry.
			url := base + idCacheTable + "?_page=1&_page_size=" + strconv.Itoa(20+i)
			resp := idGet(t, url, helpers.SignToken(t, tc.claims))
			require.Equal(t, tc.wantStatus, resp.status, "body: %s", resp.body)
			if tc.checkColumn {
				assert.Equal(t, tc.wantCelphone, resp.hasColumn(t, "celphone"))
			}
		})
	}
}

// TestRegistry_EmptyAdminEntryGrantsNothing: testdata/prest_queries.toml lists
// "" among register_admins. A token that carries no username must not match
// that entry, while the real admin still can.
func TestRegistry_EmptyAdminEntryGrantsNothing(t *testing.T) {
	t.Parallel()
	base := helpers.QueriesServerURL(t)

	t.Run("token without a username is refused", func(t *testing.T) {
		// Expected 403: an empty username is not an administrator.
		resp := idGet(t, base+"/_QUERIES/registry", helpers.SignToken(t, map[string]any{}))
		assert.Equal(t, http.StatusForbidden, resp.status, "body: %s", resp.body)
	})

	t.Run("the configured admin is still allowed", func(t *testing.T) {
		// Expected 200: test@postgres.rest is listed by name.
		token := helpers.LoginToken(t, base, idCacheTestUser, "123456")
		resp := idGet(t, base+"/_QUERIES/registry", token)
		assert.Equal(t, http.StatusOK, resp.status, "body: %s", resp.body)
	})
}
