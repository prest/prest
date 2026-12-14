package auth

import (
	"encoding/json"

	"github.com/go-jose/go-jose/v4/jwt"
)

// User logged in user representation
type User struct {
	ID       int         `json:"id"`
	Name     string      `json:"name"`
	Username string      `json:"username"`
	Metadata interface{} `json:"metadata"`
}

// Subject is the RFC 7519 "sub" claim. The RFC wants a string, but some
// issuers send a number: that keeps its literal text. Any other shape is an
// error, so the token is refused.
type Subject string

// UnmarshalJSON implements json.Unmarshaler.
func (s *Subject) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && (b[0] == '-' || (b[0] >= '0' && b[0] <= '9')) {
		*s = Subject(b)
		return nil
	}
	return json.Unmarshal(b, (*string)(s))
}

// Claims JWT
type Claims struct {
	UserInfo  User
	Subject   Subject          `json:"sub,omitempty"`
	Expiry    *jwt.NumericDate `json:"exp,omitempty"`
	NotBefore *jwt.NumericDate `json:"nbf,omitempty"`
}
