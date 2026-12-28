package middlewares

import (
	"github.com/rs/cors"
	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/config"
)

// BaseStack returns the default middleware handlers without config-specific layers.
func BaseStack(timeout int) []negroni.Handler {
	return baseStack(timeout, "", BodyLimit(0, 0, 0))
}

// baseStack returns the default middleware handlers. A non-empty
// requestIDHeader adds RequestIDMiddleware ahead of the access log, which
// then ends each line with the request ID.
func baseStack(timeout int, requestIDHeader string, body ...negroni.Handler) []negroni.Handler {
	stack := []negroni.Handler{negroni.NewRecovery()}
	logger := negroni.NewLogger()
	if requestIDHeader != "" {
		stack = append(stack, RequestIDMiddleware(requestIDHeader))
		logger.SetFormat(requestIDLogFormat(requestIDHeader))
	}
	if len(body) == 0 {
		body = []negroni.Handler{BodyLimit(0, 0, 0)}
	}
	stack = append(stack, logger)
	stack = append(stack, body...)
	return append(stack,
		HandlerSet(),
		SetTimeoutToContext(timeout),
	)
}

// New builds the negroni middleware stack from config.
func New(cfg *config.Prest) *negroni.Negroni {
	stack := baseStack(cfg.HTTPTimeout, cfg.HTTPRequestIDHeader,
		BodyLimit(cfg.MaxBodyBytes(), cfg.MaxInflightBodyBytes(), cfg.ReadTimeout()))
	stack = append(stack, RowBudget(cfg.MaxRows()))

	// Ahead of CORS so a request for a host pREST does not serve is rejected
	// before any other layer answers it, preflight requests included.
	if cfg.HTTPAllowedHosts != nil {
		stack = append(stack, AllowedHostsMiddleware(cfg.HTTPAllowedHosts))
	}
	if cfg.CORSAllowOrigin != nil {
		stack = append(
			stack,
			cors.New(cors.Options{
				AllowedOrigins:   cfg.CORSAllowOrigin,
				AllowedMethods:   cfg.CORSAllowMethods,
				AllowedHeaders:   cfg.CORSAllowHeaders,
				ExposedHeaders:   exposedHeaders(cfg),
				AllowCredentials: cfg.CORSAllowCredentials,
			}))
	}
	// A non-nil Guard.Invalid means guard.enabled was set to something that
	// is not a valid boolean: fail closed instead of silently running with
	// no security.
	if cfg.Guard.Enabled || cfg.Guard.Invalid != nil {
		guardHandler, err := GuardMiddleware(cfg.Guard)
		if err != nil {
			stack = append(stack, invalidGuardConfigMiddleware(err))
		} else {
			stack = append(stack, guardHandler)
		}
	}
	if !cfg.Debug && cfg.EnableDefaultJWT {
		jwtMiddleware, err := JwtMiddleware(
			cfg.JWTKey, cfg.JWTJWKS, cfg.JWTAlgo, cfg.JWTWhiteList)
		if err != nil {
			stack = append(stack, invalidJWTConfigMiddleware(err))
		} else {
			stack = append(stack, jwtMiddleware)
		}
	}
	// No CacheMiddleware here: each route stack mounts it after auth and ACL.
	if cfg.ExposeConf.Enabled {
		stack = append(stack, ExposureMiddleware(cfg.ExposeConf))
	}

	return negroni.New(stack...)
}

// exposedHeaders lists the response headers browser scripts may read on a
// cross-origin response: the request ID header, when one is configured.
func exposedHeaders(cfg *config.Prest) []string {
	if cfg.HTTPRequestIDHeader == "" {
		return nil
	}
	return []string{cfg.HTTPRequestIDHeader}
}
