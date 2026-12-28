package controllers_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/prest/prest/v2/controllers"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

func TestAuthEnable(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)

	var testCases = []struct {
		description string
		url         string
		method      string
		status      int
	}{
		{"GET /auth returns MethodNotAllowed when auth is enabled", "/auth", "GET", http.StatusMethodNotAllowed},
		{"POST /auth without credentials returns Unauthorized", "/auth", "POST", http.StatusUnauthorized},
	}

	for _, tc := range testCases {
		t.Log(tc.description)
		testutils.DoRequest(t, base+tc.url, nil, tc.method, tc.status, tc.description)
	}

	var badBodies = []struct {
		description string
		body        string
		status      int
		message     string
	}{
		{
			// Truncated JSON: the login must stop at the decode error instead of
			// looking up a user with whatever was decoded before it.
			description: "POST /auth with a truncated JSON body returns Bad Request",
			body:        `{`,
			status:      http.StatusBadRequest,
			message:     "invalid request body",
		},
		{
			// A field the login body does not define: refused, not ignored.
			description: "POST /auth with an unknown field returns Bad Request",
			body:        `{"username":"test@postgres.rest","password":"123456","admin":true}`,
			status:      http.StatusBadRequest,
			message:     "invalid request body",
		},
		{
			// Empty credentials are answered without a user lookup.
			description: "POST /auth with empty credentials returns Unauthorized",
			body:        `{}`,
			status:      http.StatusUnauthorized,
		},
	}

	for _, tc := range badBodies {
		t.Log(tc.description)
		var expected []string
		if tc.message != "" {
			expected = append(expected, tc.message)
		}
		testutils.DoRequestRaw(t, base+"/auth", []byte(tc.body), http.MethodPost, tc.status,
			tc.description, nil, expected...)
	}
}

// TestLoginBodyCap: on the auth-enabled service at the default limits, POST
// /auth refuses a body over 64 KiB with 413 before it decodes it or looks up a
// user, and a normal login is answered as before.
func TestLoginBodyCap(t *testing.T) {
	t.Parallel()
	base := helpers.AuthServerURL(t)

	// A username padded so the body is 64 KiB + 1 bytes: 413 with the JSON
	// error, decided on the declared length before any decode or user lookup.
	const frame = `{"username":"","password":"x"}`
	body := `{"username":"` + strings.Repeat("a", 64<<10+1-len(frame)) + `","password":"x"}`
	require.Len(t, body, 64<<10+1)
	testutils.DoRequestRaw(t, base+"/auth", []byte(body), http.MethodPost, http.StatusRequestEntityTooLarge,
		"POST /auth with a 64 KiB + 1 body returns 413", nil, "login body exceeds 65536 bytes")

	// The seeded user still logs in: the fixed decode charge fits the default
	// in-flight budget, so a normal login is never refused.
	token := helpers.LoginToken(t, base, "test@postgres.rest", "123456")
	require.NotEmpty(t, token)
}

// TestAuthTokenTTL: the auth service runs with PREST_AUTH_TOKEN_TTL=45m, so a
// token issued by POST /auth must expire 45 minutes after it becomes valid
// instead of after the 6h default.
func TestAuthTokenTTL(t *testing.T) {
	t.Parallel()
	const jwtKey = "integration-test-secret-key-32b!!"
	token := helpers.LoginToken(t, helpers.AuthServerURL(t), "test@postgres.rest", "123456")

	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.HS256})
	require.NoError(t, err)
	var claims auth.Claims
	require.NoError(t, parsed.Claims([]byte(jwtKey), &claims))
	require.NotNil(t, claims.NotBefore)
	require.NotNil(t, claims.Expiry)
	require.Equal(t, 45*time.Minute, claims.Expiry.Time().Sub(claims.NotBefore.Time()))
}

// TestAuthCreateUser: a user stored by AuthHandler.CreateUser, which
// `prestd auth create-user` runs, logs in on the auth-enabled service. The
// test table has no name or metadata column, so CreateUser must leave them out
// when they are not set, and the mixed-case username is stored in lower case
// the way /auth looks it up.
func TestAuthCreateUser(t *testing.T) {
	t.Parallel()
	authURL := helpers.AuthServerURL(t)
	cfg := helpers.LoadTestConfig(t)
	deps := controllers.NewDepsFromConfig(cfg)
	h := controllers.NewAuthHandler(deps.Executor, deps.Dialect, deps.Auth)
	ctx := context.Background()

	// Mixed case on purpose (stored lower-cased); the unique part keeps parallel
	// tests and packages from sharing a user.
	username := "Create-User-" + helpers.UniqueName(t, "cu") + "@postgres.rest"
	user, err := h.CreateUser(ctx, controllers.NewUser{Username: username, Password: "s3cret!"})
	require.NoError(t, err)
	t.Cleanup(func() {
		sc := deps.Executor.DeleteCtx(ctx, `DELETE FROM "public"."prest_users" WHERE "username"=$1`, user.Username)
		require.NoError(t, sc.Err())
	})
	require.Equal(t, strings.ToLower(username), user.Username)
	require.NotZero(t, user.ID)

	// POST /auth on the auth-enabled service with the new credentials must
	// return a token: the stored hash is what login checks against.
	token := helpers.LoginToken(t, authURL, user.Username, "s3cret!")
	require.NotEmpty(t, token)

	_, err = h.CreateUser(ctx, controllers.NewUser{Username: username, Password: "other"})
	require.ErrorIs(t, err, controllers.ErrUserExists)
}
