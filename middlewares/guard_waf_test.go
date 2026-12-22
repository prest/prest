package middlewares

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prest/prest/v2/config"
	"github.com/stretchr/testify/require"
)

// TestGuardWAFAllowsNormalPrestTraffic pins the CRS false-positive surface
// for everyday pREST requests: query operators, joins, pagination and JSON
// writes on every method pREST routes must pass at paranoia level 1.
func TestGuardWAFAllowsNormalPrestTraffic(t *testing.T) {
	n := newGuardOnlyStack(t, nil)
	cases := []struct {
		description string
		method      string
		target      string
		body        string
	}{
		{"select and where", http.MethodGet, "/prest/public/test?_select=a,b&name=$eq.foo", ""},
		{"comparison operators", http.MethodGet, "/prest/public/test?age=$gt.10&age=$lte.20&id=$in.1,2,3", ""},
		{"like and null operators", http.MethodGet, "/prest/public/test?name=$like.%25alice%25&deleted_at=$null", ""},
		{"pagination and ordering", http.MethodGet, "/prest/public/test?_page=2&_page_size=10&_order=-name,id", ""},
		{"distinct and count", http.MethodGet, "/prest/public/test?_count=*&_distinct=true", ""},
		{"group by with aggregate", http.MethodGet, "/prest/public/test?_groupby=name&_select=name,sum:age", ""},
		{"join", http.MethodGet, "/prest/public/test?_join=inner:test2:test2.name:$eq:test.name", ""},
		{"json renderer", http.MethodGet, "/prest/public/test?_renderer=xml", ""},
		{"databases listing", http.MethodGet, "/databases?_count=*", ""},
		{"insert", http.MethodPost, "/prest/public/test", `{"name":"alice","age":30}`},
		{"update", http.MethodPut, "/prest/public/test?name=$eq.alice", `{"age":31}`},
		{"patch", http.MethodPatch, "/prest/public/test?name=$eq.alice", `{"age":32}`},
		{"delete", http.MethodDelete, "/prest/public/test?name=$eq.alice", ""},
		{"batch insert", http.MethodPost, "/batch/prest/public/test", `[{"name":"a"},{"name":"b"}]`},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			var req *http.Request
			if c.body != "" {
				req = httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(c.method, c.target, nil)
			}
			req.RemoteAddr = "192.0.2.1:1234"
			rec := httptest.NewRecorder()
			n.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		})
	}
}

// TestGuardWAFBlocksCommonAttacks covers the attack families guard-core
// detected on URI, query, headers and JSON bodies.
func TestGuardWAFBlocksCommonAttacks(t *testing.T) {
	n := newGuardOnlyStack(t, nil)
	cases := []struct {
		description string
		method      string
		target      string
		header      [2]string
		body        string
	}{
		{"sql injection in query", http.MethodGet, "/teste?name=1%27%20OR%20%271%27%3D%271", [2]string{}, ""},
		{"union select in query", http.MethodGet, "/teste?id=1%20UNION%20SELECT%20password%20FROM%20users", [2]string{}, ""},
		{"xss in query", http.MethodGet, "/teste?q=%3Cscript%3Ealert(1)%3C%2Fscript%3E", [2]string{}, ""},
		{"path traversal", http.MethodGet, "/teste?file=../../../../etc/passwd", [2]string{}, ""},
		{"command injection in header", http.MethodGet, "/teste", [2]string{"X-Note", "() { :; }; /bin/cat /etc/passwd"}, ""},
		{"sql injection in json body", http.MethodPost, "/teste", [2]string{"Content-Type", "application/json"}, `{"name": "1' OR '1'='1"}`},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			var req *http.Request
			if c.body != "" {
				req = httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
			} else {
				req = httptest.NewRequest(c.method, c.target, nil)
			}
			if c.header[0] != "" {
				req.Header.Set(c.header[0], c.header[1])
			}
			req.RemoteAddr = "192.0.2.1:1234"
			rec := httptest.NewRecorder()
			n.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, "Suspicious activity detected", rec.Body.String())
		})
	}
}

// TestGuardWAFDisabled verifies penetration_detection = false skips payload
// inspection entirely.
func TestGuardWAFDisabled(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.PenetrationDetection = false })
	require.Equal(t, http.StatusOK, serveGuardRequest(n, guardTestInjection).Code)
}

// TestGuardBodyScanIsBoundedByMaxBodyBytes verifies only the first
// max_body_bytes are inspected, matching the nethttp-guard shim: a payload
// past the cap is not seen, and the handler still reads the whole body.
func TestGuardBodyScanIsBoundedByMaxBodyBytes(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.MaxBodyBytes = 16 })
	payload := `{"pad":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx","name":"1' OR '1'='1"}`
	req := httptest.NewRequest(http.MethodPost, "/teste", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:1234"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, payload, rec.Body.String())
}

// TestGuardTruncatedJSONBodyIsStillScanned verifies padding a JSON body past
// max_body_bytes does not bypass inspection: the truncated prefix no longer
// parses as JSON, so it is scanned as raw text, like guard-core's prefix scan.
func TestGuardTruncatedJSONBodyIsStillScanned(t *testing.T) {
	n := newGuardOnlyStack(t, nil)
	payload := `{"name":"1' OR '1'='1","pad":"` + strings.Repeat("x", 10000) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/teste", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:1234"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// A large clean batch insert truncated the same way still passes intact.
	var rows []string
	for i := 0; i < 200; i++ {
		rows = append(rows, `{"name":"user","email":"user@example.com","bio":"Likes to select the best options."}`)
	}
	clean := "[" + strings.Join(rows, ",") + "]"
	req = httptest.NewRequest(http.MethodPost, "/batch/prest/public/test", strings.NewReader(clean))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:1234"
	rec = httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, clean, rec.Body.String())
}

// TestGuardBodyWithoutContentTypeIsBlocked pins a CRS protocol-enforcement
// difference from guard-core: a body with no Content-Type (CRS 920640) or a
// type outside the CRS allow list such as text/plain (CRS 920420) is rejected.
func TestGuardBodyWithoutContentTypeIsBlocked(t *testing.T) {
	n := newGuardOnlyStack(t, nil)
	for _, contentType := range []string{"", "text/plain"} {
		req := httptest.NewRequest(http.MethodPost, "/teste", strings.NewReader(`{"name":"alice"}`))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.RemoteAddr = "192.0.2.1:1234"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "content type %q", contentType)
	}
}

// failingBody errors on the first read, like a client that disconnects
// mid-upload.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
func (failingBody) Close() error             { return nil }

// TestGuardBodyReadErrorFailsClosed verifies an unreadable body is not
// waved through uninspected: the guard answers 500 like the shim's
// fail-closed path.
func TestGuardBodyReadErrorFailsClosed(t *testing.T) {
	_ = captureSlog(t)
	n := newGuardOnlyStack(t, nil)
	req := httptest.NewRequest(http.MethodPost, "/teste", nil)
	req.Body = failingBody{}
	req.ContentLength = 10
	req.RemoteAddr = "192.0.2.1:1234"
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, "Security check failed", rec.Body.String())
}

// TestGuardWAFLogsRuleIDsNotPayloads verifies block logs name the CRS rules
// that matched and never echo the request payload.
func TestGuardWAFLogsRuleIDsNotPayloads(t *testing.T) {
	logs := captureSlog(t)
	n := newGuardOnlyStack(t, nil)
	require.Equal(t, http.StatusBadRequest, serveGuardRequest(n, "/teste?secret=hunter2&name=1%27%20OR%20%271%27%3D%271").Code)
	out := logs.String()
	require.Contains(t, out, "check=suspicious_activity")
	require.Contains(t, out, "trigger=")
	require.Contains(t, out, "942")
	require.NotContains(t, out, "hunter2")
}

func TestGuardRequestURIFallsBackToURL(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/a?b=c", nil)
	require.Equal(t, "/a?b=c", guardRequestURI(req))
	req.RequestURI = ""
	require.Equal(t, "/a?b=c", guardRequestURI(req))
}

// TestGuardContentTypePolicySameVerdictAcrossBodyCap verifies a body's
// Content-Type is judged the same whether the body fits in max_body_bytes or
// is truncated: header rules always see the client-sent header.
func TestGuardContentTypePolicySameVerdictAcrossBodyCap(t *testing.T) {
	n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.MaxBodyBytes = 64 })
	small := `{"name":"alice"}`
	large := `{"name":"` + strings.Repeat("a", 200) + `"}`
	cases := []struct {
		description string
		contentType string
		want        int
	}{
		{"text/plain is disallowed by CRS 920420", "text/plain", http.StatusBadRequest},
		{"missing content type is rejected by CRS 920640", "", http.StatusBadRequest},
		{"application/json is allowed", "application/json", http.StatusOK},
	}
	for _, c := range cases {
		for _, body := range []string{small, large} {
			t.Run(fmt.Sprintf("%s, %d byte body", c.description, len(body)), func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/teste", strings.NewReader(body))
				if c.contentType != "" {
					req.Header.Set("Content-Type", c.contentType)
				}
				req.RemoteAddr = "192.0.2.1:1234"
				rec := httptest.NewRecorder()
				n.ServeHTTP(rec, req)
				require.Equal(t, c.want, rec.Code, "body: %s", rec.Body.String())
			})
		}
	}
}

// TestGuardAttackRuleFamilies pins which CRS rule families count as attacks
// (toward auto-ban) and which are protocol or policy verdicts (reject only).
func TestGuardAttackRuleFamilies(t *testing.T) {
	cases := []struct {
		id     int
		attack bool
	}{
		{911100, false}, {920420, false}, {920640, false}, {949110, false}, {200003, false},
		{913100, true}, {921110, true}, {930120, true}, {932160, true}, {941100, true}, {942100, true}, {944100, true},
	}
	for _, c := range cases {
		require.Equal(t, c.attack, guardIsAttackRule(c.id), "rule %d", c.id)
	}
}

// TestGuardExcludedRulesUnblockLegitimateContent verifies excluded_rules
// removes the named CRS rules for that guard only: content an application
// legitimately stores (file paths, text/plain bodies) passes once its rules
// are excluded, while a guard built without exclusions in the same process
// keeps blocking it.
func TestGuardExcludedRulesUnblockLegitimateContent(t *testing.T) {
	strict := newGuardOnlyStack(t, nil)
	tuned := newGuardOnlyStack(t, func(g *config.GuardConf) {
		g.ExcludedRules = []int{930100, 930110, 930120, 932160, 920420}
	})
	cases := []struct {
		description string
		contentType string
		body        string
	}{
		{"file path in a JSON field (CRS 930xxx, 932160)", "application/json", `{"path":"../../etc/passwd"}`},
		{"text/plain body (CRS 920420)", "text/plain", `{"name":"alice"}`},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			send := func(n http.Handler) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/prest/public/test", strings.NewReader(c.body))
				req.Header.Set("Content-Type", c.contentType)
				req.RemoteAddr = "192.0.2.1:1234"
				rec := httptest.NewRecorder()
				n.ServeHTTP(rec, req)
				return rec
			}
			// Without exclusions the request is rejected.
			require.Equal(t, http.StatusBadRequest, send(strict).Code)
			// With its rules excluded it reaches the handler untouched.
			rec := send(tuned)
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
			require.Equal(t, c.body, rec.Body.String())
		})
	}

	// Excluding the path rules does not open the door to other attack
	// families: SQL injection is still rejected by the tuned guard.
	require.Equal(t, http.StatusBadRequest, serveGuardRequest(tuned, guardTestInjection).Code)
}

// TestGuardExcludedRulesOnlyAcceptDetectionRules verifies excluded_rules
// fails closed for anything other than a CRS detection rule (911100 to
// 944999): removing the blocking evaluation (949110), CRS setup or
// paranoia-level markers (9xx0xx), or pREST's own rules would silently turn
// inspection off.
func TestGuardExcludedRulesOnlyAcceptDetectionRules(t *testing.T) {
	for _, id := range []int{0, -941100, 10001, 200002, 901001, 910100, 941011, 945100, 949110, 980170} {
		t.Run(fmt.Sprint(id), func(t *testing.T) {
			_, err := GuardMiddleware(config.GuardConf{PenetrationDetection: true, ExcludedRules: []int{id}})
			require.Error(t, err)
			require.Contains(t, err.Error(), "excluded_rules")
			require.Contains(t, err.Error(), fmt.Sprint(id))
		})
	}
	// Exclusions are irrelevant when inspection is off.
	_, err := GuardMiddleware(config.GuardConf{ExcludedRules: []int{949110}})
	require.NoError(t, err)
}

// TestGuardIgnoresClientRawBodyMarker verifies a client cannot send the
// internal header the guard uses to mark truncated bodies: a small JSON body
// keeps its JSON processing and its attack is still detected.
func TestGuardIgnoresClientRawBodyMarker(t *testing.T) {
	n := newGuardOnlyStack(t, nil)
	for _, value := range []string{"1", "0"} {
		req := httptest.NewRequest(http.MethodPost, "/teste", strings.NewReader(`{"name":"1' OR '1'='1"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(guardRawBodyHeader, value)
		req.RemoteAddr = "192.0.2.1:1234"
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "marker %q", value)
	}
}
