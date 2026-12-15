package middlewares

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/internal/credheader"
)

// RequestSettings stores the settings pg.request_settings exposes to SQL in
// the request context (pctx.WithRequestSettings): the method, the path, the
// headers and the claims of the bearer token a JWT middleware verified. The
// postgres adapter then runs each statement of the request in a transaction
// that sets them first, where SQL reads them with
// current_setting('request.jwt.claims', true) and the like.
//
// It must run after the auth and JWT middlewares, whose verified claims it
// reads from the context.
func RequestSettings() negroni.Handler {
	return requestSettings("")
}

// cacheDigestKey carries the digest of the request settings CacheKey appends,
// stored by requestSettings next to the settings themselves.
type cacheDigestKey struct{}

// requestSettings is RequestSettings that also stores the cache digest of the
// settings (cacheDigestKey). The digest leaves out requestIDHeader, the
// header carrying the request ID, when it is set: the SQL still sees it, but
// it differs on every request, so keying on it would make every one a miss.
func requestSettings(requestIDHeader string) negroni.Handler {
	requestIDName := strings.ToLower(requestIDHeader)
	return negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		ctx := r.Context()
		headers := requestHeaders(r)
		settings := pctx.RequestSettings{
			pctx.RequestMethodSetting:    r.Method,
			pctx.RequestPathSetting:      r.URL.Path,
			pctx.RequestHeadersSetting:   stringMapJSON(headers),
			pctx.RequestJWTClaimsSetting: jwtClaimsJSON(ctx),
		}
		keyed := settings
		if _, ok := headers[requestIDName]; requestIDName != "" && ok {
			// headers belongs to this request alone; settings keeps its JSON.
			delete(headers, requestIDName)
			keyed = maps.Clone(settings)
			keyed[pctx.RequestHeadersSetting] = stringMapJSON(headers)
		}
		ctx = pctx.WithRequestSettings(ctx, settings)
		ctx = context.WithValue(ctx, cacheDigestKey{}, settingsDigest(keyed))
		next(w, r.WithContext(ctx))
	})
}

// cacheAndSettings returns the cache middleware, the route's own middlewares
// (mid, such as a plugin's) and, when pg.request_settings is on, the settings
// middleware, in the order they must run. With the setting off the cache
// comes first, as it always has. With it on, mid runs first, so the settings
// see the request as any plugin middleware left it and the claims the auth
// middleware verified, and the cache runs last: the cache reader keys on the
// settings the SQL sees, as the handler that writes the entry does. A nil
// cache (a route with the cache disabled) is left out.
func cacheAndSettings(cfg *config.Prest, cache negroni.Handler, mid ...negroni.Handler) []negroni.Handler {
	handlers := make([]negroni.Handler, 0, len(mid)+2)
	if !cfg.PGRequestSettings {
		if cache != nil {
			handlers = append(handlers, cache)
		}
		return append(handlers, mid...)
	}
	handlers = append(handlers, mid...)
	handlers = append(handlers, requestSettings(cfg.HTTPRequestIDHeader))
	if cache != nil {
		handlers = append(handlers, cache)
	}
	return handlers
}

// settingsDigest is the hex SHA-256 of the canonical JSON of s: encoding/json
// sorts map keys, so equal settings always give the same digest.
func settingsDigest(s pctx.RequestSettings) string {
	sum := sha256.Sum256([]byte(stringMapJSON(s)))
	return hex.EncodeToString(sum[:])
}

// requestHeaders returns the request headers keyed by lower-case name, as
// PostgREST does, with the values of a repeated header joined by ", ".
// net/http keeps Host out of Header, so it is added back. Credential headers
// (credheader.Is) are left out: the verified claims are exposed on their own,
// and a raw token or cookie has no business in SQL.
func requestHeaders(r *http.Request) map[string]string {
	headers := make(map[string]string, len(r.Header)+1)
	if r.Host != "" {
		headers["host"] = r.Host
	}
	for name, values := range r.Header {
		if credheader.Is(name) {
			continue
		}
		headers[strings.ToLower(name)] = strings.Join(values, ", ")
	}
	return headers
}

// stringMapJSON renders m as a JSON object with sorted keys and without HTML
// escaping.
func stringMapJSON[M ~map[string]string](m M) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(m) // a map[string]string always encodes
	return strings.TrimSuffix(buf.String(), "\n")
}

// jwtClaimsJSON returns the claims of the bearer token a JWT middleware
// verified (pctx.JWTClaimsKey) as compact JSON, keeping the token's own key
// order and number digits. It is {} when the request carries no verified
// token, so SQL can always cast the setting to json and read a claim from it.
// A payload that is not a JSON object is {} too, as is one that is not valid
// UTF-8, which PostgreSQL would refuse to store.
func jwtClaimsJSON(ctx context.Context) string {
	raw, _ := ctx.Value(pctx.JWTClaimsKey).(json.RawMessage)
	var buf bytes.Buffer
	if !utf8.Valid(raw) || json.Compact(&buf, raw) != nil || !bytes.HasPrefix(buf.Bytes(), []byte("{")) {
		return "{}"
	}
	return buf.String()
}
