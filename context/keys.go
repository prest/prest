package context

type Key int

const (
	_ Key = iota
	DBNameKey
	HTTPTimeoutKey
	UserInfoKey
	PrestConfigKey
	AdapterKey         // Selected adapter for multi-database requests
	RequestIDKey       // Request (correlation) ID string set by the request ID middleware
	JWTClaimsKey       // Raw JSON claims of the bearer token the JWT or auth middleware verified
	RequestSettingsKey // adapters.RequestSettings a request's statements run with (pg.request_settings)
)
