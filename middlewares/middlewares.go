package middlewares

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/controllers/auth"
	"github.com/prest/prest/v2/requestbudget"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/urfave/negroni/v3"
)

const (
	renderCap            = 1 << 10
	renderReserve        = 8 << 20
	jsonRenderBound      = 256 << 10
	rendererFallbackName = "Prest-Renderer-Fallback"
)

var (
	jsonErrFormat              = `{"error": "%s"}`
	ErrJWTParseFail            = errors.New("failed JWT token parser")
	ErrJWTValidate             = errors.New("failed JWT claims validated")
	ErrAuthRequired            = errors.New("authorization required")
	ErrAuthIsEmpty             = errors.New("authorization token is empty")
	ErrJWKSetParse             = errors.New("failed to parse JWKSet JSON string")
	ErrJWKSetCreate            = errors.New("failed to create public key")
	ErrJWKSetKeyNotFound       = errors.New("the token's key was not found in the JWKS")
	ErrJWTUnsupportedAlgorithm = errors.New("unsupported JWT signature algorithm")
	// ErrJWTEmptyKey is returned when the middleware would otherwise validate a
	// bearer token using an empty HMAC key — that path lets clients forge
	// tokens against `[]byte("")`. We fail closed instead. See GHSA-fj7v-859r-2fm4.
	ErrJWTEmptyKey = errors.New("JWT verification key is empty; refusing to validate token")
)

// HandlerSet add content type header
func HandlerSet() negroni.Handler {
	return negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		// Studio serves HTML/JS/CSS; do not force application/json.
		if r.URL.Path == "/_studio" || strings.HasPrefix(r.URL.Path, "/_studio/") {
			next(w, r)
			return
		}
		format := r.URL.Query().Get("_renderer")
		charger, charged := requestbudget.Lookup(r.Context())
		if !charged {
			recorder := httptest.NewRecorder()
			negroniResp := negroni.NewResponseWriter(recorder)
			next(negroniResp, r)
			renderFormat(w, recorder.Header(), recorder.Code, recorder.Body.Bytes(), format)
			return
		}
		reserver, _ := charger.(requestbudget.Reserver)
		if reserver != nil && rendersNonJSON(format) {
			reserver.ReserveAfterBody(renderReserve)
		}
		buf := &renderBuffer{w: w, format: format, reserver: reserver, header: http.Header{}, code: http.StatusOK}
		next(negroni.NewResponseWriter(buf), r)
		if buf.passing {
			return
		}
		renderFormat(&releasingWriter{ResponseWriter: w, reserver: reserver}, buf.header, buf.code, buf.body.Bytes(), format)
	})
}

func rendersNonJSON(format string) bool {
	switch format {
	case "xml", msgpackRenderer, csvRenderer, rowsRenderer, columnsRenderer:
		return true
	}
	return false
}

type renderBuffer struct {
	w           http.ResponseWriter
	format      string
	reserver    requestbudget.Reserver
	header      http.Header
	code        int
	wroteHeader bool
	body        bytes.Buffer
	passing     bool
}

func (b *renderBuffer) Header() http.Header {
	return b.header
}

func (b *renderBuffer) WriteHeader(code int) {
	if b.wroteHeader {
		return
	}
	b.wroteHeader = true
	b.code = code
}

func (b *renderBuffer) Write(p []byte) (int, error) {
	if b.passing {
		return b.w.Write(p)
	}
	if b.body.Len()+len(p) <= renderCap {
		return b.body.Write(p)
	}
	if err := b.passThrough(); err != nil {
		return 0, err
	}
	return b.w.Write(p)
}

func (b *renderBuffer) passThrough() error {
	b.passing = true
	if b.reserver != nil {
		b.reserver.ReleaseReserve(0)
	}
	h := b.w.Header()
	for key := range b.header {
		h.Set(key, b.header.Get(key))
	}
	h.Set("Content-Type", "application/json")
	if rendersNonJSON(b.format) {
		h.Set(rendererFallbackName, "json")
	}
	b.w.WriteHeader(b.code)
	prefix := b.body.Bytes()
	b.body = bytes.Buffer{}
	if len(prefix) == 0 {
		return nil
	}
	_, err := b.w.Write(prefix)
	return err
}

func (b *renderBuffer) Flush() {
	if !b.passing {
		return
	}
	if f, ok := b.w.(http.Flusher); ok {
		f.Flush()
	}
}

type releasingWriter struct {
	http.ResponseWriter
	reserver requestbudget.Reserver
	released bool
}

func (r *releasingWriter) Write(p []byte) (int, error) {
	if !r.released {
		r.released = true
		if r.reserver != nil {
			r.reserver.ReleaseReserve(int64(len(p)))
		}
	}
	return r.ResponseWriter.Write(p)
}

// AuthSettings holds auth middleware configuration.
type AuthSettings struct {
	Enabled      bool
	JWTKey       string
	JWTWhiteList []string
}

// SetTimeoutToContext adds the configured timeout in seconds to the request context.
func SetTimeoutToContext(timeout int) negroni.Handler {
	return negroni.HandlerFunc(func(rw http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		next(rw, r.WithContext(context.WithValue(r.Context(), pctx.HTTPTimeoutKey, timeout))) // nolint
	})
}

// AuthMiddleware handle request token validation
func AuthMiddleware(settings AuthSettings) negroni.Handler {
	return negroni.HandlerFunc(func(rw http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		match, err := MatchURL(r.URL.String(), settings.JWTWhiteList)
		if err != nil {
			http.Error(rw, fmt.Sprintf(jsonErrFormat, err.Error()), http.StatusInternalServerError)
			return
		}
		if settings.Enabled && !match {
			token := strings.Replace(r.Header.Get("Authorization"), "Bearer ", "", 1)
			if token == "" {
				slog.Error("authorization token is empty")
				http.Error(rw, fmt.Sprintf(jsonErrFormat, ErrAuthIsEmpty.Error()), http.StatusUnauthorized)
				return
			}

			tok, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.HS256})
			if err != nil {
				http.Error(rw, fmt.Sprintf(jsonErrFormat, ErrJWTParseFail.Error()), http.StatusUnauthorized)
				return
			}
			if settings.JWTKey == "" {
				slog.Error("JWT verification key is empty; refusing to validate token")
				http.Error(rw, fmt.Sprintf(jsonErrFormat, ErrJWTEmptyKey.Error()), http.StatusUnauthorized)
				return
			}
			claims := auth.Claims{}
			var rawClaims json.RawMessage
			if err := tok.Claims([]byte(settings.JWTKey), &claims, &rawClaims); err != nil {
				http.Error(rw, fmt.Sprintf(jsonErrFormat, err.Error()), http.StatusUnauthorized)
				return
			}
			if err := Validate(claims); err != nil {
				http.Error(rw, fmt.Sprintf(jsonErrFormat, err.Error()), http.StatusUnauthorized)
				return
			}

			ctx := r.Context()
			ctx = context.WithValue(ctx, pctx.UserInfoKey, claimsUser(claims))
			ctx = context.WithValue(ctx, pctx.JWTClaimsKey, rawClaims)
			r = r.WithContext(ctx)
		}

		next(rw, r)
	})
}

// claimsUser returns the user the ACLs and the cache key see for a verified
// token. Identity providers other than /auth send only sub, so it stands in
// for an empty username.
func claimsUser(c auth.Claims) auth.User {
	user := c.UserInfo
	if user.Username == "" {
		user.Username = string(c.Subject)
	}
	return user
}

// Validate claims
func Validate(c auth.Claims) error {
	if c.Expiry != nil && time.Now().After(c.Expiry.Time()) {
		return ErrJWTValidate
	}
	if c.NotBefore != nil && time.Now().Before(c.NotBefore.Time()) {
		return ErrJWTValidate
	}
	return nil
}

// AccessControl is a middleware to handle permissions on tables in pREST
func AccessControl(perms adapters.PermissionsChecker) negroni.Handler {
	return negroni.HandlerFunc(func(rw http.ResponseWriter, rq *http.Request, next http.HandlerFunc) {
		mapPath := getVars(rq.URL.Path)
		if mapPath == nil {
			next(rw, rq)
			return
		}

		// Get user info from token
		ctx := rq.Context()
		userInfo := ctx.Value(pctx.UserInfoKey)
		var userName string
		if userInfo != nil {
			if user, ok := userInfo.(auth.User); ok {
				userName = user.Username
			}
		}

		permission := permissionByMethod(rq.Method)
		if permission == "" {
			next(rw, rq)
			return
		}

		checker := perms
		if a, ok := ctx.Value(pctx.AdapterKey).(adapters.Adapter); ok {
			checker = a
		}
		if checker.TablePermissions(mapPath["database"], mapPath["schema"], mapPath["table"], permission, userName) {
			next(rw, rq)
			return
		}

		http.Error(rw, fmt.Sprintf(jsonErrFormat, ErrAuthRequired.Error()), http.StatusUnauthorized)
	})
}

// JwtMiddleware check if actual request have JWT.
func JwtMiddleware(key string, JWKSet, algo string, whitelist []string) (negroni.Handler, error) {
	signatureAlgorithm, err := jwtAlgo(algo)
	if err != nil {
		return nil, err
	}
	allowedAlgs := []jose.SignatureAlgorithm{signatureAlgorithm}
	return negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		match, err := MatchURL(r.URL.String(), whitelist)
		if err != nil {
			http.Error(w, fmt.Sprintf(jsonErrFormat, err.Error()), http.StatusInternalServerError)
			return
		}
		if match {
			next(w, r)
			return
		}

		// extract authorization token
		token := strings.Replace(r.Header.Get("Authorization"), "Bearer ", "", 1)
		if token == "" {
			http.Error(w, fmt.Sprintf(jsonErrFormat, ErrAuthIsEmpty.Error()), http.StatusUnauthorized)
			return
		}
		tok, err := jwt.ParseSigned(token, allowedAlgs)
		if err != nil {
			http.Error(w, fmt.Sprintf(jsonErrFormat, ErrJWTParseFail.Error()), http.StatusUnauthorized)
			return
		}
		out := auth.Claims{}
		var rawkey interface{} = []byte(key)
		// jwksMatched tracks whether a JWKS lookup actually populated rawkey
		// with a real key. We need this because the loop below silently leaves
		// rawkey as []byte("") when no kid matches — and HS256 happily
		// validates against an empty HMAC key, which would be an auth bypass.
		jwksMatched := false

		if JWKSet != "" {
			parsedJWKSet, err := jwk.ParseString(JWKSet)
			if err != nil {
				slog.Error("failed to parse JWKSet JSON string", "err", err)
				http.Error(w, fmt.Sprintf(jsonErrFormat, ErrJWKSetParse.Error()), http.StatusUnauthorized)
				return
			}
			// Walk keys via Len()/Key(i) and match the token's kid. An empty kid on
			// both sides is a legitimate single-key JWKS match; the jwksMatched
			// guard below prevents the empty-HMAC-key auth bypass.
			for i := 0; i < parsedJWKSet.Len(); i++ {
				key, ok := parsedJWKSet.Key(i)
				if !ok {
					continue
				}
				kid, _ := key.KeyID()
				if kid == tok.Headers[0].KeyID {
					var rawkeyV any
					if err := jwk.Export(key, &rawkeyV); err != nil {
						slog.Error("failed to create public key", "err", err)
						http.Error(w, fmt.Sprintf(jsonErrFormat, ErrJWKSetCreate.Error()), http.StatusUnauthorized)
						return
					}
					rawkey = rawkeyV
					jwksMatched = true
				}
			}
			if !jwksMatched {
				slog.Error("the token's key was not found in the JWKS")
				http.Error(w, fmt.Sprintf(jsonErrFormat, ErrJWKSetKeyNotFound.Error()), http.StatusUnauthorized)
				return
			}
		}

		// Defense-in-depth: if no JWKS resolved and the configured HMAC key is
		// empty, refuse the request instead of letting jose validate against
		// []byte(""). config.validateJWTConfig should already prevent this on
		// startup, but we keep the guard so a misconfigured runtime can't
		// silently degrade to "any token accepted". GHSA-fj7v-859r-2fm4.
		if !jwksMatched {
			if b, ok := rawkey.([]byte); ok && len(b) == 0 {
				slog.Error("JWT verification key is empty; refusing to validate token")
				http.Error(w, fmt.Sprintf(jsonErrFormat, ErrJWTEmptyKey.Error()), http.StatusUnauthorized)
				return
			}
		}

		var rawClaims json.RawMessage
		if err := tok.Claims(rawkey, &out, &rawClaims); err != nil {
			http.Error(w, fmt.Sprintf(jsonErrFormat, ErrJWTValidate.Error()), http.StatusUnauthorized)
			return
		}
		if err := Validate(out); err != nil {
			http.Error(w, fmt.Sprintf(jsonErrFormat, err.Error()), http.StatusUnauthorized)
			return
		}

		ctx := r.Context()
		ctx = context.WithValue(ctx, pctx.UserInfoKey, claimsUser(out))
		ctx = context.WithValue(ctx, pctx.JWTClaimsKey, rawClaims)
		next(w, r.WithContext(ctx))
	}), nil
}

func invalidJWTConfigMiddleware(err error) negroni.Handler {
	return negroni.HandlerFunc(func(w http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
		http.Error(w, fmt.Sprintf(jsonErrFormat, err.Error()), http.StatusInternalServerError)
	})
}

// Cors middleware
//
// Deprecated: we'll use github.com/rs/cors instead
func Cors(origin []string, headers []string) negroni.Handler {
	return negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		w.Header().Set(headerAllowOrigin, strings.Join(origin, ","))
		w.Header().Set(headerAllowCredentials, strconv.FormatBool(true))
		if r.Method == "OPTIONS" && r.Header.Get("Access-Control-Request-Method") != "" {
			w.Header().Set(headerAllowMethods, strings.Join(defaultAllowMethods, ","))
			w.Header().Set(headerAllowHeaders, strings.Join(headers, ","))
			if allowed := checkCors(r, origin); !allowed {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		next(w, r)
	})
}

func ExposureMiddleware(expose config.ExposeConf) negroni.Handler {
	return negroni.HandlerFunc(func(rw http.ResponseWriter, rq *http.Request, next http.HandlerFunc) {
		url := rq.URL.Path

		if strings.HasPrefix(url, "/databases") && !expose.DatabaseListingAllowed() {
			http.Error(rw, fmt.Sprintf(jsonErrFormat, "unauthorized listing"), http.StatusUnauthorized)
			return
		}

		if strings.HasPrefix(url, "/tables") && !expose.TableListingAllowed() {
			http.Error(rw, fmt.Sprintf(jsonErrFormat, "unauthorized listing"), http.StatusUnauthorized)
			return
		}

		if strings.HasPrefix(url, "/schemas") && !expose.SchemaListingAllowed() {
			http.Error(rw, fmt.Sprintf(jsonErrFormat, "unauthorized listing"), http.StatusUnauthorized)
			return
		}

		next(rw, rq)
	})
}

func jwtAlgo(algo string) (jose.SignatureAlgorithm, error) {
	switch algo {
	case "EdDSA":
		return jose.EdDSA, nil
	case "HS256":
		return jose.HS256, nil
	case "HS384":
		return jose.HS384, nil
	case "HS512":
		return jose.HS512, nil
	case "RS256":
		return jose.RS256, nil
	case "RS384":
		return jose.RS384, nil
	case "RS512":
		return jose.RS512, nil
	case "ES256":
		return jose.ES256, nil
	case "ES384":
		return jose.ES384, nil
	case "ES512":
		return jose.ES512, nil
	case "PS256":
		return jose.PS256, nil
	case "PS384":
		return jose.PS384, nil
	case "PS512":
		return jose.PS512, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrJWTUnsupportedAlgorithm, algo)
	}
}
