package auth

import (
	"encoding/json"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
)

var testKey = []byte("test-jwt-hmac-secret-key-32bytes")

func signPayload(t *testing.T, payload string) *jwt.JSONWebToken {
	t.Helper()
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: testKey}, nil)
	require.NoError(t, err)
	jws, err := sig.Sign([]byte(payload))
	require.NoError(t, err)
	raw, err := jws.CompactSerialize()
	require.NoError(t, err)
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.HS256})
	require.NoError(t, err)
	return tok
}

func TestClaims_SubjectDecoding(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		payload string
		want    Subject
		wantErr bool
	}{
		{name: "string", payload: `{"sub":"alice"}`, want: "alice"},
		{name: "string is kept as is", payload: `{"sub":" Alice "}`, want: " Alice "},
		{name: "integer beyond float64 precision", payload: `{"sub":12345678901234567890}`, want: "12345678901234567890"},
		{name: "exponent", payload: `{"sub":1e6}`, want: "1e6"},
		{name: "negative decimal", payload: `{"sub":-1.50}`, want: "-1.50"},
		{name: "null", payload: `{"sub":null}`},
		{name: "absent", payload: `{}`},
		{name: "bool", payload: `{"sub":true}`, wantErr: true},
		{name: "object", payload: `{"sub":{"id":1}}`, wantErr: true},
		{name: "array", payload: `{"sub":["alice"]}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var claims Claims
			err := signPayload(t, tt.payload).Claims(testKey, &claims)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, claims.Subject)
		})
	}
}

// Tokens issued by /auth carry no subject, so their payload must not gain one.
func TestClaims_EmptySubjectOmitted(t *testing.T) {
	t.Parallel()

	out, err := json.Marshal(Claims{UserInfo: User{Username: "alice"}})
	require.NoError(t, err)
	require.NotContains(t, string(out), `"sub"`)
}
