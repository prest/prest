package middlewares_test

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

const (
	guardTable = "/prest-test/public/test"
	// URL-encoded "' OR 1=1--", the classic tautology injection.
	guardSQLiQuery = "?name=%27%20OR%201%3D1--"
	// Limits configured on every guard service in the compose file.
	guardRateLimit = 15
	guardBanAfter  = 10
	// Default max_body_bytes of the guard: bodies above it are truncated for inspection.
	guardMaxBodyBytes = 8192
)

type guardResponse struct {
	status     int
	retryAfter string
	body       string
	header     http.Header
}

// guardGet sends GET base+path as if it came from clientIP; the guard services
// trust the private Docker ranges, so X-Forwarded-For with a public test IP
// selects the client IP.
func guardGet(t *testing.T, base, path, clientIP string) guardResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	require.NoError(t, err)
	req.Header.Set("X-Forwarded-For", clientIP)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return guardResponse{
		status:     resp.StatusCode,
		retryAfter: resp.Header.Get("Retry-After"),
		body:       string(body),
		header:     resp.Header,
	}
}

// Normal read from a fresh IP passes the guard and reaches the database.
func TestGuard_NormalRequestPasses(t *testing.T) {
	base := helpers.GuardServerURL(t)

	// Plain GET on an existing table: expect 200, nothing for the guard to flag.
	got := guardGet(t, base, guardTable, "198.51.100.10")
	require.Equal(t, http.StatusOK, got.status, got.body)
}

// pREST query operators look unusual ($eq, _select, _join) but are not attacks;
// the WAF must let them through. Each case has its own IP so rate limits and
// auto-ban counters stay out of the way.
func TestGuard_PrestOperatorsAreNotFlagged(t *testing.T) {
	base := helpers.GuardServerURL(t)

	cases := []struct {
		description string
		path        string
		clientIP    string
	}{
		{
			description: "where operator $eq is not flagged",
			path:        guardTable + "?name=$eq.foo",
			clientIP:    "198.51.100.20",
		},
		{
			description: "_select with a column list is not flagged",
			path:        guardTable + "?_select=id,name",
			clientIP:    "198.51.100.21",
		},
		{
			description: "_page and _page_size pagination are not flagged",
			path:        guardTable + "?_page=1&_page_size=10",
			clientIP:    "198.51.100.22",
		},
		{
			description: "_join with an on-clause is not flagged",
			path:        guardTable + "?_join=inner:testjson:testjson.id:$eq:test.id",
			clientIP:    "198.51.100.23",
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Expect anything but a guard rejection (403/429); the query itself
			// may legitimately succeed or fail at the database level.
			got := guardGet(t, base, tc.path, tc.clientIP)
			require.NotEqual(t, http.StatusForbidden, got.status, got.body)
			require.NotEqual(t, http.StatusTooManyRequests, got.status, got.body)
			require.NotEqual(t, "Suspicious activity detected", got.body)
		})
	}
}

// A SQL injection payload in a query value is rejected by the WAF with 400
// "Suspicious activity detected" (not yet a ban: ban needs 10 detections).
func TestGuard_SQLInjectionIsBlocked(t *testing.T) {
	base := helpers.GuardServerURL(t)

	// Tautology injection in a where value: expect 400 and the WAF message.
	got := guardGet(t, base, guardTable+guardSQLiQuery, "198.51.100.30")
	require.Equal(t, http.StatusBadRequest, got.status, got.body)
	require.Contains(t, got.body, "Suspicious activity detected")
}

// An address on the configured blacklist is refused before anything else.
func TestGuard_BlacklistedIPIsForbidden(t *testing.T) {
	base := helpers.GuardServerURL(t)

	// 203.0.113.66 is PREST_GUARD_BLACKLIST: expect 403 "Forbidden".
	got := guardGet(t, base, guardTable, "203.0.113.66")
	require.Equal(t, http.StatusForbidden, got.status, got.body)
	require.Contains(t, got.body, "Forbidden")
}

// Fifteen requests per window pass; the sixteenth is throttled with Retry-After.
func TestGuard_RateLimit(t *testing.T) {
	base := helpers.GuardServerURL(t)
	ip := "198.51.100.40"

	for i := 1; i <= guardRateLimit; i++ {
		// Within the limit: expect 200.
		got := guardGet(t, base, guardTable, ip)
		require.Equal(t, http.StatusOK, got.status, "request %d: %s", i, got.body)
	}
	// One past the limit: expect 429 and a Retry-After telling when to come back.
	got := guardGet(t, base, guardTable, ip)
	require.Equal(t, http.StatusTooManyRequests, got.status, got.body)
	require.NotEmpty(t, got.retryAfter)
}

// /_health is in exclude_paths, so monitoring probes never consume the quota.
func TestGuard_ExcludedPathIsNotRateLimited(t *testing.T) {
	base := helpers.GuardServerURL(t)
	ip := "198.51.100.50"

	for i := 1; i <= guardRateLimit*2; i++ {
		// Twice the limit on an excluded path: every request must succeed.
		got := guardGet(t, base, "/_health", ip)
		require.Equal(t, http.StatusOK, got.status, "request %d: %s", i, got.body)
	}
}

// After ten WAF detections the IP is banned: the tenth detection answers 403
// "IP has been banned" and later clean requests get 403 "IP address banned".
func TestGuard_AutoBanAfterRepeatedDetections(t *testing.T) {
	base := helpers.GuardServerURL(t)
	ip := "198.51.100.60"

	banAfterDetections(t, base, ip)

	// Clean request from the banned IP: expect 403 and the ban message.
	got := guardGet(t, base, guardTable, ip)
	require.Equal(t, http.StatusForbidden, got.status, got.body)
	require.Contains(t, got.body, "IP address banned")
}

// Two prestd instances on one Redis share one rate-limit counter per IP.
func TestGuardRedis_SharedRateLimit(t *testing.T) {
	a, b := helpers.GuardRedisServerURLs(t)
	ip := "198.51.100.70"
	nodes := []string{a, b}

	for i := 0; i < guardRateLimit; i++ {
		// Alternate A, B, A, B...: all within the shared limit, expect 200.
		got := guardGet(t, nodes[i%2], guardTable, ip)
		require.Equal(t, http.StatusOK, got.status, "request %d: %s", i+1, got.body)
	}
	// The 16th request lands on B: only a shared counter can know the limit is hit.
	got := guardGet(t, nodes[guardRateLimit%2], guardTable, ip)
	require.Equal(t, http.StatusTooManyRequests, got.status, got.body)
	require.NotEmpty(t, got.retryAfter)
}

// A ban recorded through instance A is enforced by instance B.
func TestGuardRedis_SharedBan(t *testing.T) {
	a, b := helpers.GuardRedisServerURLs(t)
	ip := "2001:db8::71"

	banAfterDetections(t, a, ip)

	// Clean request on B, which never saw a detection: expect the ban message.
	got := guardGet(t, b, guardTable, ip)
	require.Equal(t, http.StatusForbidden, got.status, got.body)
	require.Contains(t, got.body, "IP address banned")
}

// banAfterDetections sends injection payloads until the ban threshold; the
// last one must answer 403 "IP has been banned", earlier ones 400.
func banAfterDetections(t *testing.T, base, ip string) {
	t.Helper()
	for i := 1; i <= guardBanAfter; i++ {
		got := guardGet(t, base, guardTable+guardSQLiQuery+"&n="+url.QueryEscape(string(rune('a'+i))), ip)
		if i < guardBanAfter {
			// Detections below the threshold: expect the plain WAF rejection.
			require.Equal(t, http.StatusBadRequest, got.status, "detection %d: %s", i, got.body)
			continue
		}
		// Threshold reached: expect the IP to be banned on this very request.
		require.Equal(t, http.StatusForbidden, got.status, "detection %d: %s", i, got.body)
		require.Contains(t, got.body, "IP has been banned")
	}
}

// guardPost sends POST base+path as if it came from clientIP with the given
// Content-Type and body.
func guardPost(t *testing.T, base, path, clientIP, contentType, body string) guardResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("X-Forwarded-For", clientIP)
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return guardResponse{
		status:     resp.StatusCode,
		retryAfter: resp.Header.Get("Retry-After"),
		body:       string(respBody),
	}
}

// In passive mode the guard only observes: an injection payload that the
// enforcing service answers with 400 must reach the application instead.
func TestGuardPassive_SQLInjectionIsNotBlocked(t *testing.T) {
	base := helpers.GuardPassiveServerURL(t)

	// Same tautology injection as TestGuard_SQLInjectionIsBlocked: expect no
	// guard rejection (400/403/429), whatever the database answers.
	got := guardGet(t, base, guardTable+guardSQLiQuery, "198.51.100.80")
	require.NotEqual(t, http.StatusBadRequest, got.status, got.body)
	require.NotEqual(t, http.StatusForbidden, got.status, got.body)
	require.NotEqual(t, http.StatusTooManyRequests, got.status, got.body)
	require.NotContains(t, got.body, "Suspicious activity detected")
}

// In passive mode a blacklisted address is logged, not refused.
func TestGuardPassive_BlacklistedIPIsNotBlocked(t *testing.T) {
	base := helpers.GuardPassiveServerURL(t)

	// 203.0.113.66 is blacklisted (403 on the enforcing service): expect a
	// normal response here.
	got := guardGet(t, base, guardTable, "203.0.113.66")
	require.NotEqual(t, http.StatusBadRequest, got.status, got.body)
	require.NotEqual(t, http.StatusForbidden, got.status, got.body)
	require.NotEqual(t, http.StatusTooManyRequests, got.status, got.body)
}

// A text/plain body is rejected the same way whether it is below or above
// max_body_bytes: the client's Content-Type must not change with truncation.
func TestGuard_ContentTypePolicyConsistentAcrossBodyCap(t *testing.T) {
	base := helpers.GuardServerURL(t)

	cases := []struct {
		description string
		body        string
		clientIP    string
	}{
		{
			description: "text/plain body below the cap is rejected with 400",
			body:        "hello",
			clientIP:    "198.51.100.90",
		},
		{
			description: "text/plain body above the cap is rejected with 400 as well",
			body:        strings.Repeat("a", guardMaxBodyBytes+1024),
			clientIP:    "198.51.100.91",
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Disallowed Content-Type on a body request: expect the WAF rejection.
			got := guardPost(t, base, guardTable, tc.clientIP, "text/plain", tc.body)
			require.Equal(t, http.StatusBadRequest, got.status, got.body)
			require.Contains(t, got.body, "Suspicious activity detected")
		})
	}
}

// Content-Type policy rejections are protocol errors, not attacks: they must
// not count toward the auto-ban threshold.
func TestGuard_PolicyRejectionsDoNotBan(t *testing.T) {
	base := helpers.GuardServerURL(t)
	ip := "198.51.100.100"

	// Eleven rejections, one more than the ban threshold, still under the
	// rate limit once the final GET is added (12 < 15).
	for i := 1; i <= guardBanAfter+1; i++ {
		// text/plain POST: expect 400 every time, never the ban 403.
		got := guardPost(t, base, guardTable, ip, "text/plain", "hello")
		require.Equal(t, http.StatusBadRequest, got.status, "request %d: %s", i, got.body)
	}
	// Clean GET from the same IP: expect 200, not "IP address banned".
	got := guardGet(t, base, guardTable, ip)
	require.Equal(t, http.StatusOK, got.status, got.body)
}

// A body above max_body_bytes is truncated for inspection; an injection placed
// inside the inspected prefix must still be caught.
func TestGuard_SQLInjectionInOversizedJSONBodyIsBlocked(t *testing.T) {
	base := helpers.GuardServerURL(t)

	// Payload comes first, padding pushes the body past the cap.
	body := `{"name":"' OR 1=1--","pad":"` + strings.Repeat("a", guardMaxBodyBytes+1024) + `"}`
	require.Greater(t, len(body), guardMaxBodyBytes)

	// Oversized JSON with the injection in the first 8192 bytes: expect 400.
	got := guardPost(t, base, guardTable, "198.51.100.110", "application/json", body)
	require.Equal(t, http.StatusBadRequest, got.status, got.body)
	require.Contains(t, got.body, "Suspicious activity detected")
}

// Each guarded request with a body holds the guard's engine charge (19 MiB
// for an 8 KiB prefix, about 26 requests per budget) of the default 512 MiB
// in-flight budget while it runs. At the defaults that charge must still admit a guarded body: a
// normal insert and attack r2's 8 KiB object of many short keys both pass the
// budget (no 413 or 503) and get their usual verdict from the WAF and pREST.
func TestGuard_BodyChargeAdmitsNormalRequest(t *testing.T) {
	base := helpers.GuardServerURL(t)
	budgetRefusals := []string{"request body is too large to process", "Service temporarily unavailable"}

	// A normal JSON insert: expect pREST's 201, so the charge was admitted and
	// the WAF passed it. The row is deleted through the same service afterwards.
	name := "guard-charge-normal-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() {
		req, err := http.NewRequest(http.MethodDelete, base+guardTable+"?name="+url.QueryEscape("$eq."+name), nil)
		if err != nil {
			t.Logf("cleanup of %q: %v", name, err)
			return
		}
		req.Header.Set("X-Forwarded-For", "198.51.100.150")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Logf("cleanup of %q: %v", name, err)
			return
		}
		_ = resp.Body.Close()
	})
	got := guardPost(t, base, guardTable, "198.51.100.150", "application/json", `{"name":"`+name+`"}`)
	require.Equal(t, http.StatusCreated, got.status, got.body)

	// About 8 KiB of short distinct keys ({"a0":1,"a1":1,...}), the shape that
	// costs the WAF the most per byte. Expect no budget refusal and no WAF
	// block; pREST itself rejects the unknown columns, which is its usual answer.
	var keys strings.Builder
	keys.WriteString(`{"a0":1`)
	for i := 1; keys.Len() < guardMaxBodyBytes-16; i++ {
		keys.WriteString(`,"a` + strconv.Itoa(i) + `":1`)
	}
	keys.WriteString("}")
	require.LessOrEqual(t, keys.Len(), guardMaxBodyBytes)
	got = guardPost(t, base, guardTable, "198.51.100.151", "application/json", keys.String())
	require.NotEqual(t, http.StatusRequestEntityTooLarge, got.status, got.body)
	require.NotEqual(t, http.StatusServiceUnavailable, got.status, got.body)
	require.NotContains(t, got.body, "Suspicious activity detected")
	for _, refusal := range budgetRefusals {
		require.NotContains(t, got.body, refusal)
	}
}

// Addresses whose ban would lock out the operator are never banned: loopback
// (X-Forwarded-For 127.0.0.1) and a trusted proxy (an all-trusted chain
// resolves to its leftmost hop, 10.9.9.9). Both stay at 400 past the threshold.
func TestGuard_ExemptAddressesAreNeverBanned(t *testing.T) {
	base := helpers.GuardServerURL(t)

	cases := []struct {
		description string
		clientIP    string
	}{
		{description: "loopback client keeps getting 400 and is never banned", clientIP: "127.0.0.1"},
		{description: "trusted-proxy client keeps getting 400 and is never banned", clientIP: "10.9.9.9"},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// One detection past the ban threshold, still under the rate limit
			// once the final GET is added (12 < 15).
			for i := 1; i <= guardBanAfter+1; i++ {
				// Injection payload: expect the plain WAF 400, never the ban 403.
				got := guardGet(t, base, guardTable+guardSQLiQuery+"&n="+url.QueryEscape(string(rune('a'+i))), tc.clientIP)
				require.Equal(t, http.StatusBadRequest, got.status, "detection %d: %s", i, got.body)
			}
			// Clean GET from the same address: expect 200, not "IP address banned".
			got := guardGet(t, base, guardTable, tc.clientIP)
			require.Equal(t, http.StatusOK, got.status, got.body)
		})
	}
}

// Control: the enforcing service with an unreachable store and no fallback
// fails closed with 503 instead of serving unchecked requests.
func TestGuard_StoreDownFailsClosed(t *testing.T) {
	active, _ := helpers.GuardStoreDownServerURLs(t)

	// Clean GET: the ban lookup cannot reach the store, expect 503.
	got := guardGet(t, active, guardTable, "198.51.100.120")
	require.Equal(t, http.StatusServiceUnavailable, got.status, got.body)
	require.Contains(t, got.body, "Service temporarily unavailable")
}

// Passive mode never blocks, not even when its store is down: the request
// must reach the application and return the table.
func TestGuardPassive_StoreDownStillServes(t *testing.T) {
	_, passive := helpers.GuardStoreDownServerURLs(t)

	// Clean GET: the rate-limit counter fails, expect 200 from pREST anyway.
	got := guardGet(t, passive, guardTable, "198.51.100.121")
	require.Equal(t, http.StatusOK, got.status, got.body)
}

// guardMalformedChunkedPost sends a POST whose chunked body has an invalid
// chunk size, so reading the body for inspection fails. net/http cannot send
// a malformed chunk, so the request is written on a raw connection.
func guardMalformedChunkedPost(t *testing.T, base, clientIP string) guardResponse {
	t.Helper()
	u, err := url.Parse(base)
	require.NoError(t, err)
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	raw := "POST " + guardTable + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"X-Forwarded-For: " + clientIP + "\r\n" +
		"Content-Type: application/json\r\n" +
		"Transfer-Encoding: chunked\r\n" +
		"Connection: close\r\n\r\n" +
		"zz\r\n"
	_, err = conn.Write([]byte(raw))
	require.NoError(t, err)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return guardResponse{status: resp.StatusCode, body: string(body)}
}

// An unreadable body is refused by the body-limit layer, which sits in front of
// the guard and buffers the body on the first read. It answers 400 before the
// guard inspects anything or any SQL runs, in enforcing and passive mode alike
// (fail closed), so neither the guard's message nor the insert handler's
// appears.
func TestGuard_InspectionFailure(t *testing.T) {
	t.Run("enforcing service refuses the unreadable body with 400", func(t *testing.T) {
		// Malformed chunked body: the body layer fails to read it and answers 400
		// "could not read request body" before the guard runs, so the guard's
		// 500 "Security check failed" is never produced.
		got := guardMalformedChunkedPost(t, helpers.GuardServerURL(t), "198.51.100.130")
		require.Equal(t, http.StatusBadRequest, got.status, got.body)
		require.Contains(t, got.body, "could not read request body")
		require.NotContains(t, got.body, "Security check failed")
		require.NotContains(t, got.body, "could not perform InsertInTables")
	})
	t.Run("passive service refuses it the same way", func(t *testing.T) {
		// Same request: passive mode only changes what the guard does with its
		// verdict. The body layer still fails first, so the request is refused
		// with 400 before inspection and never reaches the insert handler.
		got := guardMalformedChunkedPost(t, helpers.GuardPassiveServerURL(t), "198.51.100.131")
		require.Equal(t, http.StatusBadRequest, got.status, got.body)
		require.Contains(t, got.body, "could not read request body", got.body)
		require.NotContains(t, got.body, "could not perform InsertInTables")
		require.NotContains(t, got.body, "Security check failed")
		require.NotContains(t, got.body, "Suspicious activity detected")
	})
}

// guard-core's default security headers are sent on responses that pass the
// guard and on responses the guard writes itself.
func TestGuard_SecurityHeaders(t *testing.T) {
	base := helpers.GuardServerURL(t)

	cases := []struct {
		description string
		path        string
		status      int
	}{
		{description: "clean read passes with the headers", path: guardTable, status: http.StatusOK},
		{description: "injection is rejected with the headers", path: guardTable + guardSQLiQuery, status: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Expect the status and a sample of the default header set, HSTS included.
			got := guardGet(t, base, tc.path, "198.51.100.140")
			require.Equal(t, tc.status, got.status, got.body)
			require.Equal(t, "nosniff", got.header.Get("X-Content-Type-Options"))
			require.Equal(t, "SAMEORIGIN", got.header.Get("X-Frame-Options"))
			require.Equal(t, "same-origin", got.header.Get("Cross-Origin-Resource-Policy"))
			require.Equal(t, "max-age=31536000; includeSubDomains", got.header.Get("Strict-Transport-Security"))
		})
	}
}

// Content the default rule set rejects passes on the service that excludes
// its rules, while the default service keeps rejecting it. The tuned service
// still blocks SQL injection, which no excluded rule covers.
func TestGuardPolicy_ExcludedRulesLetLegitimateContentThrough(t *testing.T) {
	strict := helpers.GuardServerURL(t)
	tuned := helpers.GuardPolicyServerURL(t)

	cases := []struct {
		description string
		contentType string
		body        string
		clientIP    string
	}{
		{
			description: "text/plain body (CRS 920420) passes once 920420 is excluded",
			contentType: "text/plain",
			body:        `{"name":"alice"}`,
			clientIP:    "198.51.100.140",
		},
		{
			description: "file path in a JSON field (CRS 930xxx, 932160) passes once those rules are excluded",
			contentType: "application/json",
			body:        `{"name":"../../etc/passwd"}`,
			clientIP:    "198.51.100.141",
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			// Default rule set: the guard answers 400 before pREST runs.
			got := guardPost(t, strict, guardTable, tc.clientIP, tc.contentType, tc.body)
			require.Equal(t, http.StatusBadRequest, got.status, got.body)
			require.Contains(t, got.body, "Suspicious activity detected")

			// Rules excluded: the guard lets it through, whatever pREST then answers.
			got = guardPost(t, tuned, guardTable, tc.clientIP, tc.contentType, tc.body)
			require.NotContains(t, got.body, "Suspicious activity detected", "status %d", got.status)
			require.NotEqual(t, http.StatusForbidden, got.status, got.body)
			require.NotEqual(t, http.StatusTooManyRequests, got.status, got.body)
		})
	}

	// SQL injection is not covered by any excluded rule: still 400.
	got := guardGet(t, tuned, guardTable+guardSQLiQuery, "198.51.100.142")
	require.Equal(t, http.StatusBadRequest, got.status, got.body)
}

// block_cloud_providers = ["AWS"]: a client in AWS's published ranges is
// refused with 403 once the ranges have loaded, and other clients pass.
// The ranges are fetched in the background after the first request, so the
// test polls; each attempt uses a different AWS address so the per-IP rate
// limit (15 per minute) never answers first.
func TestGuardPolicy_BlocksCloudProviderClients(t *testing.T) {
	base := helpers.GuardPolicyServerURL(t)

	// 44.192.0.0/11 has been an AWS us-east-1 range since 2020.
	var got guardResponse
	deadline := time.Now().Add(60 * time.Second)
	for i := 1; time.Now().Before(deadline); i++ {
		got = guardGet(t, base, guardTable, "44.192.1."+strconv.Itoa(i%250+1))
		if got.status == http.StatusForbidden {
			break
		}
		// Before the ranges load the request is served normally.
		require.Equal(t, http.StatusOK, got.status, got.body)
		time.Sleep(500 * time.Millisecond)
	}
	require.Equal(t, http.StatusForbidden, got.status, "AWS ranges never loaded: %s", got.body)
	require.Contains(t, got.body, "Cloud provider IP not allowed")

	// A documentation address outside every AWS range is served normally.
	got = guardGet(t, base, guardTable, "198.51.100.143")
	require.Equal(t, http.StatusOK, got.status, got.body)
}
