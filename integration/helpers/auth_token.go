package helpers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/prest/prest/v2/integration/testutils"
	"github.com/stretchr/testify/require"
)

type loginResponse struct {
	Token string `json:"token"`
}

// LoginToken authenticates against /auth and returns the JWT.
func LoginToken(t *testing.T, baseURL, username, password string) string {
	t.Helper()
	baseURL = strings.TrimRight(baseURL, "/")
	payload, err := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})
	require.NoError(t, err)

	resp, err := http.Post(baseURL+"/auth", "application/json", bytes.NewReader(payload))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "login failed")

	var out loginResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	require.NotEmpty(t, out.Token)
	return out.Token
}

// TokenKey is the HS256 secret every auth-enabled service in the stack
// (and the in-process jwt.default tests) is configured with.
const TokenKey = "integration-test-secret-key-32b!!"

// SignToken signs claims as an HS256 JWT with TokenKey and adds nbf (one
// minute ago) and exp (one hour ahead) unless the map already sets them.
// It takes a raw map, not auth.Claims, so a test can send a token with no
// UserInfo, a numeric or object "sub", or any other shape a client may forge.
func SignToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	all := map[string]any{
		"nbf": jwt.NewNumericDate(time.Now().Add(-time.Minute)),
		"exp": jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}
	for k, v := range claims {
		all[k] = v
	}
	sig, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.HS256, Key: []byte(TokenKey)},
		(&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)
	token, err := jwt.Signed(sig).Claims(all).Serialize()
	require.NoError(t, err)
	return token
}

// DoAuthRequest sends an HTTP request with an optional Bearer token.
// If the expectedStatus is 0, the request is expected to fail.
// If the expectedStatus is not 0, the request is expected to succeed and the response body is expected to be in the expectedBody slice.
// If the expectedBody is provided, the request is expected to return the body in the expectedBody slice.
func DoAuthRequest(
	t *testing.T,
	url string,
	r interface{},
	method, token string,
	expectedStatus int,
	name string,
	expectedBody ...string) {

	t.Helper()
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	testutils.DoRequestWithHeaders(
		t, url, r, method, expectedStatus, name, headers, expectedBody...)
}

// DoAuthRequestJSON sends an authenticated request and decodes the JSON
// response into target, for assertions that need the response shape (which
// columns a restricted query returned) rather than a substring match.
func DoAuthRequestJSON(
	t *testing.T,
	url string,
	r interface{},
	method, token string,
	expectedStatus int,
	name string,
	target interface{}) {

	t.Helper()
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	testutils.DoRequestJSONWithHeaders(
		t, url, r, method, expectedStatus, name, headers, target)
}
