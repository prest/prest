package middlewares

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/config"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/internal/credheader"
)

// RequestSettingsMiddleware stores the settings pg.request_settings exposes to
// SQL in the request context (adapters.WithRequestSettings): the method, the
// path, the headers and the claims of the bearer token a JWT middleware
// verified. The postgres adapter then runs each statement of the request in a
// transaction that sets them first, where SQL reads them with
// current_setting('request.jwt.claims', true) and the like.
//
// It must run after the auth and JWT middlewares, whose verified claims it
// reads from the context.
func RequestSettingsMiddleware() negroni.Handler {
	return negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		ctx := r.Context()
		settings := adapters.RequestSettings{
			adapters.RequestMethodSetting:    r.Method,
			adapters.RequestPathSetting:      r.URL.Path,
			adapters.RequestHeadersSetting:   requestHeadersJSON(r),
			adapters.RequestJWTClaimsSetting: jwtClaimsJSON(ctx),
		}
		next(w, r.WithContext(adapters.WithRequestSettings(ctx, settings)))
	})
}

// withRequestSettings ends a route stack's handlers with
// RequestSettingsMiddleware when pg.request_settings is on. It goes last so it
// sees the claims the auth middleware verified and the request as any plugin
// middleware left it.
func withRequestSettings(handlers []negroni.Handler, cfg *config.Prest) []negroni.Handler {
	if !cfg.PGRequestSettings {
		return handlers
	}
	return append(handlers, RequestSettingsMiddleware())
}

// requestHeadersJSON renders the request headers as a JSON object keyed by
// lower-case name, as PostgREST does, with the values of a repeated header
// joined by ", ". net/http keeps Host out of Header, so it is added back.
// Credential headers (credheader.Is) are left out: the verified claims are
// exposed on their own, and a raw token or cookie has no business in SQL.
func requestHeadersJSON(r *http.Request) string {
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
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(headers) // a map[string]string always encodes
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
