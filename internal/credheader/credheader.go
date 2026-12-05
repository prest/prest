// Package credheader identifies request headers that carry a caller credential.
package credheader

import "net/http"

// Is reports whether the header name carries a caller credential: a bearer
// token, a session cookie or an API key. Such a value must never reach SQL,
// neither interpolated into a script template nor exposed as a request
// setting, where it could end up in logs. The name is matched in net/http
// canonical form, so any spelling of it matches.
func Is(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "Proxy-Authorization", "Cookie",
		"X-Api-Key", "X-Auth-Token", "X-Access-Token":
		return true
	default:
		return false
	}
}
