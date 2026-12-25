package controllers_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prest/prest/v2/adapters/postgres"
	"github.com/prest/prest/v2/app"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/integration/helpers"
	"github.com/stretchr/testify/require"
)

// These tests prove the process-wide prepared statement bound through real HTTP
// requests. The server is built in process with app.New (the production wiring)
// over the stack's Postgres, with a pool of one connection, so every statement
// lives on one session and the server's own pg_prepared_statements view counts
// exactly what the session retains. The compose prestd runs out of process with
// no idle connections, where neither a hook nor a single-session probe can
// observe the bound; hence the in process server.
//
// Not parallel: the statement cache is process-wide.

const (
	stmtBoundCapacity = 8
	stmtBoundDB       = "prest-test"
	stmtBoundTable    = "/" + stmtBoundDB + "/public/test"
	stmtBoundTimeout  = 15 * time.Second
)

var stmtBoundClient = &http.Client{Timeout: 10 * time.Second}

type stmtBoundServer struct {
	t      *testing.T
	url    string
	client *http.Client
}

// newStmtBoundServer starts the in-process server at capacity 8 and registers a
// bounded teardown. Restores the capacity and closes the adapter at cleanup.
func newStmtBoundServer(t *testing.T) *stmtBoundServer {
	t.Helper()
	return newStmtBoundServerCache(t, true)
}

// newStmtBoundServerCache is newStmtBoundServer with pg.cache set to pgCache.
func newStmtBoundServerCache(t *testing.T, pgCache bool) *stmtBoundServer {
	t.Helper()
	helpers.ServerURL(t)
	helpers.EnsureTestConfigEnv()

	queries := t.TempDir()
	dir := filepath.Join(queries, "stmtbound")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	// The probe: this session's own prepared statements, as the server counts them.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "prepared_count.read.sql"),
		[]byte("SELECT count(*) AS n FROM pg_prepared_statements"), 0o644))
	// The byte probe: statements, their SQL bytes, the longest text and the
	// backend's cached plan memory, as this session holds them.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "prepared_bytes.read.sql"),
		[]byte(`SELECT count(*) AS n,
       coalesce(sum(octet_length(statement)), 0) AS bytes,
       coalesce(max(octet_length(statement)), 0) AS max_len,
       (SELECT coalesce(sum(total_bytes), 0)
          FROM pg_backend_memory_contexts
         WHERE name LIKE 'CachedPlan%') AS plan_mem
FROM pg_prepared_statements`), 0o644))
	// A script that renders request parameters into its SQL text.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "paged.read.sql"),
		[]byte("SELECT id, name FROM test ORDER BY id {{limitOffset .page .size}}"), 0o644))

	// The compose env sets PREST_QUERIES_LOCATION and PREST_GUARD_*; the script
	// reader and the guard honour them over the in-process cfg, so override them
	// before Load. No t.Parallel in callers: t.Setenv forbids it.
	t.Setenv("PREST_QUERIES_LOCATION", queries)
	t.Setenv("PREST_GUARD_ENABLED", "false")
	t.Setenv("PREST_CACHE_ENABLED", "false")
	t.Setenv("PREST_ACCESS_RESTRICT", "false")
	cfg, err := config.Load()
	require.NoError(t, err)
	cfg.PGMaxOpenConn = 1
	cfg.PGMaxIdleConn = 1
	cfg.PGCache = pgCache
	cfg.Cache.Enabled = false
	cfg.Guard.Enabled = false
	cfg.AccessConf.Restrict = false
	cfg.AuthEnabled = false
	cfg.PluginMiddlewareList = nil
	cfg.QueriesPath = queries

	restore := postgres.SetStmtCacheCapacityExported(stmtBoundCapacity)
	t.Cleanup(restore)

	a, err := app.New(cfg)
	require.NoError(t, err)
	srv := httptest.NewServer(a.Handler)

	t.Cleanup(func() {
		srv.CloseClientConnections()
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.Close()
			postgres.Close(a.Config.Adapter)
		}()
		select {
		case <-done:
		case <-time.After(stmtBoundTimeout):
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("teardown did not finish in %s; goroutines:\n%s", stmtBoundTimeout, buf)
		}
	})
	return &stmtBoundServer{t: t, url: srv.URL, client: stmtBoundClient}
}

// do sends one request and returns the status and body.
func (s *stmtBoundServer) do(method, path string, body any, header map[string]string) (int, []byte) {
	s.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(s.t, err)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.url+path, rd)
	require.NoError(s.t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	require.NoError(s.t, err, "%s %s", method, path)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(s.t, err)
	return resp.StatusCode, out
}

// get requires the expected status and returns the body.
func (s *stmtBoundServer) get(path string, want int) []byte {
	s.t.Helper()
	status, body := s.do(http.MethodGet, path, nil, nil)
	require.Equal(s.t, want, status, "GET %s: %s", path, body)
	return body
}

// probe returns how many prepared statements the session holds right now,
// including the probe's own statement.
func (s *stmtBoundServer) probe() int {
	s.t.Helper()
	body := s.get("/_QUERIES/stmtbound/prepared_count", http.StatusOK)
	var rows []struct {
		N int `json:"n"`
	}
	require.NoError(s.t, json.Unmarshal(body, &rows), "body: %s", body)
	require.Len(s.t, rows, 1, "body: %s", body)
	return rows[0].N
}

// seedRows inserts n uniquely named rows into test and deletes them at cleanup.
func (s *stmtBoundServer) seedRows(prefix string, n int) []string {
	s.t.Helper()
	names := make([]string, n)
	rows := make([]map[string]any, n)
	for i := range names {
		names[i] = helpers.UniqueName(s.t, fmt.Sprintf("%s%d", prefix, i))
		rows[i] = map[string]any{"name": names[i]}
	}
	// Seed the rows the paging assertions read back.
	// Expected: 201 Created. Why: the tests need rows they own.
	status, body := s.do(http.MethodPost, "/batch"+stmtBoundTable, rows, nil)
	require.Equal(s.t, http.StatusCreated, status, "seed: %s", body)
	s.t.Cleanup(func() { s.deleteNames(names) })
	return names
}

func (s *stmtBoundServer) deleteNames(names []string) {
	for _, n := range names {
		req, err := http.NewRequest(http.MethodDelete,
			s.url+stmtBoundTable+"?name="+url.QueryEscape("$eq."+n), nil)
		if err != nil {
			continue
		}
		if resp, err := stmtBoundClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}
}

func requireBounded(t *testing.T, s *stmtBoundServer, what string) {
	t.Helper()
	require.LessOrEqual(t, s.probe(), stmtBoundCapacity, "%s: server-side prepared statements exceed the bound", what)
	require.LessOrEqual(t, postgres.StmtCacheLenExported(), stmtBoundCapacity, "%s: cache length exceeds the bound", what)
}

// TestPagedDistinctPages: each distinct _page is a distinct SQL text. A control
// at an unbounded capacity shows the probe sees retention; at capacity 8 the
// same traffic stays bounded and every response stays correct under eviction.
func TestPagedDistinctPages(t *testing.T) {
	s := newStmtBoundServer(t)
	names := s.seedRows("paged", 3)

	// Positive control at a huge capacity: 40 distinct pages are all retained.
	// Expected: probe n >= 40. Why: proves the probe observes retention at all.
	restore := postgres.SetStmtCacheCapacityExported(1 << 20)
	for page := 1; page <= 40; page++ {
		s.get(fmt.Sprintf("%s?_page=%d&_page_size=1", stmtBoundTable, page), http.StatusOK)
	}
	require.GreaterOrEqual(t, s.probe(), 40, "control: the probe must see retained statements")
	restore()
	require.LessOrEqual(t, postgres.StmtCacheLenExported(), stmtBoundCapacity, "restoring capacity evicts down to the bound")

	// Bounded: 40 more distinct pages at capacity 8; each filters to one seeded row.
	// Expected: 200 and exactly that row on page 1, [] on the later pages.
	// Why: eviction must never close a statement a request still uses.
	for page := 1; page <= 40; page++ {
		body := s.get(fmt.Sprintf("%s?name=%s&_order=id&_page=%d&_page_size=1",
			stmtBoundTable, url.QueryEscape("$eq."+names[0]), page), http.StatusOK)
		var rows []map[string]any
		require.NoError(t, json.Unmarshal(body, &rows), "body: %s", body)
		if page == 1 {
			require.Len(t, rows, 1, "body: %s", body)
			require.Equal(t, names[0], rows[0]["name"])
		} else {
			require.Empty(t, rows, "body: %s", body)
		}
	}
	requireBounded(t, s, "40 distinct _page values")
}

// TestAnonymousPagesBounded: an anonymous caller (no Authorization header, auth
// disabled as by default) cannot grow the cache by varying _page_size.
func TestAnonymousPagesBounded(t *testing.T) {
	s := newStmtBoundServer(t)

	// 40 distinct _page_size values, no credentials.
	// Expected: every request is 200. Why: each size is a distinct LIMIT text.
	for size := 1; size <= 40; size++ {
		s.get(fmt.Sprintf("%s?_page=1&_page_size=%d", stmtBoundTable, size), http.StatusOK)
	}
	requireBounded(t, s, "40 distinct _page_size values without credentials")
}

// TestWritesStmtBounded: batch inserts of 1..20 rows (a distinct text per row
// count) and deletes stay bounded and answer correctly.
func TestWritesStmtBounded(t *testing.T) {
	s := newStmtBoundServer(t)

	var created []string
	t.Cleanup(func() { s.deleteNames(created) })
	for n := 1; n <= 20; n++ {
		rows := make([]map[string]any, n)
		for i := range rows {
			name := helpers.UniqueName(t, fmt.Sprintf("wb%d_%d", n, i))
			rows[i] = map[string]any{"name": name}
			created = append(created, name)
		}
		// Batch insert of n rows.
		// Expected: 201 Created. Why: n rows give a distinct INSERT text per n.
		status, body := s.do(http.MethodPost, "/batch"+stmtBoundTable, rows, nil)
		require.Equal(t, http.StatusCreated, status, "batch of %d: %s", n, body)
	}
	requireBounded(t, s, "20 batch inserts")

	// Delete every row created, one filter each.
	// Expected: 200 OK. Why: the delete path must release its statements too.
	for _, name := range created {
		status, body := s.do(http.MethodDelete, stmtBoundTable+"?name="+url.QueryEscape("$eq."+name), nil, nil)
		require.Equal(t, http.StatusOK, status, "delete %s: %s", name, body)
	}
	created = nil
	requireBounded(t, s, "deletes")
}

// TestScriptsStmtBounded: a script that renders a parameter into its SQL text
// stays bounded across 20 distinct values.
func TestScriptsStmtBounded(t *testing.T) {
	s := newStmtBoundServer(t)

	// 20 distinct page values rendered into LIMIT/OFFSET by the script.
	// Expected: 200 and a JSON array of at most one row. Why: each value is a distinct text.
	for page := 1; page <= 20; page++ {
		body := s.get(fmt.Sprintf("/_QUERIES/stmtbound/paged?page=%d&size=1", page), http.StatusOK)
		var rows []map[string]any
		require.NoError(t, json.Unmarshal(body, &rows), "body: %s", body)
		require.LessOrEqual(t, len(rows), 1, "body: %s", body)
	}
	requireBounded(t, s, "20 distinct script parameters")
}

// TestMCPStmtBounded: prest.select_table splices an integer LIMIT and OFFSET
// into SQL, so distinct values are distinct texts; 20 of them stay bounded.
func TestMCPStmtBounded(t *testing.T) {
	s := newStmtBoundServer(t)

	for i := 1; i <= 20; i++ {
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      i,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "prest.select_table",
				"arguments": map[string]any{
					"database": stmtBoundDB,
					"schema":   "public",
					"table":    "test",
					"limit":    i,
					"offset":   i,
				},
			},
		}
		// MCP select with a distinct limit and offset.
		// Expected: 200 and a JSON-RPC result without error. Why: distinct integers, distinct text.
		status, body := s.do(http.MethodPost, "/_mcp", payload, nil)
		require.Equal(t, http.StatusOK, status, "body: %s", body)
		var resp struct {
			Result any `json:"result"`
			Error  any `json:"error"`
		}
		require.NoError(t, json.Unmarshal(body, &resp), "body: %s", body)
		require.Nil(t, resp.Error, "body: %s", body)
		require.NotNil(t, resp.Result, "body: %s", body)
	}
	requireBounded(t, s, "20 MCP select calls")
}

// TestCatalogStmtBounded: the table listing route takes paging from the request,
// so distinct _page values must stay bounded as well.
func TestCatalogStmtBounded(t *testing.T) {
	s := newStmtBoundServer(t)

	// 20 distinct _page values on /{database}/{schema}.
	// Expected: 200. Why: catalog queries are cached statements too.
	for page := 1; page <= 20; page++ {
		s.get(fmt.Sprintf("/%s/public?_page=%d&_page_size=1", stmtBoundDB, page), http.StatusOK)
	}
	requireBounded(t, s, "20 distinct catalog _page values")
}

const (
	stmtByteBudget = 32 << 10
	stmtTextMin    = 2560
	stmtTextMax    = 3 << 10
	stmtTextCap    = 4 << 10
)

type stmtBytesProbe struct {
	N       int   `json:"n"`
	Bytes   int64 `json:"bytes"`
	MaxLen  int   `json:"max_len"`
	PlanMem int64 `json:"plan_mem"`
}

// probeBytes reads this session's prepared statement count, SQL bytes, longest
// text and cached plan memory from the server.
func (s *stmtBoundServer) probeBytes() stmtBytesProbe {
	s.t.Helper()
	body := s.get("/_QUERIES/stmtbound/prepared_bytes", http.StatusOK)
	var rows []stmtBytesProbe
	require.NoError(s.t, json.Unmarshal(body, &rows), "body: %s", body)
	require.Len(s.t, rows, 1, "body: %s", body)
	return rows[0]
}

// inList is a GET whose $in filter lists n values, so the generated SQL has n
// placeholders: a distinct text per n, growing with n.
func inList(n int) string {
	vals := make([]string, n)
	for i := range vals {
		vals[i] = fmt.Sprint(i + 1)
	}
	return stmtBoundTable + "?id=" + url.QueryEscape("$in."+strings.Join(vals, ","))
}

// TestStmtBytesBounded: with the count cap out of the way (capacity 1<<20),
// the byte budget alone bounds what the session retains, and plan memory on the
// backend drops with it. Texts are 2.5-3 KiB, under the 4 KiB cacheable limit.
func TestStmtBytesBounded(t *testing.T) {
	s := newStmtBoundServer(t)
	t.Cleanup(postgres.SetStmtCacheCapacityExported(1 << 20))

	// Calibrate: two $in lists of known length give the SQL bytes per value, so
	// the texts below land in 2.5-3 KiB whatever the generated SQL looks like.
	// Expected: 200 each. Why: the length is read back from the server, not guessed.
	restoreBudget := postgres.SetStmtCacheByteBudgetExported(1 << 30)
	t.Cleanup(restoreBudget)
	s.get(inList(100), http.StatusOK)
	l1 := s.probeBytes().MaxLen
	s.get(inList(200), http.StatusOK)
	l2 := s.probeBytes().MaxLen
	require.Greater(t, l2, l1, "a longer list must give a longer text")
	per := float64(l2-l1) / 100
	base := float64(l1) - 100*per
	top := int((float64(stmtTextMax-100) - base) / per)
	first := top - 79
	require.Greater(t, first, 200, "calibration put the first list below the calibration lists")

	// Positive control, budget 1<<30: 80 distinct lists (texts 2.5-3 KiB).
	// Expected: 200 each, probe n >= 40 and bytes >= 40 x 2.5 KiB. Why: shows the
	// probe sees retained text bytes, so the bounded phase proves something.
	for n := first; n < first+40; n++ {
		s.get(inList(n), http.StatusOK)
	}
	control := s.probeBytes()
	t.Logf("control: n=%d bytes=%d max_len=%d plan_mem=%d", control.N, control.Bytes, control.MaxLen, control.PlanMem)
	require.GreaterOrEqual(t, control.N, 40, "control: the probe must see retained statements")
	require.GreaterOrEqual(t, control.Bytes, int64(40*stmtTextMin), "control: the probe must see retained bytes")
	require.GreaterOrEqual(t, control.MaxLen, stmtTextMin, "control: texts must be at least 2.5 KiB")
	require.LessOrEqual(t, control.MaxLen, stmtTextMax, "control: texts must stay at or under 3 KiB so bytes, not count, bind")

	// Bounded, budget 32 KiB: 40 more distinct lists.
	// Expected: 200 each, probe bytes <= 32 KiB, n > 8. Why: n > 8 shows the
	// byte budget is the bound, not the old count of 8; eviction must also never
	// close a statement a request still uses.
	postgres.SetStmtCacheByteBudgetExported(stmtByteBudget)
	for n := first + 40; n < first+80; n++ {
		s.get(inList(n), http.StatusOK)
	}
	bounded := s.probeBytes()
	t.Logf("bounded: n=%d bytes=%d max_len=%d plan_mem=%d", bounded.N, bounded.Bytes, bounded.MaxLen, bounded.PlanMem)
	require.LessOrEqual(t, bounded.MaxLen, stmtTextMax, "every generated text must be 3 KiB or less")
	require.LessOrEqual(t, bounded.Bytes, int64(stmtByteBudget), "server-side SQL bytes exceed the budget")
	require.Greater(t, bounded.N, stmtBoundCapacity, "the byte budget, not the count, must be the bound")
	require.LessOrEqual(t, postgres.StmtCacheBytesExported(), stmtByteBudget, "cached bytes exceed the budget")
	require.Less(t, bounded.PlanMem, control.PlanMem, "backend plan memory must drop under the budget")

	// Uncached: 5 GETs of one 5 KiB text, over the 4 KiB cacheable limit.
	// Expected: 200 each and probe n unchanged. Why: such a text is prepared and
	// closed per use, never retained.
	big := int((float64(5<<10) - base) / per)
	require.Greater(t, int(base+float64(big)*per), stmtTextCap)
	before := s.probeBytes().N
	for i := 0; i < 5; i++ {
		s.get(inList(big), http.StatusOK)
	}
	require.Equal(t, before, s.probeBytes().N, "a text over 4 KiB must not stay prepared")
}

// loadResult is what a concurrent load reports once it has finished.
type loadResult struct {
	statuses []int
	errs     []error
	maxLive  int
}

// runLoad sends one GET per path concurrently on a pool of one connection and,
// while they are in flight, calls midProbe three times (each probe queues on
// the same connection as the load) and samples StmtCacheLiveExported. It
// returns once every response is in.
func (s *stmtBoundServer) runLoad(paths []string, midProbe func()) loadResult {
	s.t.Helper()
	res := loadResult{statuses: make([]int, len(paths)), errs: make([]error, len(paths))}
	var wg sync.WaitGroup
	for i, p := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := s.client.Get(s.url + p)
			if err != nil {
				res.errs[i] = err
				return
			}
			defer resp.Body.Close()
			_, res.errs[i] = io.Copy(io.Discard, resp.Body)
			res.statuses[i] = resp.StatusCode
		}()
	}

	stop := make(chan struct{})
	sampled := make(chan int, 1)
	go func() {
		peak := 0
		for {
			if live := postgres.StmtCacheLiveExported(); live > peak {
				peak = live
			}
			select {
			case <-stop:
				sampled <- peak
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	for i := 0; i < 3; i++ {
		midProbe()
	}
	wg.Wait()
	close(stop)
	res.maxLive = <-sampled
	return res
}

func (r loadResult) requireAllOK(t *testing.T, what string) {
	t.Helper()
	for i := range r.statuses {
		require.NoError(t, r.errs[i], "%s: request %d", what, i)
		require.Equal(t, http.StatusOK, r.statuses[i], "%s: request %d", what, i)
	}
}

// TestWaitingRequestsBounded: many requests waiting on a pool of one connection
// must not each hold a prepared statement on the server. The probe queues on the
// same connection, so each answer shows the session while the load is in flight.
func TestWaitingRequestsBounded(t *testing.T) {
	const requests = 200
	client := &http.Client{Timeout: 30 * time.Second}
	pages := make([]string, requests)
	for i := range pages {
		pages[i] = fmt.Sprintf("%s?_page=%d&_page_size=1", stmtBoundTable, i+1)
	}

	// Cache off: 200 concurrent GETs with distinct _page values.
	// Expected: every mid-load probe sees n <= 1 (only the probe's own statement)
	// and all responses are 200. Why: a request that waits for the connection
	// must not have prepared a statement it cannot yet run.
	off := newStmtBoundServerCache(t, false)
	off.client = client
	res := off.runLoad(pages, func() {
		require.LessOrEqual(t, off.probe(), 1, "cache off: waiting requests hold statements on the server")
	})
	res.requireAllOK(t, "cache off")

	// Cache on at capacity 8: the same 200 concurrent distinct pages.
	// Expected: every mid-load probe sees n <= 9 (8 cached plus the statement of
	// the request running on the held connection), the live count never exceeds
	// 8, and all responses are 200. Why: waiting requests must not enlarge the
	// cache or the server.
	on := newStmtBoundServer(t)
	on.client = client
	res = on.runLoad(pages, func() {
		require.LessOrEqual(t, on.probe(), stmtBoundCapacity+1, "cache on: waiting requests hold statements on the server")
	})
	res.requireAllOK(t, "cache on")
	require.LessOrEqual(t, res.maxLive, stmtBoundCapacity, "live statements exceeded the capacity during the load")

	// Long text: 100 concurrent GETs whose _select makes a text over 4 KiB.
	// Expected: every mid-load probe sees n <= 1 + the cached count before the
	// load, and all responses are 200. Why: such texts are never cached, so
	// they may only ever occupy the running request's statement.
	cols := strings.TrimSuffix(strings.Repeat("name,", 800), ",")
	long := make([]string, 100)
	for i := range long {
		long[i] = fmt.Sprintf("%s?_select=%s&_page=%d&_page_size=1", stmtBoundTable, cols, i+1)
	}
	cached := on.probe()
	res = on.runLoad(long, func() {
		require.LessOrEqual(t, on.probe(), cached+1, "long texts: waiting requests hold statements on the server")
	})
	res.requireAllOK(t, "long text")
}

// TestStmtCacheIdleRelease: once traffic stops, the cache empties on its own and
// the server drops its copies, so an idle process retains nothing.
func TestStmtCacheIdleRelease(t *testing.T) {
	s := newStmtBoundServer(t)
	t.Cleanup(postgres.SetStmtCacheIdleTTLExported(500*time.Millisecond, 100*time.Millisecond))

	// Load: 20 distinct _page GETs at capacity 8.
	// Expected: every request is 200, the cache holds statements and the server
	// holds more than the probe's own. Why: there must be something to release.
	for page := 1; page <= 20; page++ {
		s.get(fmt.Sprintf("%s?_page=%d&_page_size=1", stmtBoundTable, page), http.StatusOK)
	}
	require.Positive(t, postgres.StmtCacheLiveExported(), "the load must leave cached statements")
	require.Greater(t, s.probe(), 1, "the load must leave statements prepared on the server")

	// Release: no traffic for longer than the 500 ms idle TTL.
	// Expected: the live count returns to 0 within 5 s. Why: the sweeper closes
	// idle entries; no request touches the cache while this waits.
	require.Eventually(t, func() bool { return postgres.StmtCacheLiveExported() == 0 },
		5*time.Second, 100*time.Millisecond, "idle statements were never released")

	// Probe the server after the release.
	// Expected: n <= 1. Why: the server's copies are closed with the entries; the
	// probe's own statement may or may not have expired, and the bound holds either way.
	require.LessOrEqual(t, s.probe(), 1, "the server still holds released statements")
}
