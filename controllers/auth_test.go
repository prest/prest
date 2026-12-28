package controllers

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/prest/prest/v2/adapters/mockgen"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/middlewares"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
	"go.uber.org/mock/gomock"
	"golang.org/x/crypto/bcrypt"
)

const testAuthJWTKey = "test-jwt-hmac-secret-key-32bytes"

func testAuthHandler() *AuthHandler {
	return NewAuthHandler(nil, pgDialect{}, AuthConfig{
		Schema:   "public",
		Table:    "prest_users",
		Username: "username",
		Password: "password",
		Encrypt:  "MD5",
	})
}

func testAuthConfig() AuthConfig {
	return AuthConfig{
		AuthType: "body",
		JWTKey:   testAuthJWTKey,
		Schema:   "public",
		Table:    "prest_users",
		Username: "username",
		Password: "password",
		Encrypt:  "MD5",
	}
}

// pgDialect and mysqlDialect stand in for the adapters' Dialect implementations.
type pgDialect struct{}

func (pgDialect) QuoteIdentifier(name string) (string, error) { return ident.Quote(name) }
func (pgDialect) Placeholder(n int) string                    { return fmt.Sprintf("$%d", n) }

type mysqlDialect struct{}

func (mysqlDialect) QuoteIdentifier(name string) (string, error) {
	if !ident.IsValid(name) {
		return "", fmt.Errorf("invalid identifier: %s", name)
	}
	return "`" + strings.ReplaceAll(name, ".", "`.`") + "`", nil
}
func (mysqlDialect) Placeholder(int) string { return "?" }

func mustQuery(t *testing.T) func(string, error) string {
	return func(q string, err error) string {
		t.Helper()
		require.NoError(t, err)
		return q
	}
}

func md5Hex(s string) string {
	return fmt.Sprintf("%x", md5.Sum([]byte(s)))
}

func Test_getSelectQuery(t *testing.T) {
	t.Parallel()

	expected := `SELECT * FROM "public"."prest_users" WHERE "username"=$1 AND "password"=$2 LIMIT 1`
	query := mustQuery(t)(testAuthHandler().selectQuery())

	if query != expected {
		t.Errorf("expected query: %s, got: %s", expected, query)
	}
}

func Test_legacyDigest(t *testing.T) {
	t.Parallel()

	h := testAuthHandler()
	pwd := "123456"
	enc, err := h.legacyDigest(pwd)
	require.NoError(t, err)

	md5Enc := fmt.Sprintf("%x", md5.Sum([]byte(pwd)))
	if enc != md5Enc {
		t.Errorf("expected encrypted password to be: %s, got: %s", enc, md5Enc)
	}

	h.cfg.Encrypt = "SHA1"
	enc, err = h.legacyDigest(pwd)
	require.NoError(t, err)

	sha1Enc := fmt.Sprintf("%x", sha1.Sum([]byte(pwd)))
	if enc != sha1Enc {
		t.Errorf("expected encrypted password to be: %s, got: %s", enc, sha1Enc)
	}
}

func Test_legacyDigest_unknownAlgorithm(t *testing.T) {
	t.Parallel()

	h := testAuthHandler()
	h.cfg.Encrypt = "PLAINTEXT"
	_, err := h.legacyDigest("secret")
	require.ErrorIs(t, err, ErrUnknownEncryptAlgorithm)
}

func TestHashPassword(t *testing.T) {
	t.Parallel()

	hash, err := HashPassword("secret")
	require.NoError(t, err)
	require.NoError(t, bcrypt.CompareHashAndPassword([]byte(hash), []byte("secret")))
}

func TestAuthHandler_Login_BodySuccess(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)
	expectedQuery := mustQuery(t)(testAuthHandler().selectQuery())

	executor.EXPECT().
		Query(expectedQuery, "alice", md5Hex("secret")).
		Return(sc)
	sc.EXPECT().Err().Return(nil)
	sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
		u, ok := dest.(*auth.User)
		require.True(t, ok)
		*u = auth.User{ID: 1, Username: "alice", Name: "Alice"}
		return 1, nil
	})

	h := NewAuthHandler(executor, pgDialect{}, testAuthConfig())
	body := bytes.NewBufferString(`{"username":"Alice","password":"secret"}`)
	req := httptest.NewRequest(http.MethodPost, "/auth", body)
	rec := httptest.NewRecorder()

	h.Login(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp Response
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotEmpty(t, resp.Token)
	require.Equal(t, "alice", resp.LoggedUser.(map[string]interface{})["username"])

	parsed, err := jwt.ParseSigned(resp.Token, []jose.SignatureAlgorithm{jose.HS256})
	require.NoError(t, err)
	var claims auth.Claims
	require.NoError(t, parsed.Claims([]byte(testAuthJWTKey), &claims))
	require.Equal(t, "alice", claims.UserInfo.Username)
}

func TestAuthHandler_Login_BodyUserNotFound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)

	executor.EXPECT().
		Query(gomock.Any(), "nobody", gomock.Any()).
		Return(sc)
	sc.EXPECT().Err().Return(nil)
	sc.EXPECT().Scan(gomock.Any()).Return(0, nil)

	h := NewAuthHandler(executor, pgDialect{}, testAuthConfig())
	body := bytes.NewBufferString(`{"username":"nobody","password":"wrong"}`)
	req := httptest.NewRequest(http.MethodPost, "/auth", body)
	rec := httptest.NewRecorder()

	h.Login(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), unf)
}

func TestAuthHandler_Login_BodyQueryError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)

	executor.EXPECT().Query(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
	sc.EXPECT().Err().Return(fmt.Errorf("db down")).Times(2)

	h := NewAuthHandler(executor, pgDialect{}, testAuthConfig())
	body := bytes.NewBufferString(`{"username":"alice","password":"secret"}`)
	req := httptest.NewRequest(http.MethodPost, "/auth", body)
	rec := httptest.NewRecorder()

	h.Login(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), "authentication failed")
	require.NotContains(t, rec.Body.String(), "db down")
}

// A connection failure during login answers 503 without leaking host:port.
func TestAuthHandler_Login_DatabaseUnavailable(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)
	executor.EXPECT().Query(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc)
	sc.EXPECT().Err().Return(dialError()).Times(2)

	h := NewAuthHandler(executor, pgDialect{}, testAuthConfig())
	body := bytes.NewBufferString(`{"username":"alice","password":"secret"}`)
	rec := httptest.NewRecorder()
	h.Login(rec, httptest.NewRequest(http.MethodPost, "/auth", body))

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "database unavailable")
	requireNoAddressLeak(t, rec.Body.String())
}

func TestAuthHandler_Login_BasicMissingCredentials(t *testing.T) {
	t.Parallel()

	h := NewAuthHandler(nil, pgDialect{}, AuthConfig{AuthType: "basic"})
	req := httptest.NewRequest(http.MethodPost, "/auth", nil)
	rec := httptest.NewRecorder()

	h.Login(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), unf)
}

func TestAuthHandler_Login_BasicSuccess(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)

	executor.EXPECT().
		Query(gomock.Any(), "bob", md5Hex("pass")).
		Return(sc)
	sc.EXPECT().Err().Return(nil)
	sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
		u := dest.(*auth.User)
		*u = auth.User{ID: 2, Username: "bob"}
		return 1, nil
	})

	cfg := testAuthConfig()
	cfg.AuthType = "basic"
	h := NewAuthHandler(executor, pgDialect{}, cfg)

	req := httptest.NewRequest(http.MethodPost, "/auth", nil)
	req.SetBasicAuth("Bob", "pass")
	rec := httptest.NewRecorder()

	h.Login(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp Response
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotEmpty(t, resp.Token)
}

func TestAuthHandler_token(t *testing.T) {
	t.Parallel()

	h := NewAuthHandler(nil, pgDialect{}, AuthConfig{JWTKey: testAuthJWTKey})
	user := auth.User{ID: 9, Username: "jwt-user", Name: "JWT User"}

	token, err := h.token(user)
	require.NoError(t, err)
	require.NotEmpty(t, token)

	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.HS256})
	require.NoError(t, err)

	var claims auth.Claims
	require.NoError(t, parsed.Claims([]byte(testAuthJWTKey), &claims))
	require.Equal(t, user.ID, claims.UserInfo.ID)
	require.Equal(t, user.Username, claims.UserInfo.Username)
	require.NotNil(t, claims.Expiry)
	require.NotNil(t, claims.NotBefore)

	sig, err := jose.ParseSignedCompact(token, []jose.SignatureAlgorithm{jose.HS256})
	require.NoError(t, err)
	require.Equal(t, "HS256", string(sig.Signatures[0].Header.Algorithm))
}

func TestAuthHandler_tokenExpiry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ttl  time.Duration
		want time.Duration
	}{
		{name: "configured ttl", ttl: 15 * time.Minute, want: 15 * time.Minute},
		{name: "long ttl", ttl: 72 * time.Hour, want: 72 * time.Hour},
		{name: "zero falls back to default", ttl: 0, want: config.DefaultAuthTokenTTL},
		{name: "negative falls back to default", ttl: -time.Minute, want: config.DefaultAuthTokenTTL},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := NewAuthHandler(nil, pgDialect{}, AuthConfig{JWTKey: testAuthJWTKey, TokenTTL: tc.ttl})
			token, err := h.token(auth.User{Username: "jwt-user"})
			require.NoError(t, err)

			parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.HS256})
			require.NoError(t, err)
			var claims auth.Claims
			require.NoError(t, parsed.Claims([]byte(testAuthJWTKey), &claims))
			require.NotNil(t, claims.NotBefore)
			require.NotNil(t, claims.Expiry)
			require.Equal(t, tc.want, claims.Expiry.Time().Sub(claims.NotBefore.Time()))
		})
	}
}

func TestAuthHandler_tokenWrapsSerializeError(t *testing.T) {
	t.Parallel()

	h := NewAuthHandler(nil, pgDialect{}, AuthConfig{JWTKey: "too-short"})
	_, err := h.token(auth.User{Username: "jwt-user"})

	require.ErrorIs(t, err, jose.ErrInvalidKeySize)
	require.ErrorContains(t, err, "serialize JWT")
}

func Test_getSelectQueryByUsername(t *testing.T) {
	t.Parallel()

	expected := `SELECT * FROM "public"."prest_users" WHERE "username"=$1 LIMIT 1`
	query := testAuthHandler()
	query.cfg.Encrypt = "bcrypt"
	require.Equal(t, expected, mustQuery(t)(query.selectQueryByUsername()))
}

func TestAuthHandler_basicPasswordCheck_bcryptLegacyMD5Stored(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)
	cfg := testAuthConfig()
	cfg.Encrypt = "bcrypt"
	h := NewAuthHandler(executor, pgDialect{}, cfg)

	executor.EXPECT().
		Query(mustQuery(t)(h.selectQueryByUsername()), "carol").
		Return(sc)
	sc.EXPECT().Err().Return(nil)
	sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
		row := dest.(*loginRow)
		*row = loginRow{ID: 3, Username: "carol", Password: md5Hex("pw")}
		return 1, nil
	})

	user, err := h.basicPasswordCheck("carol", "pw")
	require.NoError(t, err)
	require.Equal(t, "carol", user.Username)
}

func TestAuthHandler_basicPasswordCheck_bcryptLegacySHA1Stored(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)
	cfg := testAuthConfig()
	cfg.Encrypt = "bcrypt"
	h := NewAuthHandler(executor, pgDialect{}, cfg)
	sha1Hex := fmt.Sprintf("%x", sha1.Sum([]byte("pw")))

	executor.EXPECT().
		Query(mustQuery(t)(h.selectQueryByUsername()), "carol").
		Return(sc)
	sc.EXPECT().Err().Return(nil)
	sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
		row := dest.(*loginRow)
		*row = loginRow{ID: 3, Username: "carol", Password: sha1Hex}
		return 1, nil
	})

	user, err := h.basicPasswordCheck("carol", "pw")
	require.NoError(t, err)
	require.Equal(t, "carol", user.Username)
}

func TestAuthHandler_basicPasswordCheck_bcrypt(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	hash, err := HashPassword("pw")
	require.NoError(t, err)

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)
	cfg := testAuthConfig()
	cfg.Encrypt = "bcrypt"
	h := NewAuthHandler(executor, pgDialect{}, cfg)

	executor.EXPECT().
		Query(mustQuery(t)(h.selectQueryByUsername()), "carol").
		Return(sc)
	sc.EXPECT().Err().Return(nil)
	sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
		row := dest.(*loginRow)
		*row = loginRow{ID: 3, Username: "carol", Password: hash}
		return 1, nil
	})

	user, err := h.basicPasswordCheck("carol", "pw")
	require.NoError(t, err)
	require.Equal(t, "carol", user.Username)
}

func TestAuthHandler_basicPasswordCheck_bcryptWrongPassword(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	hash, err := HashPassword("pw")
	require.NoError(t, err)

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)
	cfg := testAuthConfig()
	cfg.Encrypt = "bcrypt"
	h := NewAuthHandler(executor, pgDialect{}, cfg)

	executor.EXPECT().
		Query(mustQuery(t)(h.selectQueryByUsername()), "carol").
		Return(sc)
	sc.EXPECT().Err().Return(nil)
	sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
		row := dest.(*loginRow)
		*row = loginRow{ID: 3, Username: "carol", Password: hash}
		return 1, nil
	})

	_, err = h.basicPasswordCheck("carol", "wrong")
	require.ErrorIs(t, err, ErrUserNotFound)
}

func TestAuthHandler_basicPasswordCheck_unknownAlgorithm(t *testing.T) {
	t.Parallel()

	h := NewAuthHandler(nil, pgDialect{}, AuthConfig{Encrypt: "PLAINTEXT"})
	_, err := h.basicPasswordCheck("carol", "pw")
	require.ErrorIs(t, err, ErrUnknownEncryptAlgorithm)
}

func TestAuthHandler_basicPasswordCheck(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)
	h := NewAuthHandler(executor, pgDialect{}, testAuthConfig())

	executor.EXPECT().
		Query(mustQuery(t)(h.selectQuery()), "carol", md5Hex("pw")).
		Return(sc)
	sc.EXPECT().Err().Return(nil)
	sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
		u := dest.(*auth.User)
		*u = auth.User{ID: 3, Username: "carol"}
		return 1, nil
	})

	user, err := h.basicPasswordCheck("carol", "pw")
	require.NoError(t, err)
	require.Equal(t, "carol", user.Username)
}

func TestToken(t *testing.T) {
	t.Parallel()

	user := auth.User{ID: 7, Username: "legacy"}
	token, err := Token(user, testAuthJWTKey)
	require.NoError(t, err)
	require.NotEmpty(t, token)

	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.HS256})
	require.NoError(t, err)
	var claims auth.Claims
	require.NoError(t, parsed.Claims([]byte(testAuthJWTKey), &claims))
	require.Equal(t, user.Username, claims.UserInfo.Username)
}

func TestAuthHandler_verifyStoredPassword_BcryptSuccessAndFailure(t *testing.T) {
	t.Parallel()

	h := NewAuthHandler(nil, pgDialect{}, testAuthConfig())
	h.cfg.Encrypt = "bcrypt"

	hash, err := HashPassword("secret")
	require.NoError(t, err)

	require.NoError(t, h.verifyStoredPassword("secret", hash))
	require.ErrorIs(t, h.verifyStoredPassword("wrong", hash), ErrUserNotFound)
}

func TestAuthHandler_verifyStoredPassword_LegacyDigestAndInvalid(t *testing.T) {
	t.Parallel()

	h := NewAuthHandler(nil, pgDialect{}, testAuthConfig())

	md5Digest, err := h.legacyDigestForAlgorithm("secret", "md5")
	require.NoError(t, err)
	require.NoError(t, h.verifyStoredPassword("secret", md5Digest))
	require.ErrorIs(t, h.verifyStoredPassword("wrong", md5Digest), ErrUserNotFound)

	sha1Digest, err := h.legacyDigestForAlgorithm("secret", "sha1")
	require.NoError(t, err)
	require.NoError(t, h.verifyStoredPassword("secret", sha1Digest))
	require.ErrorIs(t, h.verifyStoredPassword("wrong", sha1Digest), ErrUserNotFound)

	require.Equal(t, "MD5", storedLegacyDigestAlgorithm(md5Digest))
	require.Equal(t, "SHA1", storedLegacyDigestAlgorithm(sha1Digest))
	require.Equal(t, "", storedLegacyDigestAlgorithm("not-hex"))
	require.True(t, isHexDigest(md5Digest))
	require.False(t, isHexDigest("xyz"))
}

func TestAuthLookupQueryMySQLDialect(t *testing.T) {
	t.Parallel()

	cfg := testAuthConfig()
	cfg.Schema = "shop"
	h := NewAuthHandler(nil, mysqlDialect{}, cfg)

	require.Equal(t, "SELECT * FROM `shop`.`prest_users` WHERE `username`=? LIMIT 1", mustQuery(t)(h.selectQueryByUsername()))
	require.Equal(t, "SELECT * FROM `shop`.`prest_users` WHERE `username`=? AND `password`=? LIMIT 1", mustQuery(t)(h.selectQuery()))
}

func TestAuthLookupQueryRejectsInvalidIdentifiers(t *testing.T) {
	t.Parallel()

	for _, mutate := range []func(*AuthConfig){
		func(c *AuthConfig) { c.Table = "users;drop" },
		func(c *AuthConfig) { c.Username = "user name" },
		func(c *AuthConfig) { c.Password = `pass"word` },
	} {
		cfg := testAuthConfig()
		mutate(&cfg)
		_, err := NewAuthHandler(nil, pgDialect{}, cfg).selectQuery()
		require.Error(t, err)
	}
	_, err := NewAuthHandler(nil, nil, testAuthConfig()).selectQuery()
	require.ErrorIs(t, err, ErrAuthDialectMissing)
}

func TestAuthHandler_Login_InvalidTableSkipsQuery(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// No EXPECT: the executor must not be called when the table name is unsafe.
	executor := mockgen.NewMockQueryExecutor(ctrl)
	cfg := testAuthConfig()
	cfg.Table = "users;drop"
	h := NewAuthHandler(executor, pgDialect{}, cfg)
	req := httptest.NewRequest(http.MethodPost, "/auth", bytes.NewBufferString(`{"username":"a","password":"b"}`))
	rec := httptest.NewRecorder()

	h.Login(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

// errAfterBytes returns data, then a read error, like a client that drops
// mid-body or a body layer that refuses the rest.
type errAfterBytes struct {
	data []byte
}

func (e *errAfterBytes) Read(p []byte) (int, error) {
	if len(e.data) > 0 {
		n := copy(p, e.data)
		e.data = e.data[n:]
		return n, nil
	}
	return 0, errors.New("connection reset")
}

// Login with the body auth type never queries the user store after a body
// read or decode error, or with empty credentials (S80): it answers 400 for
// a body it cannot read or decode, and 401 for empty credentials.
func TestLoginStopsOnBodyError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		description string
		body        io.Reader
		status      int
		message     string
	}{
		{"a read error after 3 bytes: 400, no query", &errAfterBytes{data: []byte(`{"u`)}, http.StatusBadRequest, "invalid request body"},
		{"truncated JSON: 400, no query", strings.NewReader(`{`), http.StatusBadRequest, "invalid request body"},
		{"an unknown field: 400, no query", strings.NewReader(`{"username":"a","password":"b","x":1}`), http.StatusBadRequest, "invalid request body"},
		{"a wrong-typed value: 400, no query", strings.NewReader(`{"username":1}`), http.StatusBadRequest, "invalid request body"},
		{"an empty body: 401, no query", strings.NewReader(""), http.StatusUnauthorized, ErrUserNotFound.Error()},
		{"empty credentials: 401, no query", strings.NewReader(`{}`), http.StatusUnauthorized, ErrUserNotFound.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			// No EXPECT: any call to the user store fails the test.
			executor := mockgen.NewMockQueryExecutor(ctrl)
			h := NewAuthHandler(executor, pgDialect{}, testAuthConfig())
			req := httptest.NewRequest(http.MethodPost, "/auth", tc.body)
			rec := httptest.NewRecorder()

			h.Login(rec, req)

			require.Equal(t, tc.status, rec.Code)
			var got map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.Equal(t, tc.message, got["error"])
		})
	}
}

// stepCharger records every charge. failAt > 0 refuses the failAt-th call and
// every later one; onCharge runs before each call is decided.
type stepCharger struct {
	total    int64
	calls    int
	failAt   int
	amounts  []int64
	onCharge func()
	// The transient mark is kept apart from the cumulative charges, as the
	// body layer keeps it: marks records every ChargeTransient, callsAtMark
	// the cumulative calls made before the first one, and a positive
	// markLimit refuses a mark above it.
	marks       []int64
	callsAtMark int
	markLimit   int64
}

func (c *stepCharger) ChargeTransient(n int64) error {
	if len(c.marks) == 0 {
		c.callsAtMark = c.calls
	}
	c.marks = append(c.marks, n)
	if c.markLimit > 0 && n > c.markLimit {
		return requestbudget.ErrExhausted
	}
	return nil
}

func (c *stepCharger) peakMark() int64 {
	var peak int64
	for _, m := range c.marks {
		peak = max(peak, m)
	}
	return peak
}

func (c *stepCharger) Charge(n int64) error {
	c.calls++
	if c.onCharge != nil {
		c.onCharge()
	}
	if c.failAt > 0 && c.calls >= c.failAt {
		return requestbudget.ErrExhausted
	}
	c.total += n
	c.amounts = append(c.amounts, n)
	return nil
}

// readSpy counts the reads made on a request body.
type readSpy struct {
	r     io.Reader
	reads int
}

func (s *readSpy) Read(p []byte) (int, error) {
	s.reads++
	return s.r.Read(p)
}

// chargeSweepSizes returns 2^k-1 and 2^k+1 for the exponents k, keeping
// sizes up to limit. The default run checks k = lo, the midpoint and hi, which
// fits the package's 30 s under -race; PREST_CHARGE_SWEEP=1 checks every k
// from lo to hiFull.
func chargeSweepSizes(lo, hi, hiFull, limit int) []int {
	ks := []int{lo, (lo + hi) / 2, hi}
	if os.Getenv("PREST_CHARGE_SWEEP") == "1" {
		ks = ks[:0]
		for k := lo; k <= hiFull; k++ {
			ks = append(ks, k)
		}
	}
	var sizes []int
	for _, k := range ks {
		for _, s := range []int{1<<k - 1, 1<<k + 1} {
			if s <= limit {
				sizes = append(sizes, s)
			}
		}
	}
	return sizes
}

// sweepGCOff turns the collector off for the rest of the test, so a point's
// TotalAlloc delta is everything it allocated. Sweeps never run in parallel.
func sweepGCOff(t *testing.T) {
	t.Helper()
	old := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(old) })
}

// coldAllocs starts fn on a collected heap and returns the bytes it allocated.
func coldAllocs(fn func()) int64 {
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

// padJSONString returns n bytes of JSON string content. With escaped set it
// is made of A-style escapes of unit, which decode to one byte each.
func padJSONString(n int, unit byte, escaped bool) string {
	if !escaped {
		return strings.Repeat(string(unit), n)
	}
	esc := fmt.Sprintf(`\u%04X`, unit)
	return strings.Repeat(esc, n/len(esc)) + strings.Repeat(string(unit), n%len(esc))
}

type loginShape struct {
	name     string
	username func(n int) string
	password func(n int) string
}

// loginShapes fill the username or the password so that the body is exactly
// size bytes: lower and upper case (the ToLower copy), and escapes that
// decode to fewer bytes than they take on the wire.
func loginShapes() []loginShape {
	fixed := func(s string) func(int) string { return func(int) string { return s } }
	pad := func(unit byte, escaped bool) func(int) string {
		return func(n int) string { return padJSONString(n, unit, escaped) }
	}
	return []loginShape{
		{"long lower-case username", pad('a', false), fixed("secret")},
		{"long upper-case username", pad('A', false), fixed("secret")},
		{"long password", fixed("alice"), pad('p', false)},
		{"escaped upper-case username", pad('A', true), fixed("secret")},
		{"escaped password", fixed("alice"), pad('P', true)},
	}
}

func loginBodyOfSize(size int, s loginShape) []byte {
	const frame = len(`{"username":"","password":""}`)
	user, pass := s.username(0), s.password(0)
	if user == "" {
		user = s.username(size - frame - len(pass))
	} else {
		pass = s.password(size - frame - len(user))
	}
	body := `{"username":"` + user + `","password":"` + pass + `"}`
	if len(body) != size {
		panic(fmt.Sprintf("login body of %d bytes, want %d", len(body), size))
	}
	return []byte(body)
}

// loginExecutor answers every user lookup: MD5 with one user, bcrypt with a
// stored cost-4 hash (so the comparison runs).
func loginExecutor(t *testing.T, ctrl *gomock.Controller, encrypt string) *mockgen.MockQueryExecutor {
	t.Helper()
	executor := mockgen.NewMockQueryExecutor(ctrl)
	sc := mockgen.NewMockScanner(ctrl)
	sc.EXPECT().Err().Return(nil).AnyTimes()
	if encrypt == "bcrypt" {
		hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
		require.NoError(t, err)
		executor.EXPECT().Query(gomock.Any(), gomock.Any()).Return(sc).AnyTimes()
		sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
			*dest.(*loginRow) = loginRow{ID: 1, Username: "alice", Password: string(hash)}
			return 1, nil
		}).AnyTimes()
		return executor
	}
	executor.EXPECT().Query(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc).AnyTimes()
	sc.EXPECT().Scan(gomock.Any()).DoAndReturn(func(dest interface{}) (int, error) {
		*dest.(*auth.User) = auth.User{ID: 1, Username: "alice"}
		return 1, nil
	}).AnyTimes()
	return executor
}

func loginRequest(body io.Reader, c requestbudget.Charger) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/auth", body)
	if c != nil {
		req = req.WithContext(requestbudget.With(req.Context(), c))
	}
	return req
}

// Login with the body auth type (S73): a body over 64 KiB gets 413 before any
// read or store lookup, whether it declares its length or not; a body of
// exactly 64 KiB still reaches the store; a fixed charge is taken before the
// body is read and a refused charge stops there; at the default limits a
// normal login is answered as before. The sweep checks that the fixed charge
// covers what Login allocates for any body up to 64 KiB plus the driver's
// bind copies of the credentials (2 x body, by analysis: the store is
// mocked). Not parallel: the sweep sets the process-wide GC percent.
func TestLoginBodyBounded(t *testing.T) {
	const capBytes = 64 << 10
	overCap := loginBodyOfSize(capBytes+1, loginShapes()[0])
	tooLarge := `{"error":"login body exceeds 65536 bytes"}`

	t.Run("(a) a declared length of 64 KiB + 1 gets 413 with no read, charge or store call", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		// No EXPECT: any call to the user store fails the test.
		h := NewAuthHandler(mockgen.NewMockQueryExecutor(ctrl), pgDialect{}, testAuthConfig())
		spy := &readSpy{r: bytes.NewReader(overCap)}
		c := &stepCharger{}
		req := loginRequest(spy, c)
		req.ContentLength = int64(len(overCap))
		rec := httptest.NewRecorder()

		h.Login(rec, req)

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.JSONEq(t, tooLarge, rec.Body.String())
		require.Zero(t, spy.reads, "the body must not be read")
		require.Zero(t, c.calls, "nothing is charged for a refused length")
	})

	t.Run("(b) a chunked body of 64 KiB + 1 gets 413 with no store call", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewAuthHandler(mockgen.NewMockQueryExecutor(ctrl), pgDialect{}, testAuthConfig())
		req := loginRequest(bytes.NewReader(overCap), &stepCharger{})
		req.ContentLength = -1
		rec := httptest.NewRecorder()

		h.Login(rec, req)

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.JSONEq(t, tooLarge, rec.Body.String())
	})

	t.Run("(c) exactly 64 KiB of valid JSON reaches the store", func(t *testing.T) {
		for _, contentLength := range []int64{capBytes, -1} {
			ctrl := gomock.NewController(t)
			executor := mockgen.NewMockQueryExecutor(ctrl)
			sc := mockgen.NewMockScanner(ctrl)
			executor.EXPECT().Query(gomock.Any(), gomock.Any(), gomock.Any()).Return(sc).Times(1)
			sc.EXPECT().Err().Return(nil)
			sc.EXPECT().Scan(gomock.Any()).Return(0, nil)
			h := NewAuthHandler(executor, pgDialect{}, testAuthConfig())
			req := loginRequest(bytes.NewReader(loginBodyOfSize(capBytes, loginShapes()[0])), &stepCharger{})
			req.ContentLength = contentLength
			rec := httptest.NewRecorder()

			h.Login(rec, req)

			require.Equal(t, http.StatusUnauthorized, rec.Code, "Content-Length %d", contentLength)
			ctrl.Finish()
		}
	})

	t.Run("(d) the fixed charge is taken before the body is read", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewAuthHandler(loginExecutor(t, ctrl, "MD5"), pgDialect{}, testAuthConfig())
		spy := &readSpy{r: strings.NewReader(`{"username":"alice","password":"secret"}`)}
		readsAtCharge := -1
		c := &stepCharger{}
		c.onCharge = func() {
			if readsAtCharge < 0 {
				readsAtCharge = spy.reads
			}
		}
		rec := httptest.NewRecorder()

		h.Login(rec, loginRequest(spy, c))

		require.Equal(t, http.StatusOK, rec.Code)
		require.Zero(t, readsAtCharge, "the charge must come before the first read")
		require.Equal(t, 1, c.calls, "one fixed charge")
		require.Positive(t, c.total)
	})

	t.Run("(e) a refused charge stops before any read or store call", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewAuthHandler(mockgen.NewMockQueryExecutor(ctrl), pgDialect{}, testAuthConfig())
		spy := &readSpy{r: strings.NewReader(`{"username":"alice","password":"secret"}`)}
		rec := httptest.NewRecorder()

		h.Login(rec, loginRequest(spy, &stepCharger{failAt: 1}))

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.JSONEq(t, `{"error":"request budget exhausted"}`, rec.Body.String())
		require.Zero(t, spy.reads)
	})

	t.Run("(e) behind the body layer, a budget below the charge gets its 413 with no store call", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewAuthHandler(mockgen.NewMockQueryExecutor(ctrl), pgDialect{}, testAuthConfig())
		// The body layer raises the budget to max_body, so both are set below the charge.
		n := negroni.New(middlewares.BodyLimit(256<<10, 256<<10, time.Second))
		n.UseHandlerFunc(h.Login)
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth", strings.NewReader(`{"username":"alice","password":"secret"}`)))

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.JSONEq(t, `{"error":"request body is too large to process"}`, rec.Body.String())
	})

	t.Run("a normal login at the default limits is answered as before", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewAuthHandler(loginExecutor(t, ctrl, "MD5"), pgDialect{}, testAuthConfig())
		n := negroni.New(middlewares.BodyLimit(config.DefaultHTTPMaxBodyBytes, config.DefaultHTTPMaxInflightBodyBytes, time.Second))
		n.UseHandlerFunc(h.Login)
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth", strings.NewReader(`{"username":"Alice","password":"secret"}`)))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `"token"`)
	})

	t.Run("a chunked small body is decoded as before", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewAuthHandler(loginExecutor(t, ctrl, "MD5"), pgDialect{}, testAuthConfig())
		req := loginRequest(strings.NewReader(`{"username":"alice","password":"secret"}`), &stepCharger{})
		req.ContentLength = -1
		rec := httptest.NewRecorder()

		h.Login(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("the basic auth type is neither capped nor charged", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		cfg := testAuthConfig()
		cfg.AuthType = "basic"
		h := NewAuthHandler(loginExecutor(t, ctrl, "MD5"), pgDialect{}, cfg)
		spy := &readSpy{r: bytes.NewReader(overCap)}
		c := &stepCharger{}
		req := loginRequest(spy, c)
		req.SetBasicAuth("alice", "secret")
		rec := httptest.NewRecorder()

		h.Login(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Zero(t, c.calls)
		require.Zero(t, spy.reads)
	})

	t.Run("(f) the fixed charge covers the decode, lowercasing, digest and bind copies", func(t *testing.T) {
		sweepGCOff(t)
		for _, encrypt := range []string{"MD5", "bcrypt"} {
			cfg := testAuthConfig()
			cfg.Encrypt = encrypt
			for _, shape := range loginShapes() {
				worst := int64(0)
				for i, size := range append([]int{64}, chargeSweepSizes(6, 16, 16, capBytes)...) {
					ctrl := gomock.NewController(t)
					h := NewAuthHandler(loginExecutor(t, ctrl, encrypt), pgDialect{}, cfg)
					body := loginBodyOfSize(size, shape)
					c := &stepCharger{amounts: make([]int64, 0, 4)}
					req := loginRequest(bytes.NewReader(body), c)
					rec := httptest.NewRecorder()
					rec.Body.Grow(4 << 10)

					delta := coldAllocs(func() { h.Login(rec, req) })
					ctrl.Finish()
					if i == 0 {
						continue // warm-up: one-off lazy initialisation is not per request
					}
					need := delta + 2*int64(size)
					require.Contains(t, []int{http.StatusOK, http.StatusUnauthorized}, rec.Code, "%s %s %d: %s", encrypt, shape.name, size, rec.Body.String())
					require.GreaterOrEqual(t, c.total, need, "%s %s body %d: charge %d, allocated %d + bind %d", encrypt, shape.name, size, c.total, delta, 2*size)
					worst = max(worst, need)
				}
				t.Logf("%-6s %-28s worst need %7d, charge %7d", encrypt, shape.name, worst, loginChargeSeen(t, cfg))
			}
		}
	})
}

// paddedLogin is a login body of exactly size bytes: valid credentials and a
// whitespace run, the shape that grows a decoder's buffer with no token.
func paddedLogin(size int) string {
	const creds = `{"username":"alice","password":"secret"`
	return creds + strings.Repeat(" ", size-len(creds)-1) + "}"
}

// TestLoginDecoderCharged (C9, AC-12): Login's decoder is metered. A 64 KiB
// whitespace-padded body charges its decoder window to the request's
// transient mark after the fixed charge and before the decode ends; a budget
// below that window answers 503 with no store query; the body layer answers
// 413 when the window is past the per-request maximum.
func TestLoginDecoderCharged(t *testing.T) {
	const size = 64 << 10

	t.Run("the window is charged after the fixed charge", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewAuthHandler(loginExecutor(t, ctrl, "MD5"), pgDialect{}, testAuthConfig())
		c := &stepCharger{}
		rec := httptest.NewRecorder()

		h.Login(rec, loginRequest(strings.NewReader(paddedLogin(size)), c))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []int64{loginDecodeCharge}, c.amounts, "the fixed charge is the only cumulative one")
		require.Equal(t, 1, c.callsAtMark, "the window is charged after the fixed charge")
		require.GreaterOrEqual(t, c.peakMark(), int64(size), "the whole whitespace run is held and charged")
	})

	t.Run("a budget below the window gets 503 and no store query", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		// A store with no EXPECT: any user lookup fails the test.
		h := NewAuthHandler(mockgen.NewMockQueryExecutor(ctrl), pgDialect{}, testAuthConfig())
		c := &stepCharger{markLimit: size / 2}
		rec := httptest.NewRecorder()

		h.Login(rec, loginRequest(strings.NewReader(paddedLogin(size)), c))

		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.JSONEq(t, `{"error":"request budget exhausted"}`, rec.Body.String())
	})

	t.Run("behind the body layer, a window past the request maximum gets 413", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		h := NewAuthHandler(mockgen.NewMockQueryExecutor(ctrl), pgDialect{}, testAuthConfig())
		// Room for the body and the fixed charge, not for the window.
		n := negroni.New(middlewares.BodyLimit(size, size+loginDecodeCharge+size, time.Second))
		n.UseHandlerFunc(h.Login)
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth", strings.NewReader(paddedLogin(size))))

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.JSONEq(t, `{"error":"request body is too large to process"}`, rec.Body.String())
	})
}

func loginChargeSeen(t *testing.T, cfg AuthConfig) int64 {
	t.Helper()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	h := NewAuthHandler(loginExecutor(t, ctrl, cfg.Encrypt), pgDialect{}, cfg)
	c := &stepCharger{}
	h.Login(httptest.NewRecorder(), loginRequest(strings.NewReader(`{"username":"alice","password":"secret"}`), c))
	return c.total
}
