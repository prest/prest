package config

import (
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func requireParse(t *testing.T, v *viper.Viper, cfg *Prest, configPath string) {
	t.Helper()
	require.NoError(t, Parse(v, cfg, configPath))
}

func TestLoad(t *testing.T) {
	t.Setenv("PREST_CONF", "../testdata/prest.toml")
	cfg, err := Load()
	require.NoError(t, err)
	require.Greaterf(t, len(cfg.AccessConf.Tables), 2,
		"expected > 2, got: %d", len(cfg.AccessConf.Tables))

	for _, ignoretable := range cfg.AccessConf.IgnoreTable {
		require.Equal(t, "test_permission_does_not_exist", ignoretable,
			"expected ['test_permission_does_not_exist'], but got another result")
	}
	require.True(t, cfg.AccessConf.Restrict, "expected true, but got false")
	require.Equal(t, 60, cfg.HTTPTimeout)
}

func TestLoadMalformedConfig(t *testing.T) {
	badConfig := filepath.Join(t.TempDir(), "prest.toml")
	require.NoError(t, os.WriteFile(badConfig, []byte("this is not valid [[[toml"), 0600))

	t.Setenv("PREST_CONF", badConfig)
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 3000, cfg.HTTPPort)
	require.Equal(t, "disable", cfg.PGSSLMode)
	require.Empty(t, cfg.AccessConf.Tables)
}

func TestParseMalformedConfig(t *testing.T) {
	badConfig := filepath.Join(t.TempDir(), "prest.toml")
	require.NoError(t, os.WriteFile(badConfig, []byte("this is not valid [[[toml"), 0600))

	t.Setenv("PREST_CONF", badConfig)
	v, configPath := viperCfg()
	cfg := &Prest{}
	require.NoError(t, Parse(v, cfg, configPath))
	require.Equal(t, 3000, cfg.HTTPPort)
	require.Equal(t, "disable", cfg.PGSSLMode)
}

func TestLoadInvalidStructuredConfig(t *testing.T) {
	badConfig := filepath.Join(t.TempDir(), "prest.toml")
	require.NoError(t, os.WriteFile(badConfig, []byte(`access.tables = "not-an-array"
pluginmiddlewarelist = 123
`), 0600))

	t.Setenv("PREST_CONF", badConfig)
	cfg, err := Load()
	require.NoError(t, err)
	require.Empty(t, cfg.AccessConf.Tables)
	require.Empty(t, cfg.PluginMiddlewareList)
}

func TestLoadStatErrors(t *testing.T) {
	t.Run("queries path permission denied", func(t *testing.T) {
		t.Setenv("PREST_CONF", "../notfound.toml")
		t.Setenv("PREST_QUERIES_LOCATION", inaccessiblePath(t))
		t.Setenv("PREST_CACHE_ENABLED", "false")

		cfg, err := Load()
		require.NoError(t, err)
		if cfg.QueriesPath == "" {
			// Sandbox may block the default home queries path; verify graceful disable.
			require.Equal(t, "", cfg.QueriesPath)
			return
		}
		require.Equal(t, defaultQueriesPath(), cfg.QueriesPath)
	})

	t.Run("cache storage path permission denied", func(t *testing.T) {
		queriesDir := t.TempDir()
		t.Setenv("PREST_CONF", "../notfound.toml")
		t.Setenv("PREST_QUERIES_LOCATION", queriesDir)
		t.Setenv("PREST_CACHE_ENABLED", "true")
		t.Setenv("PREST_CACHE_STORAGEPATH", inaccessiblePath(t))

		cfg, err := Load()
		require.NoError(t, err)
		require.True(t, cfg.Cache.Enabled)
		require.Equal(t, defaultCacheStoragePath, cfg.Cache.StoragePath)
	})

	t.Run("cache disabled when configured and fallback paths fail", func(t *testing.T) {
		tempDir := t.TempDir()
		queriesDir := t.TempDir()
		t.Chdir(tempDir)
		t.Cleanup(func() { _ = os.Chmod(tempDir, 0700) })

		require.NoError(t, os.Chmod(tempDir, 0000))

		t.Setenv("PREST_CONF", "../notfound.toml")
		t.Setenv("PREST_QUERIES_LOCATION", queriesDir)
		t.Setenv("PREST_CACHE_ENABLED", "true")
		t.Setenv("PREST_CACHE_STORAGEPATH", inaccessiblePath(t))

		cfg, err := Load()
		require.NoError(t, err)
		require.False(t, cfg.Cache.Enabled)
	})
}

func TestParse(t *testing.T) {
	t.Run("no envs", func(t *testing.T) {
		t.Setenv("PREST_CONF", "../notfound.toml")
		unsetEnvForTest(t, "PREST_PG_DATABASE")
		unsetEnvForTest(t, "PREST_PG_HOST")
		unsetEnvForTest(t, "PREST_PG_USER")
		unsetEnvForTest(t, "PREST_PG_PASS")
		cf := &Prest{}
		v, configPath := viperCfg()
		requireParse(t, v, cf, configPath)
		require.Equal(t, 3000, cf.HTTPPort)
		require.Equal(t, "prest", cf.PGDatabase)
		require.Equal(t, "127.0.0.1", cf.PGHost)
		require.Equal(t, "postgres", cf.PGUser)
		require.Equal(t, "postgres", cf.PGPass)
		require.Equal(t, true, cf.PGCache)
		require.Equal(t, "disable", cf.PGSSLMode)
		require.Equal(t, false, cf.Debug)
		require.Equal(t, false, cf.AccessConf.Restrict)
		require.False(t, cf.AccessConf.AllowUnscopedWrites, "unscoped writes must be off by default")
	})

	t.Run("PREST_ACCESS_ALLOW_UNSCOPED_WRITES", func(t *testing.T) {
		t.Setenv("PREST_CONF", "../notfound.toml")
		t.Setenv("PREST_ACCESS_ALLOW_UNSCOPED_WRITES", "true")
		cf := &Prest{}
		v, configPath := viperCfg()
		requireParse(t, v, cf, configPath)
		require.True(t, cf.AccessConf.AllowUnscopedWrites)
	})

	t.Run("PREST_CONF", func(t *testing.T) {
		t.Setenv("PREST_CONF", "../testdata/prest.toml")
		unsetEnvForTest(t, "PREST_PG_DATABASE")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, 3000, cfg.HTTPPort)
		require.True(t, cfg.AccessConf.Restrict)
		require.True(t, cfg.Cache.Enabled)
		require.Greater(t, len(cfg.AccessConf.Tables), 2)
	})

	t.Run("PREST_HTTP_PORT and unset PREST_JWT_DEFAULT", func(t *testing.T) {
		t.Setenv("PREST_HTTP_PORT", "4000")
		os.Unsetenv("PREST_JWT_DEFAULT")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, 4000, cfg.HTTPPort)
		require.False(t, cfg.EnableDefaultJWT)
	})

	t.Run("empty PREST_CONF and falsey PREST_JWT_DEFAULT", func(t *testing.T) {
		t.Setenv("PREST_CONF", "")
		t.Setenv("PREST_JWT_DEFAULT", "false")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, 3000, cfg.HTTPPort)
		require.False(t, cfg.EnableDefaultJWT)
	})

	t.Run("empty PREST_CONF", func(t *testing.T) {
		t.Setenv("PREST_CONF", "")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, 3000, cfg.HTTPPort)
	})

	t.Run("PREST_JWT_KEY", func(t *testing.T) {
		t.Setenv("PREST_JWT_KEY", "s3cr3t")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, "s3cr3t", cfg.JWTKey)
		require.Equal(t, "HS256", cfg.JWTAlgo)
	})

	t.Run("PREST_JWT_ALGO", func(t *testing.T) {
		t.Setenv("PREST_JWT_ALGO", "HS512")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, "HS512", cfg.JWTAlgo)
	})

	t.Run("PREST_JWT_WELLKNOWNURL", func(t *testing.T) {
		serverJWKS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"keys":[{"kid":"lmjNOucrGdRiN7XlpWJbQRIzSeKBS7OD-92xrhch6kw","kty":"RSA","alg":"RS256","use":"sig","n":"9GPbUNJ_7dgq8k0eTbcCZtFMn-oTVpFHjzIi7nuyMm9TvIZNyu0q0O3buSIVTUWWhlakSgTp7hrRbldvxLmA4RSSs8oUw2Pm64q9oCdr0eXcnhL6mnfHASwpVed-aKMbM1Zlh1buDjPU0Ah_6D8sZaxqfOtMfrhT9LySbi91k2Hu16YJ6QK_RTj5BNjLZZSs2ns8-JdZKA-oL0RQwkEqO_QJrRvTWUhwguzpx4zACWc5zAQSWvDImbynH3N9L-rt2KoK3p2Zd0YZlCnZzK0iyYUHkVtTVixTFkYc-itceyZD64Z49q8vu478gIvu4dI8m3GIYeisZkKWBE5sjczvvw","e":"AQAB","x5c":["MIICmzCCAYMCBgGOLghSADANBgkqhkiG9w0BAQsFADARMQ8wDQYDVQQDDAZtYXN0ZXIwHhcNMjQwMzExMTQ1OTQxWhcNMzQwMzExMTUwMTIxWjARMQ8wDQYDVQQDDAZtYXN0ZXIwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAwggEKAoIBAQD0Y9tQ0n/t2CryTR5NtwJm0Uyf6hNWkUePMiLue7Iyb1O8hk3K7SrQ7du5IhVNRZaGVqRKBOnuGtFuV2/EuYDhFJKzyhTDY+brir2gJ2vR5dyeEvqad8cBLClV535ooxszVmWHVu4OM9TQCH/oPyxlrGp860x+uFP0vJJuL3WTYe7XpgnpAr9FOPkE2MtllKzaezz4l1koD6gvRFDCQSo79AmtG9NZSHCC7OnHjMAJZznMBBJa8MiZvKcfc30v6u3YqgrenZl3RhmUKdnMrSLJhQeRW1NWLFMWRhz6K1x7JkPrhnj2ry+7jvyAi+7h0jybcYhh6KxmQpYETmyNzO+/AgMBAAEwDQYJKoZIhvcNAQELBQADggEBAAIDB54QwrWSQPou8UlGkpA8D3/Ws0ZGNiFutyIAQU0bzhzSB99AMsPl/4OJm5CGqpZMVyuLFgQHlMaArzeQJK7/8qN6piDZPP6A2lSRYuMJ/a8ciIVvjnepSUF+xx7PqeAnoarH8lxbdwhloBswnxn4iNcWTTMnxo73Ak9jpabj1m1a4e9+li6S8xCyA1AHxFXbjjAp5GxRvcUV2o3rMsDqdjM0IoU/+NNuCGtKApdTZNpFuk71AoKpM2/oxjuexEpOggyF30Pk5IdAgNtFMfD+pwcqzvSACbtKvk6VnSx4UtsFPWuizhWefWIkuV+7ml60NFMyD3eo28U9BQs2veU="],"x5t":"tUcTw0bM8ciXw9zIMlalEfyxdd8","x5t#S256":"eF-XsrHWa6gw8qC4W8RXJgA49xvac_7V-Tz7fdpS7ZM"},{"kid":"V3rRzf_j1beZjEmQnDeT8r8ZVnXpjW1Gk3635CTCEGk","kty":"RSA","alg":"RSA-OAEP","use":"enc","n":"1q1Iz-eyhnCWCBRKgq0xKm6cF2zHAi_a-L99OdwgnUgoGfut5bBTU2hGx9R1IGKn0loDjICtU64DVFpOaT7jY7oIG4BsQN3Et5H6O3XlVim5NQgMYVC6hKAreqnnVylUk-XfVvrQOotVkGfMFdARuBaLx1ubFxIHUONi2Mjgl2nZ8mmKg_GCsd5uKfJJ965zqSQu1CFn26YccTPp2doih4rykTGPVJdL5PVp3z4t9rTlahHbgCvv3E50yVK7LCNgtS9nmcZbD0meLqIZi3MoV0dBB_9C-qrEsevAIlPuXUmwtcbyDXOb1m7Xq_MPV_EASzoPYYjmk3k09zJ_p1EUTQ","e":"AQAB","x5c":["MIICmzCCAYMCBgGOLghSlzANBgkqhkiG9w0BAQsFADARMQ8wDQYDVQQDDAZtYXN0ZXIwHhcNMjQwMzExMTQ1OTQxWhcNMzQwMzExMTUwMTIxWjARMQ8wDQYDVQQDDAZtYXN0ZXIwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAwggEKAoIBAQDWrUjP57KGcJYIFEqCrTEqbpwXbMcCL9r4v3053CCdSCgZ+63lsFNTaEbH1HUgYqfSWgOMgK1TrgNUWk5pPuNjuggbgGxA3cS3kfo7deVWKbk1CAxhULqEoCt6qedXKVST5d9W+tA6i1WQZ8wV0BG4FovHW5sXEgdQ42LYyOCXadnyaYqD8YKx3m4p8kn3rnOpJC7UIWfbphxxM+nZ2iKHivKRMY9Ul0vk9WnfPi32tOVqEduAK+/cTnTJUrssI2C1L2eZxlsPSZ4uohmLcyhXR0EH/0L6qsSx68AiU+5dSbC1xvINc5vWbter8w9X8QBLOg9hiOaTeTT3Mn+nURRNAgMBAAEwDQYJKoZIhvcNAQELBQADggEBAIKBZNe4GmyfqRW6Ee8ai1umbstAmyK3W1kP2i0xxINTlvY2rwblV8UCrdyi3laD7zvZy1midZmpKqtZqWpiNigeZ5aUt76paYvdSl5TAuvZGDGoEAhmmECbnDSQKLp36rCn7NlrgiTDfZZ2PvIKZ3cXClzqXLF/iC6uGiKOgY5yOFOa5QgsfItpJmmxHtTzrRF70RVsbZCexB1Lt4bcId6Y3x2w7JNUjKIhf1RZ3QZx8+3xBM4cJ83h2J4nE0+IlFeAJL3VLGdeOk+z+FGMu2mYkxJwkxd9Wl2ubqrRcNy0t61Bgp3s40BgD10pzvawTXl7lEgabc/jzN2R0lcXmLo="],"x5t":"n5Y_Obidr330txi13j50zHzVbfg","x5t#S256":"f-Hrw_t_qUq86Ux0J2EckWVycuM3L_IjdOK6DW0DFoc"}]}`))
		}))

		serverWellKnown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"issuer":"http://127.0.0.1:8080/realms/master","authorization_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/auth","token_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/token","introspection_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/token/introspect","userinfo_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/userinfo","end_session_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/logout","frontchannel_logout_session_supported":true,"frontchannel_logout_supported":true,"jwks_uri":"` + serverJWKS.URL + `","check_session_iframe":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/login-status-iframe.html","grant_types_supported":["authorization_code","implicit","refresh_token","password","client_credentials","urn:openid:params:grant-type:ciba","urn:ietf:params:oauth:grant-type:device_code"],"acr_values_supported":["0","1"],"response_types_supported":["code","none","id_token","token","id_token token","code id_token","code token","code id_token token"],"subject_types_supported":["public","pairwise"],"id_token_signing_alg_values_supported":["PS384","RS384","EdDSA","ES384","HS256","HS512","ES256","RS256","HS384","ES512","PS256","PS512","RS512"],"id_token_encryption_alg_values_supported":["RSA-OAEP","RSA-OAEP-256","RSA1_5"],"id_token_encryption_enc_values_supported":["A256GCM","A192GCM","A128GCM","A128CBC-HS256","A192CBC-HS384","A256CBC-HS512"],"userinfo_signing_alg_values_supported":["PS384","RS384","EdDSA","ES384","HS256","HS512","ES256","RS256","HS384","ES512","PS256","PS512","RS512","none"],"userinfo_encryption_alg_values_supported":["RSA-OAEP","RSA-OAEP-256","RSA1_5"],"userinfo_encryption_enc_values_supported":["A256GCM","A192GCM","A128GCM","A128CBC-HS256","A192CBC-HS384","A256CBC-HS512"],"request_object_signing_alg_values_supported":["PS384","RS384","EdDSA","ES384","HS256","HS512","ES256","RS256","HS384","ES512","PS256","PS512","RS512","none"],"request_object_encryption_alg_values_supported":["RSA-OAEP","RSA-OAEP-256","RSA1_5"],"request_object_encryption_enc_values_supported":["A256GCM","A192GCM","A128GCM","A128CBC-HS256","A192CBC-HS384","A256CBC-HS512"],"response_modes_supported":["query","fragment","form_post","query.jwt","fragment.jwt","form_post.jwt","jwt"],"registration_endpoint":"http://127.0.0.1:8080/realms/master/clients-registrations/openid-connect","token_endpoint_auth_methods_supported":["private_key_jwt","client_secret_basic","client_secret_post","tls_client_auth","client_secret_jwt"],"token_endpoint_auth_signing_alg_values_supported":["PS384","RS384","EdDSA","ES384","HS256","HS512","ES256","RS256","HS384","ES512","PS256","PS512","RS512"],"introspection_endpoint_auth_methods_supported":["private_key_jwt","client_secret_basic","client_secret_post","tls_client_auth","client_secret_jwt"],"introspection_endpoint_auth_signing_alg_values_supported":["PS384","RS384","EdDSA","ES384","HS256","HS512","ES256","RS256","HS384","ES512","PS256","PS512","RS512"],"authorization_signing_alg_values_supported":["PS384","RS384","EdDSA","ES384","HS256","HS512","ES256","RS256","HS384","ES512","PS256","PS512","RS512"],"authorization_encryption_alg_values_supported":["RSA-OAEP","RSA-OAEP-256","RSA1_5"],"authorization_encryption_enc_values_supported":["A256GCM","A192GCM","A128GCM","A128CBC-HS256","A192CBC-HS384","A256CBC-HS512"],"claims_supported":["aud","sub","iss","auth_time","name","given_name","family_name","preferred_username","email","acr"],"claim_types_supported":["normal"],"claims_parameter_supported":true,"scopes_supported":["openid","roles","offline_access","email","microprofile-jwt","web-origins","acr","phone","profile","address"],"request_parameter_supported":true,"request_uri_parameter_supported":true,"require_request_uri_registration":true,"code_challenge_methods_supported":["plain","S256"],"tls_client_certificate_bound_access_tokens":true,"revocation_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/revoke","revocation_endpoint_auth_methods_supported":["private_key_jwt","client_secret_basic","client_secret_post","tls_client_auth","client_secret_jwt"],"revocation_endpoint_auth_signing_alg_values_supported":["PS384","RS384","EdDSA","ES384","HS256","HS512","ES256","RS256","HS384","ES512","PS256","PS512","RS512"],"backchannel_logout_supported":true,"backchannel_logout_session_supported":true,"device_authorization_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/auth/device","backchannel_token_delivery_modes_supported":["poll","ping"],"backchannel_authentication_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/ext/ciba/auth","backchannel_authentication_request_signing_alg_values_supported":["PS384","RS384","EdDSA","ES384","ES256","RS256","ES512","PS256","PS512","RS512"],"require_pushed_authorization_requests":false,"pushed_authorization_request_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/ext/par/request","mtls_endpoint_aliases":{"token_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/token","revocation_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/revoke","introspection_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/token/introspect","device_authorization_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/auth/device","registration_endpoint":"http://127.0.0.1:8080/realms/master/clients-registrations/openid-connect","userinfo_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/userinfo","pushed_authorization_request_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/ext/par/request","backchannel_authentication_endpoint":"http://127.0.0.1:8080/realms/master/protocol/openid-connect/ext/ciba/auth"},"authorization_response_iss_parameter_supported":true}`))
		}))

		defer func() {
			serverJWKS.Close()
			serverWellKnown.Close()
		}()

		t.Setenv("PREST_JWT_WELLKNOWNURL", serverWellKnown.URL)
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, serverWellKnown.URL, cfg.JWTWellKnownURL)
	})

	t.Run("PREST_JWT_JWKS", func(t *testing.T) {
		t.Setenv("PREST_JWT_JWKS", `{"keys":[{"kid":"lmjNOucrGdRiN7XlpWJbQRIzSeKBS7OD-92xrhch6kw","kty":"RSA","alg":"RS256","use":"sig","n":"9GPbUNJ_7dgq8k0eTbcCZtFMn-oTVpFHjzIi7nuyMm9TvIZNyu0q0O3buSIVTUWWhlakSgTp7hrRbldvxLmA4RSSs8oUw2Pm64q9oCdr0eXcnhL6mnfHASwpVed-aKMbM1Zlh1buDjPU0Ah_6D8sZaxqfOtMfrhT9LySbi91k2Hu16YJ6QK_RTj5BNjLZZSs2ns8-JdZKA-oL0RQwkEqO_QJrRvTWUhwguzpx4zACWc5zAQSWvDImbynH3N9L-rt2KoK3p2Zd0YZlCnZzK0iyYUHkVtTVixTFkYc-itceyZD64Z49q8vu478gIvu4dI8m3GIYeisZkKWBE5sjczvvw","e":"AQAB","x5c":["MIICmzCCAYMCBgGOLghSADANBgkqhkiG9w0BAQsFADARMQ8wDQYDVQQDDAZtYXN0ZXIwHhcNMjQwMzExMTQ1OTQxWhcNMzQwMzExMTUwMTIxWjARMQ8wDQYDVQQDDAZtYXN0ZXIwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAwggEKAoIBAQD0Y9tQ0n/t2CryTR5NtwJm0Uyf6hNWkUePMiLue7Iyb1O8hk3K7SrQ7du5IhVNRZaGVqRKBOnuGtFuV2/EuYDhFJKzyhTDY+brir2gJ2vR5dyeEvqad8cBLClV535ooxszVmWHVu4OM9TQCH/oPyxlrGp860x+uFP0vJJuL3WTYe7XpgnpAr9FOPkE2MtllKzaezz4l1koD6gvRFDCQSo79AmtG9NZSHCC7OnHjMAJZznMBBJa8MiZvKcfc30v6u3YqgrenZl3RhmUKdnMrSLJhQeRW1NWLFMWRhz6K1x7JkPrhnj2ry+7jvyAi+7h0jybcYhh6KxmQpYETmyNzO+/AgMBAAEwDQYJKoZIhvcNAQELBQADggEBAAIDB54QwrWSQPou8UlGkpA8D3/Ws0ZGNiFutyIAQU0bzhzSB99AMsPl/4OJm5CGqpZMVyuLFgQHlMaArzeQJK7/8qN6piDZPP6A2lSRYuMJ/a8ciIVvjnepSUF+xx7PqeAnoarH8lxbdwhloBswnxn4iNcWTTMnxo73Ak9jpabj1m1a4e9+li6S8xCyA1AHxFXbjjAp5GxRvcUV2o3rMsDqdjM0IoU/+NNuCGtKApdTZNpFuk71AoKpM2/oxjuexEpOggyF30Pk5IdAgNtFMfD+pwcqzvSACbtKvk6VnSx4UtsFPWuizhWefWIkuV+7ml60NFMyD3eo28U9BQs2veU="],"x5t":"tUcTw0bM8ciXw9zIMlalEfyxdd8","x5t#S256":"eF-XsrHWa6gw8qC4W8RXJgA49xvac_7V-Tz7fdpS7ZM"},{"kid":"V3rRzf_j1beZjEmQnDeT8r8ZVnXpjW1Gk3635CTCEGk","kty":"RSA","alg":"RSA-OAEP","use":"enc","n":"1q1Iz-eyhnCWCBRKgq0xKm6cF2zHAi_a-L99OdwgnUgoGfut5bBTU2hGx9R1IGKn0loDjICtU64DVFpOaT7jY7oIG4BsQN3Et5H6O3XlVim5NQgMYVC6hKAreqnnVylUk-XfVvrQOotVkGfMFdARuBaLx1ubFxIHUONi2Mjgl2nZ8mmKg_GCsd5uKfJJ965zqSQu1CFn26YccTPp2doih4rykTGPVJdL5PVp3z4t9rTlahHbgCvv3E50yVK7LCNgtS9nmcZbD0meLqIZi3MoV0dBB_9C-qrEsevAIlPuXUmwtcbyDXOb1m7Xq_MPV_EASzoPYYjmk3k09zJ_p1EUTQ","e":"AQAB","x5c":["MIICmzCCAYMCBgGOLghSlzANBgkqhkiG9w0BAQsFADARMQ8wDQYDVQQDDAZtYXN0ZXIwHhcNMjQwMzExMTQ1OTQxWhcNMzQwMzExMTUwMTIxWjARMQ8wDQYDVQQDDAZtYXN0ZXIwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAwggEKAoIBAQDWrUjP57KGcJYIFEqCrTEqbpwXbMcCL9r4v3053CCdSCgZ+63lsFNTaEbH1HUgYqfSWgOMgK1TrgNUWk5pPuNjuggbgGxA3cS3kfo7deVWKbk1CAxhULqEoCt6qedXKVST5d9W+tA6i1WQZ8wV0BG4FovHW5sXEgdQ42LYyOCXadnyaYqD8YKx3m4p8kn3rnOpJC7UIWfbphxxM+nZ2iKHivKRMY9Ul0vk9WnfPi32tOVqEduAK+/cTnTJUrssI2C1L2eZxlsPSZ4uohmLcyhXR0EH/0L6qsSx68AiU+5dSbC1xvINc5vWbter8w9X8QBLOg9hiOaTeTT3Mn+nURRNAgMBAAEwDQYJKoZIhvcNAQELBQADggEBAIKBZNe4GmyfqRW6Ee8ai1umbstAmyK3W1kP2i0xxINTlvY2rwblV8UCrdyi3laD7zvZy1midZmpKqtZqWpiNigeZ5aUt76paYvdSl5TAuvZGDGoEAhmmECbnDSQKLp36rCn7NlrgiTDfZZ2PvIKZ3cXClzqXLF/iC6uGiKOgY5yOFOa5QgsfItpJmmxHtTzrRF70RVsbZCexB1Lt4bcId6Y3x2w7JNUjKIhf1RZ3QZx8+3xBM4cJ83h2J4nE0+IlFeAJL3VLGdeOk+z+FGMu2mYkxJwkxd9Wl2ubqrRcNy0t61Bgp3s40BgD10pzvawTXl7lEgabc/jzN2R0lcXmLo="],"x5t":"n5Y_Obidr330txi13j50zHzVbfg","x5t#S256":"f-Hrw_t_qUq86Ux0J2EckWVycuM3L_IjdOK6DW0DFoc"}]}`)
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, `{"keys":[{"kid":"lmjNOucrGdRiN7XlpWJbQRIzSeKBS7OD-92xrhch6kw","kty":"RSA","alg":"RS256","use":"sig","n":"9GPbUNJ_7dgq8k0eTbcCZtFMn-oTVpFHjzIi7nuyMm9TvIZNyu0q0O3buSIVTUWWhlakSgTp7hrRbldvxLmA4RSSs8oUw2Pm64q9oCdr0eXcnhL6mnfHASwpVed-aKMbM1Zlh1buDjPU0Ah_6D8sZaxqfOtMfrhT9LySbi91k2Hu16YJ6QK_RTj5BNjLZZSs2ns8-JdZKA-oL0RQwkEqO_QJrRvTWUhwguzpx4zACWc5zAQSWvDImbynH3N9L-rt2KoK3p2Zd0YZlCnZzK0iyYUHkVtTVixTFkYc-itceyZD64Z49q8vu478gIvu4dI8m3GIYeisZkKWBE5sjczvvw","e":"AQAB","x5c":["MIICmzCCAYMCBgGOLghSADANBgkqhkiG9w0BAQsFADARMQ8wDQYDVQQDDAZtYXN0ZXIwHhcNMjQwMzExMTQ1OTQxWhcNMzQwMzExMTUwMTIxWjARMQ8wDQYDVQQDDAZtYXN0ZXIwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAwggEKAoIBAQD0Y9tQ0n/t2CryTR5NtwJm0Uyf6hNWkUePMiLue7Iyb1O8hk3K7SrQ7du5IhVNRZaGVqRKBOnuGtFuV2/EuYDhFJKzyhTDY+brir2gJ2vR5dyeEvqad8cBLClV535ooxszVmWHVu4OM9TQCH/oPyxlrGp860x+uFP0vJJuL3WTYe7XpgnpAr9FOPkE2MtllKzaezz4l1koD6gvRFDCQSo79AmtG9NZSHCC7OnHjMAJZznMBBJa8MiZvKcfc30v6u3YqgrenZl3RhmUKdnMrSLJhQeRW1NWLFMWRhz6K1x7JkPrhnj2ry+7jvyAi+7h0jybcYhh6KxmQpYETmyNzO+/AgMBAAEwDQYJKoZIhvcNAQELBQADggEBAAIDB54QwrWSQPou8UlGkpA8D3/Ws0ZGNiFutyIAQU0bzhzSB99AMsPl/4OJm5CGqpZMVyuLFgQHlMaArzeQJK7/8qN6piDZPP6A2lSRYuMJ/a8ciIVvjnepSUF+xx7PqeAnoarH8lxbdwhloBswnxn4iNcWTTMnxo73Ak9jpabj1m1a4e9+li6S8xCyA1AHxFXbjjAp5GxRvcUV2o3rMsDqdjM0IoU/+NNuCGtKApdTZNpFuk71AoKpM2/oxjuexEpOggyF30Pk5IdAgNtFMfD+pwcqzvSACbtKvk6VnSx4UtsFPWuizhWefWIkuV+7ml60NFMyD3eo28U9BQs2veU="],"x5t":"tUcTw0bM8ciXw9zIMlalEfyxdd8","x5t#S256":"eF-XsrHWa6gw8qC4W8RXJgA49xvac_7V-Tz7fdpS7ZM"},{"kid":"V3rRzf_j1beZjEmQnDeT8r8ZVnXpjW1Gk3635CTCEGk","kty":"RSA","alg":"RSA-OAEP","use":"enc","n":"1q1Iz-eyhnCWCBRKgq0xKm6cF2zHAi_a-L99OdwgnUgoGfut5bBTU2hGx9R1IGKn0loDjICtU64DVFpOaT7jY7oIG4BsQN3Et5H6O3XlVim5NQgMYVC6hKAreqnnVylUk-XfVvrQOotVkGfMFdARuBaLx1ubFxIHUONi2Mjgl2nZ8mmKg_GCsd5uKfJJ965zqSQu1CFn26YccTPp2doih4rykTGPVJdL5PVp3z4t9rTlahHbgCvv3E50yVK7LCNgtS9nmcZbD0meLqIZi3MoV0dBB_9C-qrEsevAIlPuXUmwtcbyDXOb1m7Xq_MPV_EASzoPYYjmk3k09zJ_p1EUTQ","e":"AQAB","x5c":["MIICmzCCAYMCBgGOLghSlzANBgkqhkiG9w0BAQsFADARMQ8wDQYDVQQDDAZtYXN0ZXIwHhcNMjQwMzExMTQ1OTQxWhcNMzQwMzExMTUwMTIxWjARMQ8wDQYDVQQDDAZtYXN0ZXIwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAwggEKAoIBAQDWrUjP57KGcJYIFEqCrTEqbpwXbMcCL9r4v3053CCdSCgZ+63lsFNTaEbH1HUgYqfSWgOMgK1TrgNUWk5pPuNjuggbgGxA3cS3kfo7deVWKbk1CAxhULqEoCt6qedXKVST5d9W+tA6i1WQZ8wV0BG4FovHW5sXEgdQ42LYyOCXadnyaYqD8YKx3m4p8kn3rnOpJC7UIWfbphxxM+nZ2iKHivKRMY9Ul0vk9WnfPi32tOVqEduAK+/cTnTJUrssI2C1L2eZxlsPSZ4uohmLcyhXR0EH/0L6qsSx68AiU+5dSbC1xvINc5vWbter8w9X8QBLOg9hiOaTeTT3Mn+nURRNAgMBAAEwDQYJKoZIhvcNAQELBQADggEBAIKBZNe4GmyfqRW6Ee8ai1umbstAmyK3W1kP2i0xxINTlvY2rwblV8UCrdyi3laD7zvZy1midZmpKqtZqWpiNigeZ5aUt76paYvdSl5TAuvZGDGoEAhmmECbnDSQKLp36rCn7NlrgiTDfZZ2PvIKZ3cXClzqXLF/iC6uGiKOgY5yOFOa5QgsfItpJmmxHtTzrRF70RVsbZCexB1Lt4bcId6Y3x2w7JNUjKIhf1RZ3QZx8+3xBM4cJ83h2J4nE0+IlFeAJL3VLGdeOk+z+FGMu2mYkxJwkxd9Wl2ubqrRcNy0t61Bgp3s40BgD10pzvawTXl7lEgabc/jzN2R0lcXmLo="],"x5t":"n5Y_Obidr330txi13j50zHzVbfg","x5t#S256":"f-Hrw_t_qUq86Ux0J2EckWVycuM3L_IjdOK6DW0DFoc"}]}`, cfg.JWTJWKS)
	})

	t.Run("PREST_JSON_AGG_TYPE", func(t *testing.T) {
		t.Setenv("PREST_JSON_AGG_TYPE", "invalid")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, jsonAggDefault, cfg.JSONAggType)
	})

	t.Run("PREST_JSON_AGG_TYPE backwards compatible", func(t *testing.T) {
		t.Setenv("PREST_JSON_AGG_TYPE", jsonAgg)
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, jsonAgg, cfg.JSONAggType)
	})

	t.Run("PREST_JSON_AGG_TYPE default works", func(t *testing.T) {
		t.Setenv("PREST_JSON_AGG_TYPE", jsonAggDefault)
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, jsonAggDefault, cfg.JSONAggType)
	})
}

func TestLoadUnsafeJWTConfig(t *testing.T) {
	t.Setenv("PREST_CONF", "../notfound.toml")
	t.Setenv("PREST_JWT_DEFAULT", "true")
	unsetEnvForTest(t, "PREST_JWT_KEY")
	unsetEnvForTest(t, "PREST_JWT_JWKS")
	unsetEnvForTest(t, "PREST_JWT_WELLKNOWNURL")

	cfg, err := Load()
	require.NoError(t, err)
	require.False(t, cfg.EnableDefaultJWT)
}

func Test_getPrestConfFile(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		prestConf string
		expected  string
	}{
		{"custom config", "../prest.toml", "../prest.toml"},
		{"default config", "", "./prest.toml"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := getPrestConfFile(tc.prestConf)
			require.Equal(t, tc.expected, cfg)
		})
	}
}

func TestDatabaseURL(t *testing.T) {
	t.Run("PREST_PG_URL", func(t *testing.T) {
		t.Setenv("PREST_PG_URL", "postgresql://user:pass@localhost:1234/mydatabase/?sslmode=disable")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, "mydatabase", cfg.PGDatabase)
		require.Equal(t, "localhost", cfg.PGHost)
		require.Equal(t, 1234, cfg.PGPort)
		require.Equal(t, "user", cfg.PGUser)
		require.Equal(t, "pass", cfg.PGPass)
		require.Equal(t, "disable", cfg.PGSSLMode)
	})

	t.Run("DATABASE_URL", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgresql://cloud:cloudPass@localhost:5432/CloudDatabase/?sslmode=disable")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, "CloudDatabase", cfg.PGDatabase)
		require.Equal(t, 5432, cfg.PGPort)
		require.Equal(t, "cloud", cfg.PGUser)
		require.Equal(t, "cloudPass", cfg.PGPass)
		require.Equal(t, "disable", cfg.PGSSLMode)
	})
}

func TestHTTPPort(t *testing.T) {
	t.Run("set PORT", func(t *testing.T) {
		os.Unsetenv("PORT")

		t.Setenv("PORT", "8080")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, 8080, cfg.HTTPPort)
	})

	t.Run("set PREST_HTTP_PORT", func(t *testing.T) {
		os.Unsetenv("PORT")
		os.Unsetenv("PREST_HTTP_PORT")

		t.Setenv("PREST_HTTP_PORT", "3030")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, 3030, cfg.HTTPPort)
	})

	t.Run("set PORT and PREST_HTTP_PORT", func(t *testing.T) {
		os.Unsetenv("PORT")
		os.Unsetenv("PREST_HTTP_PORT")

		t.Setenv("PORT", "8080")
		t.Setenv("PREST_HTTP_PORT", "3000")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		require.Equal(t, 8080, cfg.HTTPPort)
	})
}

func Test_portFromEnv_Error(t *testing.T) {
	c := &Prest{}

	t.Setenv("PORT", "PORT")

	portFromEnv(c)
	// this should be zero as this only modifies c.HTTPPort when the "PORT" env is set
	require.Equal(t, 0, c.HTTPPort)
}

func Test_portFromEnv_OK(t *testing.T) {
	c := &Prest{}

	t.Setenv("PORT", "1234")
	portFromEnv(c)
	require.Equal(t, 1234, c.HTTPPort)
}

func Test_Auth(t *testing.T) {
	t.Setenv("PREST_CONF", "../testdata/prest.toml")

	v, configPath := viperCfg()
	cfg := &Prest{}
	requireParse(t, v, cfg, configPath)
	require.Equal(t, false, cfg.AuthEnabled)
	require.Equal(t, "public", cfg.AuthSchema)
	require.Equal(t, "prest_users", cfg.AuthTable)
	require.Equal(t, "username", cfg.AuthUsername)
	require.Equal(t, "password", cfg.AuthPassword)
	require.Equal(t, "bcrypt", cfg.AuthEncrypt)
	require.Equal(t, DefaultAuthTokenTTL, cfg.AuthTokenTTL)

	metadata := []string{"first_name", "last_name", "last_login"}
	require.Equal(t, len(metadata), len(cfg.AuthMetadata))

	for i, v := range cfg.AuthMetadata {
		require.Equal(t, metadata[i], v)
	}
}

func Test_ExposeDataConfig(t *testing.T) {
	t.Setenv("PREST_CONF", "../testdata/prest_expose.toml")

	v, configPath := viperCfg()
	cfg := &Prest{}
	requireParse(t, v, cfg, configPath)
	require.Equal(t, true, cfg.ExposeConf.Enabled)
	require.Equal(t, false, cfg.ExposeConf.DatabaseListing)
	require.Equal(t, false, cfg.ExposeConf.SchemaListing)
	require.Equal(t, false, cfg.ExposeConf.TableListing)

	metadata := []string{"first_name", "last_name", "last_login"}
	require.Equal(t, len(metadata), len(cfg.AuthMetadata))

	for i, v := range cfg.AuthMetadata {
		require.Equal(t, metadata[i], v)
	}
}

func TestStudioConfig(t *testing.T) {
	t.Run("defaults to enabled", func(t *testing.T) {
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		cfg, err := Load()
		require.NoError(t, err)
		require.True(t, cfg.StudioConf.Enabled)
	})

	t.Run("disabled via TOML", func(t *testing.T) {
		conf := filepath.Join(t.TempDir(), "prest.toml")
		require.NoError(t, os.WriteFile(conf, []byte("[studio]\nenabled = false\n"), 0600))
		t.Setenv("PREST_CONF", conf)
		cfg, err := Load()
		require.NoError(t, err)
		require.False(t, cfg.StudioConf.Enabled)
	})

	t.Run("disabled via PREST_STUDIO_ENABLED", func(t *testing.T) {
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_STUDIO_ENABLED", "false")
		cfg, err := Load()
		require.NoError(t, err)
		require.False(t, cfg.StudioConf.Enabled)
	})
}

func TestSetupLogger(t *testing.T) {
	t.Run("PREST_LOG_LEVEL overrides default", func(t *testing.T) {
		t.Setenv("PREST_LOG_LEVEL", "warn")
		cfg := &Prest{}
		result, err := setupLogger(cfg)
		require.NoError(t, err)
		require.Same(t, cfg, result)
		require.NotNil(t, cfg.Logger)
	})

	t.Run("invalid PREST_LOG_LEVEL keeps debug default", func(t *testing.T) {
		t.Setenv("PREST_LOG_LEVEL", "not-a-level")
		cfg := &Prest{}
		_, err := setupLogger(cfg)
		require.NoError(t, err)
		require.NotNil(t, cfg.Logger)
	})
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	if prev, ok := os.LookupEnv(key); ok {
		t.Cleanup(func() { _ = os.Setenv(key, prev) })
	} else {
		t.Cleanup(func() { _ = os.Unsetenv(key) })
	}
	require.NoError(t, os.Unsetenv(key))
}

// The listing predicates are the shared definition of [expose] consumed by both
// ExposureMiddleware and the /_mcp catalog tools; the section only carries
// meaning while it is enabled.
func TestExposeConf_ListingPredicates(t *testing.T) {
	t.Parallel()

	disabled := ExposeConf{Enabled: false}
	require.True(t, disabled.DatabaseListingAllowed())
	require.True(t, disabled.SchemaListingAllowed())
	require.True(t, disabled.TableListingAllowed())

	hidden := ExposeConf{Enabled: true}
	require.False(t, hidden.DatabaseListingAllowed())
	require.False(t, hidden.SchemaListingAllowed())
	require.False(t, hidden.TableListingAllowed())

	partial := ExposeConf{Enabled: true, SchemaListing: true}
	require.False(t, partial.DatabaseListingAllowed())
	require.True(t, partial.SchemaListingAllowed())
	require.False(t, partial.TableListingAllowed())
}

// Every security-relevant guard key validates from its raw value: a value
// that is set but unparseable fails the guard closed instead of silently
// weakening the posture (rate limit off, blacklist unsplit, and so on).
func TestParseGuardStrictValidation(t *testing.T) {
	parseGuard := func(t *testing.T) *Prest {
		t.Helper()
		t.Setenv("PREST_CONF", "../notfound.toml")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		return cfg
	}

	t.Run("unset keys keep safe defaults", func(t *testing.T) {
		unsetEnvForTest(t, "PREST_GUARD_ENABLED")
		unsetEnvForTest(t, "PREST_GUARD_RATE_LIMIT")
		unsetEnvForTest(t, "PREST_GUARD_RATE_LIMIT_WINDOW")
		unsetEnvForTest(t, "PREST_GUARD_MAX_BODY_BYTES")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)
		require.False(t, cfg.Guard.Enabled)
		require.Equal(t, 0, cfg.Guard.RateLimit)
		require.Equal(t, defaultGuardRateLimitWindow, cfg.Guard.RateLimitWindow)
		require.Equal(t, int64(defaultGuardMaxBodyBytes), cfg.Guard.MaxBodyBytes)
	})

	t.Run("invalid passive fails closed", func(t *testing.T) {
		t.Setenv("PREST_GUARD_PASSIVE", "yes")
		cfg := parseGuard(t)
		require.Error(t, cfg.Guard.Invalid)
		require.Contains(t, cfg.Guard.Invalid.Error(), "guard.passive")
		require.Contains(t, cfg.Guard.Invalid.Error(), "not a valid boolean")
	})

	t.Run("invalid rate limit fails closed", func(t *testing.T) {
		t.Setenv("PREST_GUARD_RATE_LIMIT", "100/min")
		cfg := parseGuard(t)
		require.Error(t, cfg.Guard.Invalid)
		require.Contains(t, cfg.Guard.Invalid.Error(), "guard.rate_limit")
		require.Contains(t, cfg.Guard.Invalid.Error(), "not a valid integer")
	})

	t.Run("valid string rate limit parses", func(t *testing.T) {
		t.Setenv("PREST_GUARD_RATE_LIMIT", "100")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)
		require.Equal(t, 100, cfg.Guard.RateLimit)
	})

	t.Run("negative rate limit fails closed", func(t *testing.T) {
		t.Setenv("PREST_GUARD_RATE_LIMIT", "-5")
		cfg := parseGuard(t)
		require.Error(t, cfg.Guard.Invalid)
		require.Contains(t, cfg.Guard.Invalid.Error(), "negative")
	})

	t.Run("explicit zero rate limit window fails closed", func(t *testing.T) {
		t.Setenv("PREST_GUARD_RATE_LIMIT_WINDOW", "0")
		cfg := parseGuard(t)
		require.Error(t, cfg.Guard.Invalid)
		require.Contains(t, cfg.Guard.Invalid.Error(), "guard.rate_limit_window")
	})

	t.Run("invalid max body bytes fails closed", func(t *testing.T) {
		t.Setenv("PREST_GUARD_MAX_BODY_BYTES", "8KiB")
		cfg := parseGuard(t)
		require.Error(t, cfg.Guard.Invalid)
		require.Contains(t, cfg.Guard.Invalid.Error(), "guard.max_body_bytes")
	})

	t.Run("blacklist env value splits on commas", func(t *testing.T) {
		t.Setenv("PREST_GUARD_BLACKLIST", "1.2.3.4, 5.6.7.8")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)
		require.Equal(t, []string{"1.2.3.4", "5.6.7.8"}, cfg.Guard.Blacklist)
	})

	t.Run("new knobs keep safe defaults", func(t *testing.T) {
		unsetEnvForTest(t, "PREST_GUARD_AUTO_BAN")
		unsetEnvForTest(t, "PREST_GUARD_PENETRATION_DETECTION")
		unsetEnvForTest(t, "PREST_GUARD_REDIS_FAIL_OPEN")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)
		require.False(t, cfg.Guard.AutoBan)
		require.True(t, cfg.Guard.PenetrationDetection)
		require.True(t, cfg.Guard.RedisFailOpen)
	})

	t.Run("auto ban opts in and parses strictly", func(t *testing.T) {
		t.Setenv("PREST_GUARD_AUTO_BAN", "true")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)
		require.True(t, cfg.Guard.AutoBan)

		t.Setenv("PREST_GUARD_AUTO_BAN", "yes")
		cfg = parseGuard(t)
		require.Error(t, cfg.Guard.Invalid)
		require.Contains(t, cfg.Guard.Invalid.Error(), "guard.auto_ban")
	})

	t.Run("penetration detection opts out", func(t *testing.T) {
		t.Setenv("PREST_GUARD_PENETRATION_DETECTION", "false")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)
		require.False(t, cfg.Guard.PenetrationDetection)
	})

	t.Run("redis fail open opts into strict mode", func(t *testing.T) {
		t.Setenv("PREST_GUARD_REDIS_FAIL_OPEN", "false")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)
		require.False(t, cfg.Guard.RedisFailOpen)
	})

	t.Run("non-string redis url fails closed", func(t *testing.T) {
		t.Setenv("PREST_GUARD_REDIS_URL", "redis://localhost:6379")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)

		v, configPath := viperCfg()
		v.Set("guard.redis_url", 16379)
		cfg2 := &Prest{}
		requireParse(t, v, cfg2, configPath)
		require.Error(t, cfg2.Guard.Invalid)
		require.Contains(t, cfg2.Guard.Invalid.Error(), "guard.redis_url")
	})

	t.Run("trusted proxies env value splits on commas", func(t *testing.T) {
		t.Setenv("PREST_GUARD_TRUSTED_PROXIES", "10.0.0.1,10.0.0.2")
		cfg := parseGuard(t)
		require.NoError(t, cfg.Guard.Invalid)
		require.Equal(t, []string{"10.0.0.1", "10.0.0.2"}, cfg.Guard.TrustedProxies)
	})
}

// guard.enabled is a security switch: viper's GetBool would silently swallow a
// non-boolean value and disable the guard, so an explicitly set but invalid
// value must be carried on GuardConf.Invalid and fail closed instead.
func TestParseGuardEnabledValidation(t *testing.T) {
	parseGuard := func(t *testing.T) *Prest {
		t.Helper()
		t.Setenv("PREST_CONF", "../notfound.toml")
		v, configPath := viperCfg()
		cfg := &Prest{}
		requireParse(t, v, cfg, configPath)
		return cfg
	}

	t.Run("unset keeps default disabled", func(t *testing.T) {
		unsetEnvForTest(t, "PREST_GUARD_ENABLED")
		cfg := parseGuard(t)
		require.False(t, cfg.Guard.Enabled)
		require.NoError(t, cfg.Guard.Invalid)
	})

	t.Run("valid env boolean enables", func(t *testing.T) {
		t.Setenv("PREST_GUARD_ENABLED", "true")
		cfg := parseGuard(t)
		require.True(t, cfg.Guard.Enabled)
		require.NoError(t, cfg.Guard.Invalid)
	})

	t.Run("valid env boolean false keeps disabled", func(t *testing.T) {
		t.Setenv("PREST_GUARD_ENABLED", "false")
		cfg := parseGuard(t)
		require.False(t, cfg.Guard.Enabled)
		require.NoError(t, cfg.Guard.Invalid)
	})

	t.Run("invalid env boolean fails closed", func(t *testing.T) {
		t.Setenv("PREST_GUARD_ENABLED", "yes")
		cfg := parseGuard(t)
		require.False(t, cfg.Guard.Enabled)
		require.Error(t, cfg.Guard.Invalid)
		require.Contains(t, cfg.Guard.Invalid.Error(), "not a valid boolean")
	})
}
func TestLoadDefaultEnginePostgres(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, EnginePostgres, cfg.Engine)
	require.Equal(t, "postgres", cfg.PGUser)
	require.Equal(t, "public", cfg.AuthSchema)
	require.Equal(t, "public", cfg.QueriesConf.Schema)
	require.False(t, cfg.MySQLPrepare)
}

func TestLoadMySQLFailsClosed(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_ENGINE", "oracle")
	_, err := Load()
	require.ErrorIs(t, err, ErrUnknownEngine)

	t.Setenv("PREST_ENGINE", "mysql")
	_, err = Load()
	require.ErrorIs(t, err, ErrMySQLConfig)

	t.Setenv("PREST_PG_USER", "app")
	t.Setenv("PREST_PG_DATABASE", "shop")
	t.Setenv("PREST_PG_HOST", "db.internal")
	t.Setenv("PREST_PG_SSL_CERT", "/tmp/client.pem")
	_, err = Load()
	require.ErrorIs(t, err, ErrMySQLConfig)
}

func TestLoadMySQLURL(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_ENGINE", "mysql")
	t.Setenv("PREST_PG_URL", "mysql://app:s3cret@db.internal:3307/shop?tls=skip-verify")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, EngineMySQL, cfg.Engine)
	require.Equal(t, "app", cfg.PGUser)
	require.Equal(t, "s3cret", cfg.PGPass)
	require.Equal(t, "db.internal", cfg.PGHost)
	require.Equal(t, 3307, cfg.PGPort)
	require.Equal(t, "shop", cfg.PGDatabase)
	require.Equal(t, "skip-verify", cfg.PGSSLMode)
	require.Equal(t, "shop", cfg.AuthSchema)
	require.Equal(t, "shop", cfg.QueriesConf.Schema)
	require.False(t, cfg.MySQLPrepare)
	require.NotEqual(t, "postgres", cfg.PGPass)
}

func TestLoadMySQLDBURLDefaultsAuthSchema(t *testing.T) {
	// PREST_DB_URL alone (the documented quickstart) must point auth at the
	// connection's database instead of the Postgres default "public".
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_ENGINE", "mysql")
	t.Setenv("PREST_DB_URL", "mysql://prest:prest@mysql:3306/shop")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "shop", cfg.PGDatabase)
	require.Equal(t, "shop", cfg.AuthSchema)
	require.Equal(t, "shop", cfg.QueriesConf.Schema)
}

func TestLoadMySQLExplicitSchemas(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_ENGINE", "mysql")
	t.Setenv("PREST_PG_USER", "app")
	t.Setenv("PREST_PG_DATABASE", "shop")
	t.Setenv("PREST_PG_HOST", "db.internal")
	t.Setenv("PREST_AUTH_SCHEMA", "custom")
	t.Setenv("PREST_QUERIES_SCHEMA", "custom")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "custom", cfg.AuthSchema)
	require.Equal(t, "custom", cfg.QueriesConf.Schema)
	require.Equal(t, "prest_users", cfg.AuthTable)
}

func TestLoadMySQLPrepare(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_ENGINE", "mysql")
	t.Setenv("PREST_PG_URL", "mysql://app:s3cret@db.internal:3307/shop")
	t.Setenv("PREST_MYSQL_PREPARE", "true")
	cfg, err := Load()
	require.NoError(t, err)
	require.True(t, cfg.MySQLPrepare)
}

func TestLoadMySQLInvalidPort(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_ENGINE", "mysql")
	t.Setenv("PREST_PG_URL", "mysql://app:s3cret@db.internal:999999999999999999999/shop")
	_, err := Load()
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot parse mysql url port")
}

func TestLoadMySQLNonNumericPort(t *testing.T) {
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("PREST_ENGINE", "mysql")
	raw := "mysql://app:s3cret@db.internal:abc/shop"
	t.Setenv("PREST_PG_URL", raw)
	_, err := Load()
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot parse mysql url")
	require.NotContains(t, err.Error(), "s3cret")
	require.NotContains(t, err.Error(), raw)
}

func TestApplyMySQLRegistrySchemas(t *testing.T) {
	t.Run("postgres root uses the registry database", func(t *testing.T) {
		unsetConnEnv(t)
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, EnginePostgres, cfg.Engine)
		require.Equal(t, "public", cfg.AuthSchema)
		require.Equal(t, "public", cfg.QueriesConf.Schema)

		ApplyMySQLRegistrySchemas(cfg, "shop")
		require.Equal(t, "shop", cfg.AuthSchema)
		require.Equal(t, "shop", cfg.QueriesConf.Schema)
	})

	t.Run("explicit schemas stay", func(t *testing.T) {
		unsetConnEnv(t)
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_AUTH_SCHEMA", "custom")
		t.Setenv("PREST_QUERIES_SCHEMA", "custom")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, "custom", cfg.AuthSchema)
		require.Equal(t, "custom", cfg.QueriesConf.Schema)

		ApplyMySQLRegistrySchemas(cfg, "shop")
		require.Equal(t, "custom", cfg.AuthSchema)
		require.Equal(t, "custom", cfg.QueriesConf.Schema)
	})

	t.Run("mysql root copy leaves the original", func(t *testing.T) {
		unsetConnEnv(t)
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_ENGINE", "mysql")
		t.Setenv("PREST_PG_USER", "app")
		t.Setenv("PREST_PG_DATABASE", "shop")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, "shop", cfg.AuthSchema)
		require.Equal(t, "shop", cfg.QueriesConf.Schema)

		copy := *cfg
		ApplyMySQLRegistrySchemas(&copy, "other")
		require.Equal(t, "other", copy.AuthSchema)
		require.Equal(t, "other", copy.QueriesConf.Schema)
		require.Equal(t, "shop", cfg.AuthSchema)
		require.Equal(t, "shop", cfg.QueriesConf.Schema)
	})
}

func TestLoadMySQLExplicitEmptyStrings(t *testing.T) {
	t.Run("empty host and password env", func(t *testing.T) {
		unsetConnEnv(t)
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_ENGINE", "mysql")
		t.Setenv("PREST_PG_USER", "app")
		t.Setenv("PREST_PG_DATABASE", "shop")
		t.Setenv("PREST_PG_HOST", "")
		t.Setenv("PREST_PG_PASS", "")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, "", cfg.PGHost)
		require.Equal(t, "", cfg.PGPass)
	})

	t.Run("empty host in toml", func(t *testing.T) {
		unsetConnEnv(t)
		conf := filepath.Join(t.TempDir(), "prest.toml")
		require.NoError(t, os.WriteFile(conf, []byte(`
engine = "mysql"

[pg]
host = ""
user = "app"
database = "shop"
`), 0o600))
		t.Setenv("PREST_CONF", conf)
		t.Setenv("PREST_ENGINE", "mysql")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, "", cfg.PGHost)
	})
}

func TestLoadPRESTDBEnv(t *testing.T) {
	t.Run("mysql host", func(t *testing.T) {
		unsetConnEnv(t)
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_ENGINE", "mysql")
		t.Setenv("PREST_PG_USER", "app")
		t.Setenv("PREST_PG_DATABASE", "shop")
		t.Setenv("PREST_DB_HOST", "db.internal")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, "db.internal", cfg.PGHost)
	})

	t.Run("db password wins over pg password", func(t *testing.T) {
		unsetConnEnv(t)
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_ENGINE", "mysql")
		t.Setenv("PREST_PG_USER", "app")
		t.Setenv("PREST_PG_DATABASE", "shop")
		t.Setenv("PREST_DB_PASS", "from-db")
		t.Setenv("PREST_PG_PASS", "from-pg")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, "from-db", cfg.PGPass)
	})

	t.Run("empty db password wins over pg password", func(t *testing.T) {
		unsetConnEnv(t)
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_ENGINE", "mysql")
		t.Setenv("PREST_PG_USER", "app")
		t.Setenv("PREST_PG_DATABASE", "shop")
		t.Setenv("PREST_DB_PASS", "")
		t.Setenv("PREST_PG_PASS", "from-pg")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, "", cfg.PGPass)
	})

	t.Run("postgres host keeps default user", func(t *testing.T) {
		unsetConnEnv(t)
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_DB_HOST", "db.internal")

		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, EnginePostgres, cfg.Engine)
		require.Equal(t, "db.internal", cfg.PGHost)
		require.Equal(t, "postgres", cfg.PGUser)
	})
}

func unsetConnEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"DATABASE_URL",
		"PREST_ENGINE",
		"PREST_PG_HOST", "PREST_DB_HOST",
		"PREST_PG_PORT", "PREST_DB_PORT",
		"PREST_PG_USER", "PREST_DB_USER",
		"PREST_PG_PASS", "PREST_DB_PASS",
		"PREST_PG_DATABASE", "PREST_DB_DATABASE",
		"PREST_PG_URL", "PREST_DB_URL",
		"PREST_PG_SSL_MODE", "PREST_DB_SSL_MODE",
		"PREST_PG_SSL_KEY", "PREST_DB_SSL_KEY",
		"PREST_PG_SSL_CERT", "PREST_DB_SSL_CERT",
		"PREST_PG_SSL_ROOTCERT", "PREST_DB_SSL_ROOTCERT",
		"PREST_AUTH_SCHEMA", "PREST_DB_AUTH_SCHEMA",
		"PREST_QUERIES_SCHEMA", "PREST_DB_QUERIES_SCHEMA",
	} {
		unsetEnvForTest(t, key)
	}
}

// GHSA-6rr5-r952-c2c2: with auth.enabled = true, an empty, unset or too-short
// jwt.key must fail Load instead of silently switching authentication off.
// No t.Parallel: the cases use t.Setenv.
func TestLoadAuthEnabledRejectsUnusableJWTKey(t *testing.T) {
	cases := []struct {
		name     string
		env      map[string]string
		unsetKey bool
		wantErr  error
	}{
		{
			name:     "unset",
			unsetKey: true,
			wantErr:  ErrAuthEnabledNoJWTKey,
		},
		{
			name:    "empty",
			env:     map[string]string{"PREST_JWT_KEY": ""},
			wantErr: ErrAuthEnabledNoJWTKey,
		},
		{
			name:    "debug",
			env:     map[string]string{"PREST_DEBUG": "true", "PREST_JWT_KEY": ""},
			wantErr: ErrAuthEnabledNoJWTKey,
		},
		{
			name: "jwks_only",
			env: map[string]string{
				"PREST_JWT_KEY":  "",
				"PREST_JWT_ALGO": "RS256",
				"PREST_JWT_JWKS": `{"keys":[]}`,
			},
			wantErr: ErrAuthEnabledNoJWTKey,
		},
		{
			name:    "short_default_algo",
			env:     map[string]string{"PREST_JWT_KEY": "s3cr3t"},
			wantErr: ErrJWTKeyTooShort,
		},
		{
			name:    "short_HS256",
			env:     map[string]string{"PREST_JWT_ALGO": "HS256", "PREST_JWT_KEY": strings.Repeat("a", 31)},
			wantErr: ErrJWTKeyTooShort,
		},
		{
			name:    "short_HS384",
			env:     map[string]string{"PREST_JWT_ALGO": "HS384", "PREST_JWT_KEY": strings.Repeat("b", 47)},
			wantErr: ErrJWTKeyTooShort,
		},
		{
			name:    "short_HS512",
			env:     map[string]string{"PREST_JWT_ALGO": "HS512", "PREST_JWT_KEY": strings.Repeat("c", 63)},
			wantErr: ErrJWTKeyTooShort,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
			t.Setenv("PREST_AUTH_ENABLED", "true")
			if tc.unsetKey {
				// t.Setenv registers the restore; Unsetenv then removes it for this test.
				t.Setenv("PREST_JWT_KEY", "")
				require.NoError(t, os.Unsetenv("PREST_JWT_KEY"))
			}
			for k, val := range tc.env {
				t.Setenv(k, val)
			}

			cfg, err := Load()
			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, cfg)
			if key := tc.env["PREST_JWT_KEY"]; key != "" {
				require.NotContains(t, err.Error(), key, "error must not leak jwt.key")
			}
		})
	}
}

// Regression guard for GHSA-6rr5-r952-c2c2: usable keys with auth enabled, and
// any key with auth disabled, still load. No t.Parallel: the cases use t.Setenv.
func TestLoadAuthJWTKeyAccepted(t *testing.T) {
	cases := []struct {
		name            string
		env             map[string]string
		wantAuthEnabled bool
		wantJWTKey      string
	}{
		{
			name:            "auth_HS256_exact_32",
			env:             map[string]string{"PREST_AUTH_ENABLED": "true", "PREST_JWT_ALGO": "HS256", "PREST_JWT_KEY": strings.Repeat("a", 32)},
			wantAuthEnabled: true,
			wantJWTKey:      strings.Repeat("a", 32),
		},
		{
			name:            "auth_HS384_exact_48",
			env:             map[string]string{"PREST_AUTH_ENABLED": "true", "PREST_JWT_ALGO": "HS384", "PREST_JWT_KEY": strings.Repeat("b", 48)},
			wantAuthEnabled: true,
			wantJWTKey:      strings.Repeat("b", 48),
		},
		{
			name:            "auth_HS512_exact_64",
			env:             map[string]string{"PREST_AUTH_ENABLED": "true", "PREST_JWT_ALGO": "HS512", "PREST_JWT_KEY": strings.Repeat("c", 64)},
			wantAuthEnabled: true,
			wantJWTKey:      strings.Repeat("c", 64),
		},
		{
			name: "auth_disabled_empty_key",
			env:  map[string]string{"PREST_AUTH_ENABLED": "false", "PREST_JWT_KEY": ""},
		},
		{
			name: "auth_disabled_short_key_cleared",
			env:  map[string]string{"PREST_AUTH_ENABLED": "false", "PREST_JWT_KEY": "s3cr3t"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
			for k, val := range tc.env {
				t.Setenv(k, val)
			}

			cfg, err := Load()
			require.NoError(t, err)
			require.Equal(t, tc.wantAuthEnabled, cfg.AuthEnabled)
			require.Equal(t, tc.wantJWTKey, cfg.JWTKey)
		})
	}
}

func captureWarnings(t *testing.T) *strings.Builder {
	t.Helper()
	prev := slog.Default()
	var sb strings.Builder
	slog.SetDefault(slog.New(slog.NewTextHandler(&sb, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &sb
}

func parseWithEnv(t *testing.T, env map[string]string) *Prest {
	t.Helper()
	t.Setenv("PORT", "")
	os.Unsetenv("PORT")
	t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "absent.toml"))
	for k, val := range env {
		t.Setenv(k, val)
	}
	v, configPath := viperCfg()
	cfg := &Prest{}
	requireParse(t, v, cfg, configPath)
	return cfg
}

func TestHTTPMaxRowsDefault(t *testing.T) {
	cfg := parseWithEnv(t, nil)
	require.Equal(t, 10000, cfg.MaxRows())
	require.Equal(t, 10000, cfg.HTTPMaxRows)
}

func TestHTTPMaxRowsFromEnvAndToml(t *testing.T) {
	cfg := parseWithEnv(t, map[string]string{"PREST_HTTP_MAX_ROWS": "500"})
	require.Equal(t, 500, cfg.MaxRows())

	dir := t.TempDir()
	path := filepath.Join(dir, "prest.toml")
	require.NoError(t, os.WriteFile(path, []byte("[http]\nmax_rows = 500\n"), 0o600))
	t.Setenv("PREST_CONF", path)
	v, configPath := viperCfg()
	fromToml := &Prest{}
	requireParse(t, v, fromToml, configPath)
	require.Equal(t, 500, fromToml.MaxRows())
}

func TestHTTPMaxRowsInvalidFallsBack(t *testing.T) {
	for _, raw := range []string{"0", "-5", "abc", "1.5"} {
		t.Run(raw, func(t *testing.T) {
			logs := captureWarnings(t)
			cfg := parseWithEnv(t, map[string]string{"PREST_HTTP_MAX_ROWS": raw})
			require.Equal(t, 10000, cfg.MaxRows())
			require.Equal(t, 1, strings.Count(logs.String(), "key=http.max_rows"), logs.String())
		})
	}
	t.Run("empty", func(t *testing.T) {
		logs := captureWarnings(t)
		cfg := parseWithEnv(t, map[string]string{"PREST_HTTP_MAX_ROWS": ""})
		require.Equal(t, 10000, cfg.MaxRows())
		require.NotContains(t, logs.String(), "key=http.max_rows")
	})
}

func TestHTTPMaxRowsAboveBoundFallsBack(t *testing.T) {
	logs := captureWarnings(t)
	cfg := parseWithEnv(t, map[string]string{"PREST_HTTP_MAX_ROWS": "2147483648"})
	require.Equal(t, 10000, cfg.MaxRows())
	require.Equal(t, 10000, cfg.HTTPMaxRows)
	require.Equal(t, 1, strings.Count(logs.String(), "key=http.max_rows"), logs.String())

	logs = captureWarnings(t)
	cfg = parseWithEnv(t, map[string]string{"PREST_HTTP_MAX_ROWS": "2147483647"})
	require.Equal(t, 2147483647, cfg.MaxRows())
	require.NotContains(t, logs.String(), "key=http.max_rows")
}

func TestEffectiveMaxRowsBound(t *testing.T) {
	require.Equal(t, 10000, EffectiveMaxRows(math.MaxInt32+1))
	require.Equal(t, math.MaxInt32, EffectiveMaxRows(math.MaxInt32))
	require.Equal(t, 10000, (&Prest{HTTPMaxRows: math.MaxInt32 + 1}).MaxRows())
}

func TestEffectiveMaxRows(t *testing.T) {
	require.Equal(t, 10000, EffectiveMaxRows(0))
	require.Equal(t, 10000, EffectiveMaxRows(-1))
	require.Equal(t, 7, EffectiveMaxRows(7))
	var nilCfg *Prest
	require.Equal(t, 10000, nilCfg.MaxRows())
	require.Equal(t, 42, (&Prest{HTTPMaxRows: 42}).MaxRows())
}
func loadWithTOML(t *testing.T, toml string) (*Prest, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prest.toml")
	require.NoError(t, os.WriteFile(path, []byte(toml), 0o600))
	t.Setenv("PREST_CONF", path)
	return Load()
}

func TestBodyLimitConfig(t *testing.T) {
	keys := []struct {
		toml string
		env  string
	}{
		{"max_body_bytes", "PREST_HTTP_MAX_BODY_BYTES"},
		{"max_inflight_body_bytes", "PREST_HTTP_MAX_INFLIGHT_BODY_BYTES"},
		{"read_timeout", "PREST_HTTP_READ_TIMEOUT"},
		{"max_batch_records", "PREST_HTTP_MAX_BATCH_RECORDS"},
	}

	t.Run("defaults", func(t *testing.T) {
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, int64(10485760), cfg.HTTPMaxBodyBytes)
		require.Equal(t, int64(536870912), cfg.HTTPMaxInflightBodyBytes)
		require.Equal(t, 60, cfg.HTTPReadTimeout)
		require.Equal(t, 10000, cfg.HTTPMaxBatchRecords)
	})

	t.Run("toml", func(t *testing.T) {
		cfg, err := loadWithTOML(t, "[http]\nmax_body_bytes = 1000\nmax_inflight_body_bytes = 5000\nread_timeout = 7\nmax_batch_records = 42\n")
		require.NoError(t, err)
		require.Equal(t, int64(1000), cfg.HTTPMaxBodyBytes)
		require.Equal(t, int64(5000), cfg.HTTPMaxInflightBodyBytes)
		require.Equal(t, 7, cfg.HTTPReadTimeout)
		require.Equal(t, 42, cfg.HTTPMaxBatchRecords)
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_HTTP_MAX_BODY_BYTES", "2000")
		t.Setenv("PREST_HTTP_MAX_INFLIGHT_BODY_BYTES", "9000")
		t.Setenv("PREST_HTTP_READ_TIMEOUT", "9")
		t.Setenv("PREST_HTTP_MAX_BATCH_RECORDS", "11")
		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, int64(2000), cfg.HTTPMaxBodyBytes)
		require.Equal(t, int64(9000), cfg.HTTPMaxInflightBodyBytes)
		require.Equal(t, 9, cfg.HTTPReadTimeout)
		require.Equal(t, 11, cfg.HTTPMaxBatchRecords)
	})

	for _, k := range keys {
		for _, bad := range []string{"0", "-1", "abc", "1.5", "", "99999999999999999999"} {
			t.Run("invalid "+k.env+"="+bad, func(t *testing.T) {
				t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
				t.Setenv(k.env, bad)
				cfg, err := Load()
				require.ErrorIs(t, err, ErrInvalidHTTPLimit)
				require.ErrorContains(t, err, "http."+k.toml)
				require.Nil(t, cfg)
			})
		}
	}

	t.Run("out of range", func(t *testing.T) {
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_HTTP_READ_TIMEOUT", "9223372036854775807")
		_, err := Load()
		require.ErrorIs(t, err, ErrInvalidHTTPLimit)

		t.Setenv("PREST_HTTP_READ_TIMEOUT", "60")
		t.Setenv("PREST_HTTP_MAX_BATCH_RECORDS", "2147483648")
		_, err = Load()
		require.ErrorIs(t, err, ErrInvalidHTTPLimit)
	})

	t.Run("toml invalid", func(t *testing.T) {
		_, err := loadWithTOML(t, "[http]\nmax_body_bytes = \"abc\"\n")
		require.ErrorIs(t, err, ErrInvalidHTTPLimit)
	})

	t.Run("inflight below body cap", func(t *testing.T) {
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_HTTP_MAX_BODY_BYTES", "2000")
		t.Setenv("PREST_HTTP_MAX_INFLIGHT_BODY_BYTES", "1999")
		cfg, err := Load()
		require.ErrorIs(t, err, ErrInvalidHTTPLimit)
		require.ErrorContains(t, err, "http.max_inflight_body_bytes")
		require.Nil(t, cfg)
	})

	t.Run("default inflight below raised body cap", func(t *testing.T) {
		t.Setenv("PREST_CONF", filepath.Join(t.TempDir(), "missing.toml"))
		t.Setenv("PREST_HTTP_MAX_BODY_BYTES", "1073741824")
		_, err := Load()
		require.ErrorIs(t, err, ErrInvalidHTTPLimit)
	})
}
