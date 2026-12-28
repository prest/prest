package middlewares

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/types"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/requestbudget"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"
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

type guardRecordingCharger struct {
	total int64
	calls int
	fail  bool
}

func (c *guardRecordingCharger) Charge(n int64) error {
	c.calls++
	if c.fail {
		return requestbudget.ErrExhausted
	}
	c.total += n
	return nil
}

// guardDenseBodies returns value-dense bodies of about size bytes for every
// Coraza body processor the guard can select: JSON, urlencoded, multipart
// and XML.
func guardDenseBodies(size int) map[string]struct {
	contentType string
	body        []byte
} {
	fill := func(prefix, unit, suffix string) []byte {
		n := (size - len(prefix) - len(suffix)) / len(unit)
		return []byte(prefix + strings.Repeat(unit, n) + suffix)
	}
	json := fill(`{"a":[`, `1,`, `1]}`)
	return map[string]struct {
		contentType string
		body        []byte
	}{
		"json":                 {"application/json", json},
		"json objects":         {"application/json", fill(`[`, `{},`, `{}]`)},
		"json keys":            {"application/json", guardDistinctKeys(size)},
		"urlencoded":           {"application/x-www-form-urlencoded", fill("", "a=1&", "a=1")},
		"urlencoded bare keys": {"application/x-www-form-urlencoded", fill("", "a&", "a")},
		"multipart": {"multipart/form-data; boundary=b",
			fill("", "--b\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n", "--b--\r\n")},
		"multipart minimal parts": {"multipart/form-data; boundary=b", fill("", "--b\r\n\r\n1\r\n", "--b--\r\n")},
		"multipart compact named parts": {"multipart/form-data; boundary=b",
			fill("", "--b\r\nContent-Disposition:form-data;name=a\r\n\r\n\r\n", "--b--\r\n")},
		"xml":            {"application/xml", fill("<a>", "<b>1</b>", "</a>")},
		"xml attributes": {"application/xml", fill("<a>", `<b c="1"/>`, "</a>")},
	}
}

func guardDistinctKeys(size int) []byte {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; b.Len() < size-16; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":1`, i)
	}
	b.WriteByte('}')
	return []byte(b.String())
}

// The guard charges guardEngineCharge(inspected prefix) to the request budget
// once, before Coraza parses it, and a bodiless request is not charged. That
// the charge covers the engine's peak heap is TestGuardChargeCoversEngine.
func TestGuardChargesPrefixParse(t *testing.T) {
	const prefixSize = 8 << 10

	t.Run("the prefix is charged before inspection", func(t *testing.T) {
		n := newGuardOnlyStack(t, nil)
		bodies := guardDenseBodies(prefixSize)
		// One shape per body processor: the charge depends only on the length.
		// "json objects" (empty objects, no arguments) keeps the JSON processor
		// cheap here; the costly shapes are TestGuardChargeCoversEngine's.
		for _, name := range []string{"json objects", "urlencoded", "multipart", "xml"} {
			c := bodies[name]
			charger := &guardRecordingCharger{}
			req := httptest.NewRequest(http.MethodPost, "/teste", bytes.NewReader(c.body))
			req.Header.Set("Content-Type", c.contentType)
			req.RemoteAddr = "192.0.2.1:1234"
			req = req.WithContext(requestbudget.With(req.Context(), charger))
			n.ServeHTTP(httptest.NewRecorder(), req)
			require.Equal(t, guardEngineCharge(len(c.body)), charger.total, name)
			require.Equal(t, 1, charger.calls, name)
		}
	})

	t.Run("the charge is 6 MiB + 6 KiB per byte up to 2 KiB + 128 per byte", func(t *testing.T) {
		require.Zero(t, guardEngineCharge(0))
		require.Zero(t, guardEngineCharge(-1))
		require.Equal(t, int64(6<<20+6<<10+128), guardEngineCharge(1))
		require.Equal(t, int64(18<<20+128*2048), guardEngineCharge(2048))
		// 19 MiB at the default 8 KiB prefix; 22,020,736 bytes (21 MiB + 640)
		// for the escaped prefix of a longer body (3 x 8192 + 5 bytes).
		require.Equal(t, int64(19<<20), guardEngineCharge(prefixSize))
		require.Equal(t, int64(18<<20+128*(3*prefixSize+5)), guardEngineCharge(3*prefixSize+5))
		require.Equal(t, int64(22020736), guardEngineCharge(3*prefixSize+5))
	})

	t.Run("a bodiless request is not charged", func(t *testing.T) {
		n := newGuardOnlyStack(t, nil)
		charger := &guardRecordingCharger{}
		req := httptest.NewRequest(http.MethodGet, "/teste", nil)
		req.RemoteAddr = "192.0.2.1:1234"
		n.ServeHTTP(httptest.NewRecorder(), req.WithContext(requestbudget.With(req.Context(), charger)))
		require.Zero(t, charger.total)
	})

	t.Run("a truncated prefix is charged on the bytes Coraza parses", func(t *testing.T) {
		n := newGuardOnlyStack(t, func(g *config.GuardConf) { g.MaxBodyBytes = 16 })
		charger := &guardRecordingCharger{}
		payload := `{"pad":"x x x x x x x x x x x x x x x x x x x"}`
		req := httptest.NewRequest(http.MethodPost, "/teste", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "192.0.2.1:1234"
		req = req.WithContext(requestbudget.With(req.Context(), charger))
		n.ServeHTTP(httptest.NewRecorder(), req)
		parsed := "body=" + url.QueryEscape(payload[:16])
		require.Equal(t, guardEngineCharge(len(parsed)), charger.total)
	})
}

// guardEngineCharge never decreases, never overflows (it saturates at
// MaxInt64), and is never below the guard's previous charge of
// max(1 MiB, 100 x n), for every prefix length up to 1 GiB and at max int.
func TestGuardEngineChargeIsMonotoneAndSaturating(t *testing.T) {
	prev := guardEngineCharge(0)
	check := func(n int) {
		got := guardEngineCharge(n)
		if got < prev || got < max(int64(1<<20), 100*int64(n)) {
			t.Fatalf("n=%d: charge %d, previous point %d, previous formula %d", n, got, prev, max(int64(1<<20), 100*int64(n)))
		}
		prev = got
	}
	for n := 1; n <= 1<<16; n++ {
		check(n)
	}
	for n := 1 << 16; n <= 1<<30; n += 4093 {
		check(n)
	}
	check(1 << 30)
	require.Equal(t, int64(math.MaxInt64), guardEngineCharge(math.MaxInt))
	require.Equal(t, int64(math.MaxInt64), guardEngineCharge(math.MaxInt64/128))
	limit := int((math.MaxInt64 - (18 << 20)) / 128)
	require.Equal(t, int64(18<<20)+128*int64(limit), guardEngineCharge(limit))
	require.Equal(t, int64(math.MaxInt64), guardEngineCharge(limit+1))
}

// A refused budget charge stops the request in both enforcing and passive
// modes: the WAF never parses the body, the handler (here a DELETE with a
// side effect) never runs, and the client gets the refusal. Behind BodyLimit
// the refusal is BodyLimit's own 413; with a bare charger it is the guard's
// 503.
func TestGuardRefusedChargeStopsTheRequest(t *testing.T) {
	cases := []struct {
		description string
		passive     bool
		bodyLimit   bool
		status      int
		body        string
	}{
		{"enforcing guard behind BodyLimit: 413, no delete", false, true,
			http.StatusRequestEntityTooLarge, `{"error":"request body is too large to process"}`},
		{"passive guard behind BodyLimit: 413, no delete", true, true,
			http.StatusRequestEntityTooLarge, `{"error":"request body is too large to process"}`},
		{"enforcing guard with a refusing charger: 503, no delete", false, false,
			http.StatusServiceUnavailable, "Service temporarily unavailable"},
		{"passive guard with a refusing charger: 503, no delete", true, false,
			http.StatusServiceUnavailable, "Service temporarily unavailable"},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			_ = captureSlog(t)
			handler, err := GuardMiddleware(config.GuardConf{
				PenetrationDetection: true, CacheFailOpen: true, CachePrefix: "prest_guard",
				MaxBodyBytes: 8192, Passive: c.passive,
			})
			require.NoError(t, err)
			deleted := false
			stack := []negroni.Handler{handler, negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, _ http.HandlerFunc) {
				if r.Method == http.MethodDelete {
					deleted = true
				}
				w.WriteHeader(http.StatusOK)
			})}
			// 512 KiB of in-flight budget is below guardEngineCharge of any
			// prefix (at least 6 MiB), so BodyLimit refuses every guarded
			// request with a body.
			if c.bodyLimit {
				stack = append([]negroni.Handler{BodyLimit(64<<10, 512<<10, time.Second)}, stack...)
			}
			n := negroni.New(stack...)
			// The body carries an attack only the body processor can see: a
			// "Suspicious activity" answer would mean the WAF parsed it.
			req := httptest.NewRequest(http.MethodDelete, "/prest-test/public/users", strings.NewReader(`{"name": "1' OR '1'='1"}`))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "192.0.2.1:1234"
			charger := &guardRecordingCharger{fail: true}
			if !c.bodyLimit {
				req = req.WithContext(requestbudget.With(req.Context(), charger))
			}
			rec := httptest.NewRecorder()
			n.ServeHTTP(rec, req)

			require.False(t, deleted, "the handler must not run after a refused charge")
			require.Equal(t, c.status, rec.Code)
			if c.bodyLimit {
				require.JSONEq(t, c.body, rec.Body.String())
			} else {
				require.Equal(t, 1, charger.calls)
				require.Equal(t, c.body, rec.Body.String())
			}
		})
	}
}

// Any error reading the body for inspection stops the request in both
// enforcing and passive modes: the handler (a DELETE with a side effect)
// never runs, and the client gets the body layer's refusal (BodyLimit's
// 413/400) or, without BodyLimit, the guard's 500.
func TestGuardBodyReadFailureStopsTheRequest(t *testing.T) {
	overCap := strings.Repeat("a", 128<<10)
	cases := []struct {
		description string
		bodyLimit   bool
		body        func() io.Reader
		status      int
		response    string
		jsonBody    bool
	}{
		{"chunked body over BodyLimit's 64 KiB cap: BodyLimit's 413", true,
			func() io.Reader { return strings.NewReader(`{"name":"` + overCap + `"}`) },
			http.StatusRequestEntityTooLarge, `{"error":"request body exceeds the limit of 65536 bytes"}`, true},
		{"mid-body read error behind BodyLimit: BodyLimit's 400", true,
			func() io.Reader { return io.MultiReader(strings.NewReader(`{"name":`), failingBody{}) },
			http.StatusBadRequest, `{"error":"could not read request body"}`, true},
		{"mid-body read error without BodyLimit: the guard's 500", false,
			func() io.Reader { return io.MultiReader(strings.NewReader(`{"name":`), failingBody{}) },
			http.StatusInternalServerError, "Security check failed", false},
	}
	for _, c := range cases {
		for _, passive := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s (passive %t)", c.description, passive), func(t *testing.T) {
				_ = captureSlog(t)
				handler, err := GuardMiddleware(config.GuardConf{
					PenetrationDetection: true, CacheFailOpen: true, CachePrefix: "prest_guard",
					MaxBodyBytes: 8192, Passive: passive,
				})
				require.NoError(t, err)
				deleted := false
				stack := []negroni.Handler{handler, negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, _ http.HandlerFunc) {
					if r.Method == http.MethodDelete {
						deleted = true
					}
					w.WriteHeader(http.StatusOK)
				})}
				if c.bodyLimit {
					stack = append([]negroni.Handler{BodyLimit(64<<10, 100<<20, time.Second)}, stack...)
				}
				// ContentLength -1: a chunked body whose size is unknown up front.
				req := httptest.NewRequest(http.MethodDelete, "/prest-test/public/users", io.NopCloser(c.body()))
				req.ContentLength = -1
				req.Header.Set("Content-Type", "application/json")
				req.RemoteAddr = "192.0.2.1:1234"
				rec := httptest.NewRecorder()
				negroni.New(stack...).ServeHTTP(rec, req)

				require.False(t, deleted, "the handler must not run after a failed body read")
				require.Equal(t, c.status, rec.Code)
				if c.jsonBody {
					require.JSONEq(t, c.response, rec.Body.String())
				} else {
					require.Equal(t, c.response, rec.Body.String())
				}
			})
		}
	}
}

// guardCountingWAF counts the transactions the guard opens, to prove a
// refused charge stops the request before the rule engine.
type guardCountingWAF struct {
	coraza.WAF
	txs atomic.Int32
}

func (w *guardCountingWAF) NewTransaction() types.Transaction {
	w.txs.Add(1)
	return w.WAF.NewTransaction()
}

func (w *guardCountingWAF) NewTransactionWithID(id string) types.Transaction {
	w.txs.Add(1)
	return w.WAF.NewTransactionWithID(id)
}

// guardBudgetStack is BodyLimit (64 KiB body cap, the given in-flight budget,
// and the given budget wait in place of bodyLimitBudgetWait) in front of the
// guard, whose WAF counts transactions, in front of next.
func guardBudgetStack(t *testing.T, inflight int64, wait time.Duration, next negroni.HandlerFunc) (*negroni.Negroni, *guardCountingWAF) {
	t.Helper()
	handler, err := GuardMiddleware(config.GuardConf{
		PenetrationDetection: true, CacheFailOpen: true, CachePrefix: "prest_guard",
		MaxBodyBytes: guardDefaultMaxBodyBytes,
	})
	require.NoError(t, err)
	h := handler.(*guardHandler)
	counting := &guardCountingWAF{WAF: h.waf}
	h.waf = counting
	limit := newBodyLimit(64<<10, inflight, time.Second)
	limit.wait = wait
	return negroni.New(limit, h, next), counting
}

func guardBudgetRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/prest-test/public/users", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:1234"
	return req
}

// With an in-flight budget below guardEngineCharge of the prefix (but above
// the body cap), every guarded body request is refused with BodyLimit's 413
// before the guard opens a Coraza transaction and before next; one more
// charge's worth of budget admits it.
func TestGuardChargeAboveBudgetRefusedBeforeEngine(t *testing.T) {
	const body = `{"name":"pREST"}`
	charge := guardEngineCharge(len(body))
	cases := []struct {
		description string
		inflight    int64
		status      int
		txs         int32
		next        bool
	}{
		{"budget one byte below the charge: 413, no transaction, next not run", charge - 1, http.StatusRequestEntityTooLarge, 0, false},
		{"budget of the charge plus the body cap: admitted, one transaction", charge + 64<<10, http.StatusOK, 1, true},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			ran := false
			n, counting := guardBudgetStack(t, c.inflight, time.Second, func(w http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
				ran = true
				w.WriteHeader(http.StatusOK)
			})
			rec := httptest.NewRecorder()
			n.ServeHTTP(rec, guardBudgetRequest(body))
			require.Equal(t, c.status, rec.Code)
			require.Equal(t, c.txs, counting.txs.Load())
			require.Equal(t, c.next, ran)
			if c.status == http.StatusRequestEntityTooLarge {
				require.JSONEq(t, `{"error":"request body is too large to process"}`, rec.Body.String())
			}
		})
	}
}

// With a budget between one and two engine charges, a second guarded body
// request arriving while the first still holds its charge waits for the
// budget's wait (here 300 ms), then gets 503 without reaching the engine;
// the first completes normally.
func TestGuardSecondConcurrentBodyGets503(t *testing.T) {
	const body = `{"name":"pREST"}`
	const wait = 300 * time.Millisecond
	charge := guardEngineCharge(len(body))
	entered, release := make(chan struct{}), make(chan struct{})
	n, counting := guardBudgetStack(t, charge*3/2, wait, func(w http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
	})

	first := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, guardBudgetRequest(body))
		first <- rec.Code
	}()
	<-entered

	start := time.Now()
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, guardBudgetRequest(body))
	elapsed := time.Since(start)
	close(release)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.NotEmpty(t, rec.Header().Get("Retry-After"))
	require.GreaterOrEqual(t, elapsed, wait)
	require.Less(t, elapsed, time.Second)
	require.Equal(t, http.StatusOK, <-first)
	require.Equal(t, int32(1), counting.txs.Load(), "only the first request reaches the engine")
}

// guardSweepShape is one body shape of the engine-charge sweep: body returns
// at most n bytes of that shape. A raw shape is sent past
// guard.max_body_bytes, so the guard escapes the prefix and Coraza parses it
// as one urlencoded argument.
type guardSweepShape struct {
	name        string
	contentType string
	raw         bool
	body        func(n int) []byte
}

func guardSweepFill(n int, prefix, suffix string, unit func(i int) string) []byte {
	var b strings.Builder
	b.WriteString(prefix)
	for i := 0; ; i++ {
		u := unit(i)
		if b.Len()+len(u)+len(suffix) > n {
			break
		}
		b.WriteString(u)
	}
	b.WriteString(suffix)
	return []byte(b.String())
}

// guardSweepShortKeys is attack r2's shape: one JSON object of many short
// distinct keys.
func guardSweepShortKeys(n int) []byte {
	return guardSweepFill(n, `{"a0":1`, `}`, func(i int) string { return `,"a` + strconv.Itoa(i+1) + `":1` })
}

func guardSweepShapes() []guardSweepShape {
	return []guardSweepShape{
		{"json short keys", "application/json", false, guardSweepShortKeys},
		{"json nested objects", "application/json", false, func(n int) []byte {
			depth := max((n-1)/6, 1)
			return []byte(strings.Repeat(`{"a":`, depth) + "1" + strings.Repeat("}", depth))
		}},
		{"json number array", "application/json", false, func(n int) []byte {
			return guardSweepFill(n, "[1", "]", func(int) string { return ",1" })
		}},
		{"json string array", "application/json", false, func(n int) []byte {
			return guardSweepFill(n, `["a"`, "]", func(int) string { return `,"a"` })
		}},
		{"urlencoded", "application/x-www-form-urlencoded", false, func(n int) []byte {
			return guardSweepFill(n, "a=1", "", func(i int) string { return "&" + string(rune('a'+i%26)) + "=" + strconv.Itoa(i%10) })
		}},
		{"raw body escaped", "application/json", true, guardSweepShortKeys},
		{"multipart tiny parts", "multipart/form-data; boundary=b", false, func(n int) []byte {
			return guardSweepFill(n, "", "--b--\r\n", func(int) string { return "--b\r\nContent-Disposition:form-data;name=a\r\n\r\n\r\n" })
		}},
		{"xml tiny elements", "application/xml", false, func(n int) []byte {
			return guardSweepFill(n, "<a>", "</a>", func(int) string { return "<b>1</b>" })
		}},
	}
}

// guardHeapObjects is the runtime's count of bytes in heap objects (live and
// not yet swept), the runtime/metrics form of MemStats.HeapAlloc. Reading it
// does not stop the world.
const guardHeapObjects = "/memory/classes/heap/objects:bytes"

// guardGCPercent is the GC percent of a measurement (see guardPeakHeap).
const guardGCPercent = 5

// guardStopTheWorldGC is the GODEBUG setting that makes the collector mark and
// sweep with the program stopped. The runtime reads it at start, so
// startGuardEngineRun sets it for the measurement processes.
const guardStopTheWorldGC = "gcstoptheworld=2"

// guardPeakHeap runs fn and returns the highest heap-objects reading taken
// while it ran, minus the reading after two forced GCs before it started.
//
// Method: the caller sets the GC percent to guardGCPercent, so the collector
// runs whenever the heap grows by about that much over the last marked heap,
// and the process runs with guardStopTheWorldGC, so fn allocates nothing while
// a cycle marks and sweeps. A heap reading taken at any instant is then the
// live heap at the last cycle plus what was allocated since: never below the
// live heap, and at most guardGCPercent of garbage above it. With the
// concurrent collector the garbage allocated during a cycle counted too, and
// on a machine with few free CPUs it was larger than the live heap. A
// goroutine reads the heap every 50 µs (no stop-the-world) until fn returns
// and once more after.
// Two GCs before the run empty sync.Pool (and its victim cache), so Coraza's
// and Go's pools start cold and fn pays for every object it uses.
func guardPeakHeap(fn func()) int64 {
	read := func(s []metrics.Sample) uint64 {
		metrics.Read(s)
		return s[0].Value.Uint64()
	}
	runtime.GC()
	runtime.GC()
	base := read([]metrics.Sample{{Name: guardHeapObjects}})
	stop, peak := make(chan struct{}), make(chan uint64)
	go func() {
		s := []metrics.Sample{{Name: guardHeapObjects}}
		var high uint64
		for {
			high = max(high, read(s))
			select {
			case <-stop:
				peak <- max(high, read(s))
				return
			default:
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()
	fn()
	close(stop)
	return int64(<-peak) - int64(base)
}

// guardSweepPoint inspects one body of shape s at size n through the guard's
// own inspect and returns the charge the guard made and the peak heap of the
// inspection. Non-raw shapes run with guard.max_body_bytes covering n (never
// below the 8 KiB default); the raw shape runs with guard.max_body_bytes = n
// and a longer body, so the guard escapes an n-byte prefix (the charge is on
// the escaped length).
func guardSweepPoint(t *testing.T, h *guardHandler, s guardSweepShape, n int) (charge, peak int64) {
	t.Helper()
	body := s.body(n)
	h.maxBodyBytes = max(int64(n), guardDefaultMaxBodyBytes)
	if s.raw {
		h.maxBodyBytes = int64(n)
		body = s.body(n + 64)
	}
	charger := &guardRecordingCharger{}
	req := httptest.NewRequest(http.MethodPost, "/prest-test/public/users", bytes.NewReader(body))
	req.Header.Set("Content-Type", s.contentType)
	req.RemoteAddr = "192.0.2.1:1234"
	req = req.WithContext(requestbudget.With(req.Context(), charger))
	var err error
	peak = guardPeakHeap(func() { _, err = h.inspect(req) })
	require.NoError(t, err, "%s at %d", s.name, n)
	require.Equal(t, 1, charger.calls, "%s at %d", s.name, n)
	return charger.total, peak
}

// TestGuardChargeCoversEngine checks that the budget the guard charges before
// Coraza runs covers the peak heap of the inspection (see guardPeakHeap for
// the method), for every body processor and for the escaped raw-body path.
// The default run checks every shape at the 8 KiB default prefix (the attack
// shape, an 8 KiB object of many short keys, among them). PREST_GUARD_SWEEP=1
// runs every shape at 2^k-1, 2^k and 2^k+1 bytes for k = 8..18.
//
// The measurement sets the process-wide GC percent and reads the process-wide
// heap, so it must not share a process with other tests. The shapes are
// measured in child processes of this same test binary (guardEngineShapeEnv
// lists a child's shapes), with the same code and assertions, one shape after
// the other inside a child as before. The parent only runs the children and
// fails when one does, so the children run side by side and in parallel with
// the package's other tests.
func TestGuardChargeCoversEngine(t *testing.T) {
	if shapes, ok := os.LookupEnv(guardEngineShapeEnv); ok {
		guardChargeCoversEngine(t, strings.Split(shapes, ","))
		return
	}
	t.Parallel()
	for _, group := range guardEngineGroups() {
		t.Run(strings.Join(group, ","), func(t *testing.T) {
			t.Parallel()
			run := takeGuardEngineRun(group)
			if run == nil {
				var timeout time.Duration
				if deadline, ok := t.Deadline(); ok {
					timeout = time.Until(deadline)
				}
				run = startGuardEngineRun(group, timeout)
			}
			<-run.done
			out, readErr := os.ReadFile(run.path)
			_ = os.Remove(run.path)
			t.Logf("measurement process output:\n%s", childOutput(out))
			require.NoError(t, readErr)
			require.NoError(t, run.err, "the measurement process failed")
			require.Contains(t, string(out), "--- PASS: TestGuardChargeCoversEngine", "the measurement ran and passed")
			for _, name := range group {
				require.Contains(t, string(out), name+" ", "the measurement covered %s", name)
			}
		})
	}
}

// guardEngineShapeEnv lists, comma separated, the shapes a child process
// measures.
const guardEngineShapeEnv = "PREST_GUARD_ENGINE_SHAPE"

// guardEngineRun is one measurement child process: done closes when it has
// exited, with its exit error; its combined output is in the file at path.
type guardEngineRun struct {
	done chan struct{}
	path string
	err  error
}

// startGuardEngineRun starts a child process of this test binary that
// measures the group's shapes, alone in its process. Its output goes to a
// file and the parent only waits for its exit, so the parent's own
// allocation-measuring tests see no allocation from the child.
func startGuardEngineRun(group []string, timeout time.Duration) *guardEngineRun {
	args := []string{"-test.run=^TestGuardChargeCoversEngine$", "-test.count=1", "-test.v"}
	if timeout > 0 {
		args = append(args, "-test.timeout="+timeout.String())
	}
	run := &guardEngineRun{done: make(chan struct{})}
	out, err := os.CreateTemp("", "guard-engine-*.log")
	if err != nil {
		run.err = err
		close(run.done)
		return run
	}
	run.path = out.Name()
	cmd := exec.Command(os.Args[0], args...)
	godebug := guardStopTheWorldGC
	if inherited := os.Getenv("GODEBUG"); inherited != "" {
		godebug = inherited + "," + godebug
	}
	cmd.Env = append(os.Environ(), guardEngineShapeEnv+"="+strings.Join(group, ","), "GODEBUG="+godebug)
	cmd.Stdout, cmd.Stderr = out, out
	run.err = cmd.Start()
	_ = out.Close()
	if run.err != nil {
		close(run.done)
		return run
	}
	go func() {
		run.err = cmd.Wait()
		close(run.done)
	}()
	return run
}

// childOutput is a child process's output as the parent logs it: its
// coverage lines are renamed, so go test, which reads the last coverage line
// of a package's output, reports the parent's.
func childOutput(out []byte) []byte {
	return bytes.ReplaceAll(out, []byte("coverage: "), []byte("child coverage, "))
}

// guardEngineEarly holds the children TestMain starts when the package starts,
// keyed by group, so they measure while the package's sequential tests run
// instead of after them. Each is taken once; a later -count iteration, or a
// run TestMain did not foresee, starts its own children.
var guardEngineEarly = struct {
	sync.Mutex
	runs map[string]*guardEngineRun
}{runs: map[string]*guardEngineRun{}}

func takeGuardEngineRun(group []string) *guardEngineRun {
	guardEngineEarly.Lock()
	defer guardEngineEarly.Unlock()
	key := strings.Join(group, ",")
	run := guardEngineEarly.runs[key]
	delete(guardEngineEarly.runs, key)
	return run
}

// guardEngineSelected reports whether the -test.run and -test.skip flags
// select TestGuardChargeCoversEngine (on its top-level name).
func guardEngineSelected() bool {
	const name = "TestGuardChargeCoversEngine"
	matches := func(flagName string) (bool, bool) {
		pattern := flag.Lookup(flagName).Value.String()
		if pattern == "" {
			return false, false
		}
		ok, err := regexp.MatchString(strings.Split(pattern, "/")[0], name)
		return ok, err == nil
	}
	if ok, set := matches("test.run"); set && !ok {
		return false
	}
	if ok, _ := matches("test.skip"); ok {
		return false
	}
	return true
}

func TestMain(m *testing.M) {
	flag.Parse()
	if _, child := os.LookupEnv(guardEngineShapeEnv); !child && guardEngineSelected() {
		var timeout time.Duration
		if g, ok := flag.Lookup("test.timeout").Value.(flag.Getter); ok {
			timeout, _ = g.Get().(time.Duration)
		}
		for _, group := range guardEngineGroups() {
			guardEngineEarly.runs[strings.Join(group, ",")] = startGuardEngineRun(group, timeout)
		}
	}
	os.Exit(m.Run())
}

// guardEngineGroups splits the shapes over the child processes: the three JSON
// shapes of many values take seconds each under -race, so each
// gets its own process; the others take under a second together and share one.
func guardEngineGroups() [][]string {
	alone := map[string]bool{"json short keys": true, "json number array": true, "json string array": true}
	var groups [][]string
	var rest []string
	for _, s := range guardSweepShapes() {
		if alone[s.name] {
			groups = append(groups, []string{s.name})
		} else {
			rest = append(rest, s.name)
		}
	}
	return append(groups, rest)
}

func guardChargeCoversEngine(t *testing.T, shapes []string) {
	handler, err := GuardMiddleware(config.GuardConf{
		PenetrationDetection: true, CacheFailOpen: true, CachePrefix: "prest_guard",
		MaxBodyBytes: guardDefaultMaxBodyBytes,
	})
	require.NoError(t, err)
	h := handler.(*guardHandler)

	sizes := []int{int(guardDefaultMaxBodyBytes)}
	if os.Getenv("PREST_GUARD_SWEEP") == "1" {
		sizes = sizes[:0]
		for k := 8; k <= 18; k++ {
			sizes = append(sizes, 1<<k-1, 1<<k, 1<<k+1)
		}
	}

	// One small inspection per shape outside the measurement: Coraza's lazy
	// one-off initialisation is not a per-request cost.
	for _, s := range guardSweepShapes() {
		guardSweepPoint(t, h, s, 64)
	}

	require.Contains(t, os.Getenv("GODEBUG"), guardStopTheWorldGC, "the measurement needs the stop-the-world collector")
	gcPercent := debug.SetGCPercent(guardGCPercent)
	t.Cleanup(func() { debug.SetGCPercent(gcPercent) })

	worst, worstAt := 0.0, ""
	measured := 0
	for _, s := range guardSweepShapes() {
		if !slices.Contains(shapes, s.name) {
			continue
		}
		measured++
		for _, n := range sizes {
			charge, peak := guardSweepPoint(t, h, s, n)
			// The heap reading is process-wide: anything else that allocates
			// during the inspection (the runtime, the test framework) adds to
			// it, and a single 30 MB reading next to 5 MB ones has been seen
			// once in 264 points. An inspection on a cold pool allocates the
			// same every time, so a real excess repeats: a point over the
			// charge is measured up to twice more and fails only if every
			// reading is over it.
			for retry := 0; peak > charge && retry < 2; retry++ {
				_, again := guardSweepPoint(t, h, s, n)
				t.Logf("re-measured %s at %d: peak %d, then %d (charge %d)", s.name, n, peak, again, charge)
				peak = min(peak, again)
			}
			ratio := float64(peak) / float64(charge)
			t.Logf("%-20s n=%7d charge=%11d peak=%11d peak/charge=%.3f", s.name, n, charge, peak, ratio)
			if ratio > worst {
				worst, worstAt = ratio, fmt.Sprintf("%s at %d", s.name, n)
			}
			if peak > charge {
				t.Errorf("%s at %d bytes: the inspection's peak heap was %d bytes, more than the charge of %d", s.name, n, peak, charge)
			}
		}
	}
	require.Equal(t, len(shapes), measured, "unknown shape in %q", shapes)
	t.Logf("worst peak/charge %.3f (%s)", worst, worstAt)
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
