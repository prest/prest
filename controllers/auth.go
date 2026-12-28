package controllers

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/dberr"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/internal/logsafe"
	"github.com/prest/prest/v2/requestbudget"
	"golang.org/x/crypto/bcrypt"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	maxLoginBody         = 64 << 10
	loginDecodeCharge    = 640 << 10
	errLoginBodyTooLarge = "login body exceeds 65536 bytes"
)

// Response representation
type Response struct {
	LoggedUser interface{} `json:"user_info"`
	Token      string      `json:"token"`
}

// RavensRequest representation
type RavensRequest struct {
	Type       string   `json:"type_of"`
	Subject    string   `json:"subject"`
	Recipients []string `json:"recipients"`
	Sender     string   `json:"sender"`
	SenderName string   `json:"sender_name"`
	Content    string   `json:"content"`
}

// Login representation of data received in authentication
type Login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// AuthHandler serves the authentication endpoint.
type AuthHandler struct {
	executor adapters.QueryExecutor
	dialect  adapters.Dialect
	cfg      AuthConfig
}

// NewAuthHandler creates an AuthHandler. dialect quotes the auth table and
// columns and supplies bind placeholders for the configured engine.
func NewAuthHandler(executor adapters.QueryExecutor, dialect adapters.Dialect, cfg AuthConfig) *AuthHandler {
	return &AuthHandler{
		executor: executor,
		dialect:  dialect,
		cfg:      cfg,
	}
}

// Login authenticates a user and returns a JWT.
func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	login := Login{}
	switch h.cfg.AuthType {
	case "body":
		if r.ContentLength > maxLoginBody {
			jsonError(w, errLoginBodyTooLarge, http.StatusRequestEntityTooLarge)
			return
		}
		charger := requestbudget.From(r.Context())
		if err := charger.Charge(loginDecodeCharge); err != nil {
			jsonError(w, requestbudget.ErrExhausted.Error(), http.StatusServiceUnavailable)
			return
		}
		var refused error
		transient := func(n int64) error {
			if err := requestbudget.ChargeTransient(charger, n); err != nil {
				refused = err
				return err
			}
			return nil
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
		dec := batchvalues.NewChargedPlainDecoder(r.Body, transient)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&login); err != nil && !errors.Is(err, io.EOF) {
			if refused != nil {
				jsonError(w, requestbudget.ErrExhausted.Error(), http.StatusServiceUnavailable)
				return
			}
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				jsonError(w, errLoginBodyTooLarge, http.StatusRequestEntityTooLarge)
				return
			}
			jsonError(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if login.Username == "" && login.Password == "" {
			jsonError(w, ErrUserNotFound.Error(), http.StatusUnauthorized)
			return
		}
	case "basic":
		var ok bool
		login.Username, login.Password, ok = r.BasicAuth()
		if !ok {
			jsonError(w, unf, http.StatusBadRequest)
			return
		}
	}

	loggedUser, err := h.basicPasswordCheck(strings.ToLower(login.Username), login.Password)
	if err != nil {
		switch {
		case dberr.IsUnavailable(err):
			writeStatementError(w, err, "", "", "", "")
		case errors.Is(err, ErrUserNotFound):
			jsonError(w, err.Error(), http.StatusUnauthorized)
		default:
			// Raw SQL/driver text must not reach the client.
			slog.Error("login failed", "err", logsafe.Error(err))
			jsonError(w, "authentication failed", http.StatusUnauthorized)
		}
		return
	}
	token, err := h.token(loggedUser)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp := Response{
		LoggedUser: loggedUser,
		Token:      token,
	}
	err = json.NewEncoder(w).Encode(resp)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
}

func (h *AuthHandler) token(u auth.User) (t string, err error) {
	ttl := h.cfg.TokenTTL
	if ttl <= 0 {
		ttl = config.DefaultAuthTokenTTL
	}
	getToken := time.Now()
	expireToken := getToken.Add(ttl)

	sig, err := jose.NewSigner(
		jose.SigningKey{
			Algorithm: jose.HS256,
			Key:       []byte(h.cfg.JWTKey)},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return
	}

	cl := auth.Claims{
		UserInfo:  u,
		NotBefore: jwt.NewNumericDate(getToken),
		Expiry:    jwt.NewNumericDate(expireToken),
	}
	token, err := jwt.Signed(sig).Claims(cl).Serialize()
	if err != nil {
		return "", fmt.Errorf("serialize JWT: %w", err)
	}
	return token, nil
}

func (h *AuthHandler) basicPasswordCheck(user, password string) (obj auth.User, err error) {
	switch strings.ToUpper(h.cfg.Encrypt) {
	case "MD5", "SHA1":
		return h.basicPasswordCheckLegacy(user, password)
	case "BCRYPT":
		return h.basicPasswordCheckBcrypt(user, password)
	default:
		return obj, ErrUnknownEncryptAlgorithm
	}
}

func (h *AuthHandler) basicPasswordCheckLegacy(user, password string) (obj auth.User, err error) {
	digest, err := h.legacyDigest(password)
	if err != nil {
		return
	}
	query, err := h.selectQuery()
	if err != nil {
		return
	}
	sc := h.executor.Query(query, user, digest)
	if sc.Err() != nil {
		err = sc.Err()
		return
	}
	n, err := sc.Scan(&obj)
	if err != nil {
		return
	}
	if n != 1 {
		err = ErrUserNotFound
	}
	return
}

func (h *AuthHandler) basicPasswordCheckBcrypt(user, password string) (obj auth.User, err error) {
	query, err := h.selectQueryByUsername()
	if err != nil {
		return
	}
	sc := h.executor.Query(query, user)
	if sc.Err() != nil {
		err = sc.Err()
		return
	}
	var row loginRow
	n, err := sc.Scan(&row)
	if err != nil {
		return
	}
	if n != 1 {
		err = ErrUserNotFound
		return
	}
	if err = h.verifyStoredPassword(password, row.Password); err != nil {
		return
	}
	return row.user(), nil
}

// verifyStoredPassword verifies the stored password against the password provided.
// It returns an error if the password is not valid.
// if it is md5 or sha1, it will be verified against the stored value.
// if it is bcrypt, it will be verified using bcrypt.CompareHashAndPassword.
func (h *AuthHandler) verifyStoredPassword(password, stored string) error {
	if isBcryptHash(stored) {
		if bcrypt.CompareHashAndPassword([]byte(stored), []byte(password)) != nil {
			return ErrUserNotFound
		}
		return nil
	}
	if alg := storedLegacyDigestAlgorithm(stored); alg != "" {
		digest, err := h.legacyDigestForAlgorithm(password, alg)
		if err != nil {
			return err
		}
		if digest != stored {
			return ErrUserNotFound
		}
		return nil
	}
	return ErrUserNotFound
}

func isBcryptHash(stored string) bool {
	return strings.HasPrefix(stored, "$2a$") ||
		strings.HasPrefix(stored, "$2b$") ||
		strings.HasPrefix(stored, "$2y$")
}

func storedLegacyDigestAlgorithm(stored string) string {
	if !isHexDigest(stored) {
		return ""
	}
	switch len(stored) {
	case 32:
		return "MD5"
	case 40:
		return "SHA1"
	default:
		return ""
	}
}

func isHexDigest(s string) bool {
	if len(s) == 0 || len(s)%2 != 0 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

type loginRow struct {
	ID       int
	Name     string
	Username string
	Metadata interface{}
	Password string
}

func (r loginRow) user() auth.User {
	return auth.User{
		ID:       r.ID,
		Name:     r.Name,
		Username: r.Username,
		Metadata: r.Metadata,
	}
}

func (h *AuthHandler) selectQueryByUsername() (string, error) {
	return h.lookupQuery(false)
}

func (h *AuthHandler) selectQuery() (string, error) {
	return h.lookupQuery(true)
}

// lookupQuery builds the user lookup with the adapter's quoting and binds,
// matching on username and, for legacy digests, the stored password.
func (h *AuthHandler) lookupQuery(withPassword bool) (string, error) {
	if h.dialect == nil {
		return "", ErrAuthDialectMissing
	}
	table, err := h.dialect.QuoteIdentifier(h.cfg.Schema + "." + h.cfg.Table)
	if err != nil {
		return "", err
	}
	username, err := h.dialect.QuoteIdentifier(h.cfg.Username)
	if err != nil {
		return "", err
	}
	where := fmt.Sprintf("%s=%s", username, h.dialect.Placeholder(1))
	if withPassword {
		password, err := h.dialect.QuoteIdentifier(h.cfg.Password)
		if err != nil {
			return "", err
		}
		where += fmt.Sprintf(" AND %s=%s", password, h.dialect.Placeholder(2))
	}
	return fmt.Sprintf("SELECT * FROM %s WHERE %s LIMIT 1", table, where), nil
}

func (h *AuthHandler) legacyDigest(password string) (string, error) {
	return h.legacyDigestForAlgorithm(password, h.cfg.Encrypt)
}

func (h *AuthHandler) legacyDigestForAlgorithm(password, algorithm string) (string, error) {
	switch strings.ToUpper(algorithm) {
	case "MD5":
		// Legacy verification only: compares against pre-hashed values stored in the DB.
		// codeql[go/weak-sensitive-data-hashing]
		return fmt.Sprintf("%x", md5.Sum([]byte(password))), nil
	case "SHA1":
		// Legacy verification only: compares against pre-hashed values stored in the DB.
		// codeql[go/weak-sensitive-data-hashing]
		return fmt.Sprintf("%x", sha1.Sum([]byte(password))), nil
	default:
		return "", ErrUnknownEncryptAlgorithm
	}
}

// HashPassword returns a bcrypt hash for storing in the auth password column.
func HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// Token creates a JWT for the given user (legacy helper for tests).
func Token(u auth.User, jwtKey string) (t string, err error) {
	h := NewAuthHandler(nil, nil, AuthConfig{JWTKey: jwtKey})
	return h.token(u)
}
