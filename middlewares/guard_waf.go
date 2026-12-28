package middlewares

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/corazawaf/coraza-coreruleset/v4"
	"github.com/corazawaf/coraza/v3"
	"github.com/corazawaf/coraza/v3/types"

	"github.com/prest/prest/v2/requestbudget"
)

const (
	guardDefaultMaxBodyBytes int64 = 8 << 10
	guardEngineBase          int64 = 6 << 20
	guardEngineArgFactor     int64 = 6 << 10
	guardEngineArgBytes      int64 = 2 << 10
	guardEngineByteFactor    int64 = 128

	guardMsgForbidden       = "Forbidden"
	guardMsgTooManyRequests = "Too many requests"
	guardMsgSuspicious      = "Suspicious activity detected"
	guardMsgIPBanned        = "IP address banned"
	guardMsgIPBannedNow     = "IP has been banned"
	guardMsgUnavailable     = "Service temporarily unavailable"
	guardMsgCheckFailed     = "Security check failed"
	guardMsgCloudBlocked    = "Cloud provider IP not allowed"

	guardRawBodyHeader = "X-Prest-Guard-Raw-Body"

	guardCRSDirectives = `Include @coraza.conf-recommended
SecRuleEngine On
SecRequestBodyAccess On
SecRequestBodyLimitAction ProcessPartial
SecResponseBodyAccess Off
SecAuditEngine Off
SecRule REQUEST_HEADERS:X-Prest-Guard-Raw-Body "@eq 1" "id:10001,phase:1,pass,nolog,t:none,ctl:requestBodyProcessor=URLENCODED"
Include @crs-setup.conf.example
SecAction "id:900200,phase:1,pass,t:none,nolog,setvar:'tx.allowed_methods=GET HEAD POST OPTIONS PUT PATCH DELETE'"
Include @owasp_crs/REQUEST-*.conf
SecRuleRemoveById 200002 942290
`
)

var (
	guardCRSMu   sync.Mutex
	guardCRSWAFs = map[string]coraza.WAF{}
)

func guardCRS(excludedRules []int) (coraza.WAF, error) {
	key, err := guardExcludedRulesKey(excludedRules)
	if err != nil {
		return nil, err
	}
	guardCRSMu.Lock()
	defer guardCRSMu.Unlock()
	if waf, ok := guardCRSWAFs[key]; ok {
		return waf, nil
	}
	directives := guardCRSDirectives
	if key != "" {
		directives += "SecRuleRemoveById " + key + "\n"
	}
	waf, err := coraza.NewWAF(coraza.NewWAFConfig().
		WithRootFS(coreruleset.FS).
		WithDirectives(directives))
	if err != nil {
		return nil, err
	}
	guardCRSWAFs[key] = waf
	return waf, nil
}

func guardExcludedRulesKey(ids []int) (string, error) {
	sorted := slices.Compact(slices.Sorted(slices.Values(ids)))
	parts := make([]string, len(sorted))
	for i, id := range sorted {
		if !guardIsDetectionRule(id) {
			return "", fmt.Errorf("excluded_rules: %d is not a CRS detection rule (allowed: 911100 to 944999, excluding 9xx000 to 9xx099)", id)
		}
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, " "), nil
}

func guardIsDetectionRule(id int) bool {
	family := id / 1000
	return family >= 911 && family <= 944 && id%1000 >= 100
}

type guardVerdict struct {
	rules  string
	attack bool
}

func (h *guardHandler) inspect(r *http.Request) (guardVerdict, error) {
	body, truncated, err := h.readBodyPrefix(r)
	if err != nil {
		return guardVerdict{}, &guardBodyError{err: err}
	}
	if truncated {
		body = []byte("body=" + url.QueryEscape(string(body)))
	}
	if err := requestbudget.From(r.Context()).Charge(guardEngineCharge(len(body))); err != nil {
		return guardVerdict{}, &guardBodyError{err: err}
	}

	tx := h.waf.NewTransaction()
	defer func() {
		tx.ProcessLogging()
		_ = tx.Close()
	}()

	client, cport := requestClientHost(r), 0
	if _, port, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		cport, _ = strconv.Atoi(port)
	}
	tx.ProcessConnection(client, cport, "", 0)
	tx.ProcessURI(guardRequestURI(r), r.Method, r.Proto)
	for name, values := range r.Header {
		if http.CanonicalHeaderKey(name) == guardRawBodyHeader {
			continue
		}
		for _, value := range values {
			tx.AddRequestHeader(name, value)
		}
	}
	if truncated {
		tx.AddRequestHeader(guardRawBodyHeader, "1")
	}
	if r.Host != "" {
		tx.AddRequestHeader("Host", r.Host)
		tx.SetServerName(r.Host)
	}
	if r.ContentLength > 0 && r.Header.Get("Content-Length") == "" {
		tx.AddRequestHeader("Content-Length", strconv.FormatInt(r.ContentLength, 10))
	}
	for _, te := range r.TransferEncoding {
		tx.AddRequestHeader("Transfer-Encoding", te)
	}
	if it := tx.ProcessRequestHeaders(); it != nil {
		return guardMatchedRules(tx, it.RuleID), nil
	}
	if len(body) > 0 {
		it, _, err := tx.WriteRequestBody(body)
		if err != nil {
			return guardVerdict{}, err
		}
		if it != nil {
			return guardMatchedRules(tx, it.RuleID), nil
		}
	}
	it, err := tx.ProcessRequestBody()
	if err != nil {
		return guardVerdict{}, err
	}
	if it != nil {
		return guardMatchedRules(tx, it.RuleID), nil
	}
	return guardVerdict{}, nil
}

func guardEngineCharge(n int) int64 {
	if n <= 0 {
		return 0
	}
	size := int64(n)
	fixed := guardEngineBase + guardEngineArgFactor*min(size, guardEngineArgBytes)
	if size > (math.MaxInt64-fixed)/guardEngineByteFactor {
		return math.MaxInt64
	}
	return fixed + guardEngineByteFactor*size
}

type guardBodyError struct {
	err error
}

func (e *guardBodyError) Error() string { return e.err.Error() }

func (e *guardBodyError) Unwrap() error { return e.err }

func guardBodyRefusal(err error) (int, string) {
	if errors.Is(err, requestbudget.ErrExhausted) {
		return http.StatusServiceUnavailable, guardMsgUnavailable
	}
	return http.StatusInternalServerError, guardMsgCheckFailed
}

func (h *guardHandler) readBodyPrefix(r *http.Request) ([]byte, bool, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, false, nil
	}
	prefix, err := io.ReadAll(io.LimitReader(r.Body, h.maxBodyBytes+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(prefix), r.Body), r.Body}
	if err != nil {
		return nil, false, err
	}
	if int64(len(prefix)) > h.maxBodyBytes {
		return prefix[:h.maxBodyBytes], true, nil
	}
	return prefix, false, nil
}

func guardMatchedRules(tx types.Transaction, interruptingRule int) guardVerdict {
	ids := map[int]bool{interruptingRule: true}
	for _, matched := range tx.MatchedRules() {
		if id := matched.Rule().ID(); id >= 911000 && id < 949000 && id%1000 >= 100 {
			ids[id] = true
		}
	}
	var verdict guardVerdict
	sorted := make([]int, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
		verdict.attack = verdict.attack || guardIsAttackRule(id)
	}
	sort.Ints(sorted)
	parts := make([]string, len(sorted))
	for i, id := range sorted {
		parts[i] = strconv.Itoa(id)
	}
	verdict.rules = "crs rules " + strings.Join(parts, ",")
	return verdict
}

func guardIsAttackRule(id int) bool {
	family := id / 1000
	return family == 913 || family == 921 || (family >= 930 && family <= 944)
}

func guardRequestURI(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}
