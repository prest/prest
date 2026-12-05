package adapters

import (
	"context"

	pctx "github.com/prest/prest/v2/context"
)

// Names of the settings a request's statements can read with current_setting
// when pg.request_settings is on. They are the names PostgREST uses, so SQL
// written for it reads them unchanged.
const (
	// RequestMethodSetting is the HTTP method, e.g. GET.
	RequestMethodSetting = "request.method"
	// RequestPathSetting is the URL path, e.g. /prest/public/orders.
	RequestPathSetting = "request.path"
	// RequestHeadersSetting is a JSON object of the request headers, keyed by
	// lower-case name. Credential headers are left out.
	RequestHeadersSetting = "request.headers"
	// RequestJWTClaimsSetting is a JSON object of the verified bearer token's
	// claims, or {} when the request has none.
	RequestJWTClaimsSetting = "request.jwt.claims"
)

// RequestSettings maps setting names to the values the statements of one HTTP
// request see through current_setting. An adapter that supports them applies
// them local to the transaction each statement runs in, so a pooled
// connection never carries one request's values into the next.
type RequestSettings map[string]string

// WithRequestSettings returns a copy of ctx carrying s.
func WithRequestSettings(ctx context.Context, s RequestSettings) context.Context {
	return context.WithValue(ctx, pctx.RequestSettingsKey, s)
}

// RequestSettingsFromContext returns the settings WithRequestSettings stored
// in ctx; ok is false when there are none.
func RequestSettingsFromContext(ctx context.Context) (s RequestSettings, ok bool) {
	s, _ = ctx.Value(pctx.RequestSettingsKey).(RequestSettings)
	return s, len(s) > 0
}
