package middlewares

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type cloudClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *cloudClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *cloudClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newCloudClock() *cloudClock {
	return &cloudClock{t: time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)}
}

type cloudServer struct {
	srv  *httptest.Server
	hits map[string]*atomic.Int32
	src  guardCloudSources
}

func (s *cloudServer) count(path string) int { return int(s.hits[path].Load()) }

func newCloudServer(t *testing.T, routes map[string]http.HandlerFunc) *cloudServer {
	t.Helper()
	cs := &cloudServer{hits: map[string]*atomic.Int32{}}
	mux := http.NewServeMux()
	for path, h := range routes {
		ctr := &atomic.Int32{}
		cs.hits[path] = ctr
		h := h
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			ctr.Add(1)
			h(w, r)
		})
	}
	cs.srv = httptest.NewServer(mux)
	t.Cleanup(cs.srv.Close)
	cs.src = guardCloudSources{
		aws:                 cs.srv.URL + "/aws",
		gcp:                 cs.srv.URL + "/gcp",
		azurePage:           cs.srv.URL + "/azure-page",
		digitalOcean:        cs.srv.URL + "/do",
		linode:              cs.srv.URL + "/linode",
		vultr:               cs.srv.URL + "/vultr",
		azureDownloadHost:   strings.TrimPrefix(cs.srv.URL, "http://"),
		azureDownloadScheme: "http",
	}
	return cs
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(s)) }
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func mustBlocker(t *testing.T, sel []string, src guardCloudSources, clock *cloudClock) *guardCloudBlocker {
	t.Helper()
	b, err := newGuardCloudBlocker(sel, src, nil, clock.now)
	if err != nil {
		t.Fatalf("newGuardCloudBlocker: %v", err)
	}
	if b == nil {
		t.Fatal("expected a blocker")
	}
	return b
}

func ip(s string) netip.Addr { return netip.MustParseAddr(s) }

func pfx(s string) netip.Prefix { return netip.MustParsePrefix(s) }

const (
	awsJSON = `{"prefixes":[
		{"ip_prefix":"3.0.0.0/15","service":"AMAZON","region":"us-east-1"},
		{"ip_prefix":"3.2.0.0/24","service":"EC2","region":"us-east-1"},
		{"ip_prefix":"13.0.0.0/16","service":"AMAZON","region":"eu-west-1"},
		{"ip_prefix":"not-a-prefix","service":"AMAZON","region":"x"}]}`
	gcpJSON = `{"prefixes":[
		{"ipv4Prefix":"34.80.0.0/15","scope":"asia-east1"},
		{"ipv6Prefix":"2600:1900::/35","scope":"us-central1"},
		{"scope":"empty"}]}`
	csvBody = "# comment\n\n198.51.100.0/24,US,US-NY,New York,\n2001:db8::/32,US\nbogus,line\n"
	vultrJS = `{"subnets":[{"ip_prefix":"203.0.113.0/24"},{"ip_prefix":""},{"ip_prefix":"junk"}]}`
)

func azureDoc(prefixes ...string) string {
	q := make([]string, len(prefixes))
	for i, p := range prefixes {
		q[i] = `"` + p + `"`
	}
	return `{"values":[{"name":"Other","properties":{"addressPrefixes":["9.9.9.0/24"]}},` +
		`{"name":"AzureCloud","properties":{"addressPrefixes":[` + strings.Join(q, ",") + `]}}]}`
}

func TestGuardCloudSelectors(t *testing.T) {
	t.Parallel()
	clock := newCloudClock()
	valid := []struct {
		name string
		sel  []string
	}{
		{"canonical", []string{"AWS", "GCP", "Azure", "DigitalOcean", "Linode", "Vultr"}},
		{"case-insensitive", []string{"aws", "gcp", "AZURE", "digitalocean", "LINODE", "vultr"}},
		{"carve-out", []string{"AWS:!us-east-1", "gcp:!us-central1"}},
		{"duplicates", []string{"AWS", "aws", "AWS:!eu-west-1"}},
		{"padded", []string{"  AWS  "}},
	}
	for _, tc := range valid {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, err := newGuardCloudBlocker(tc.sel, guardCloudDefaultSources, nil, clock.now)
			if err != nil || b == nil {
				t.Fatalf("got %v, %v", b, err)
			}
		})
	}
	for _, empty := range [][]string{nil, {}} {
		b, err := newGuardCloudBlocker(empty, guardCloudDefaultSources, nil, clock.now)
		if b != nil || err != nil {
			t.Fatalf("empty selectors: got %v, %v", b, err)
		}
	}
	invalid := []string{"", "  ", "Oracle", "AWS:", "AWS:us-east-1", "AWS:!", "AWS:! ", ":!us-east-1", "AWS:!a:!b"}
	for _, sel := range invalid {
		sel := sel
		t.Run("invalid "+sel, func(t *testing.T) {
			t.Parallel()
			b, err := newGuardCloudBlocker([]string{"AWS", sel}, guardCloudDefaultSources, nil, clock.now)
			if sel == "AWS:!a:!b" {
				if err != nil || b == nil {
					t.Fatalf("region containing separator is accepted verbatim, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("%q", sel)) || !strings.Contains(err.Error(), "DigitalOcean") {
				t.Fatalf("error should name selector and valid providers: %v", err)
			}
		})
	}
}

func TestGuardCloudNoNetworkAtConstruction(t *testing.T) {
	t.Parallel()
	cs := newCloudServer(t, map[string]http.HandlerFunc{"/aws": body(awsJSON)})
	clock := newCloudClock()
	_ = mustBlocker(t, []string{"AWS"}, cs.src, clock)
	if cs.count("/aws") != 0 {
		t.Fatal("constructor must not fetch")
	}
}

func TestGuardCloudFetchers(t *testing.T) {
	t.Parallel()
	page := func(cs func() string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `<a href="%s/dl/ServiceTags_Public_20250601.json">x</a>`, cs())
		}
	}
	tests := []struct {
		provider string
		in, out  string
		wantIn   string
	}{
		{"AWS", "3.1.2.3", "3.2.0.5", ""},
		{"GCP", "34.81.1.1", "35.1.1.1", ""},
		{"Azure", "20.1.2.3", "9.9.9.9", ""},
		{"DigitalOcean", "198.51.100.7", "198.51.101.7", ""},
		{"Linode", "2001:db8::1", "2001:dead::1", ""},
		{"Vultr", "203.0.113.9", "203.0.114.9", ""},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.provider, func(t *testing.T) {
			t.Parallel()
			var base string
			routes := map[string]http.HandlerFunc{
				"/aws":                                 body(awsJSON),
				"/gcp":                                 body(gcpJSON),
				"/azure-page":                          page(func() string { return base }),
				"/dl/ServiceTags_Public_20250601.json": body(azureDoc("20.0.0.0/8")),
				"/do":                                  body(csvBody),
				"/linode":                              body(csvBody),
				"/vultr":                               body(vultrJS),
			}
			cs := newCloudServer(t, routes)
			base = cs.srv.URL
			clock := newCloudClock()
			b := mustBlocker(t, []string{tc.provider}, cs.src, clock)
			if _, ok := b.blocked(ip(tc.in)); ok {
				t.Fatal("must answer false before the first load")
			}
			b.wait()
			got, ok := b.blocked(ip(tc.in))
			if !ok || got != tc.provider {
				t.Fatalf("blocked(%s) = %q, %v", tc.in, got, ok)
			}
			if _, ok := b.blocked(ip(tc.out)); ok {
				t.Fatalf("%s must not be blocked", tc.out)
			}
		})
	}
}

func TestGuardCloudAWSOnlyAmazonService(t *testing.T) {
	t.Parallel()
	cs := newCloudServer(t, map[string]http.HandlerFunc{"/aws": body(awsJSON)})
	b := mustBlocker(t, []string{"AWS"}, cs.src, newCloudClock())
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if _, ok := b.blocked(ip("3.2.0.5")); ok {
		t.Fatal("EC2-only prefix must be ignored")
	}
}

func TestGuardCloudMalformedAndFailures(t *testing.T) {
	t.Parallel()
	cases := map[string]map[string]http.HandlerFunc{
		"AWS":          {"/aws": body("{not json")},
		"GCP":          {"/gcp": body("[]")},
		"Vultr":        {"/vultr": body("<html>")},
		"DigitalOcean": {"/do": body("# only comments\n")},
		"Linode":       {"/linode": status(500)},
		"AWS empty":    {"/aws": body(`{"prefixes":[]}`)},
		"Azure no page url": {
			"/azure-page": body("<html>nothing here</html>"),
		},
		"Azure page 404": {"/azure-page": status(404)},
	}
	for name, routes := range cases {
		name, routes := name, routes
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cs := newCloudServer(t, routes)
			provider := strings.Fields(name)[0]
			b := mustBlocker(t, []string{provider}, cs.src, newCloudClock())
			b.blocked(ip("1.1.1.1"))
			b.wait()
			if _, ok := b.blocked(ip("198.51.100.7")); ok {
				t.Fatal("failed load must not block")
			}
		})
	}
}

func TestGuardCloudAzureDiscovery(t *testing.T) {
	t.Parallel()
	type tc struct {
		name   string
		page   func(base string) string
		routes map[string]http.HandlerFunc
		want   bool
	}
	good := body(azureDoc("20.0.0.0/8"))
	bad := status(404)
	tests := []tc{
		{
			name: "newest date wins",
			page: func(b string) string {
				return `<a href="` + b + `/dl/ServiceTags_Public_20250101.json">a</a>` +
					`<a href="` + b + `/dl/ServiceTags_Public_20250610.json">b</a>` +
					`<a href="` + b + `/dl/ServiceTags_Public_20250301.json">c</a>`
			},
			routes: map[string]http.HandlerFunc{
				"/dl/ServiceTags_Public_20250101.json": bad,
				"/dl/ServiceTags_Public_20250610.json": good,
				"/dl/ServiceTags_Public_20250301.json": bad,
			},
			want: true,
		},
		{
			name: "future date ignored",
			page: func(b string) string {
				return `<a href="` + b + `/dl/ServiceTags_Public_20250601.json">a</a>` +
					`<a href="` + b + `/dl/ServiceTags_Public_20991231.json">b</a>`
			},
			routes: map[string]http.HandlerFunc{
				"/dl/ServiceTags_Public_20250601.json": good,
				"/dl/ServiceTags_Public_20991231.json": bad,
			},
			want: true,
		},
		{
			name: "html escaped url and query",
			page: func(b string) string {
				return `<a href="` + b + `/dl/ServiceTags_Public_20250601.json?x=1&amp;y=2">a</a>`
			},
			routes: map[string]http.HandlerFunc{"/dl/ServiceTags_Public_20250601.json": good},
			want:   true,
		},
		{
			name: "dated beats undated",
			page: func(b string) string {
				return `<a href="` + b + `/dl/ServiceTags_latest.json">a</a>` +
					`<a href="` + b + `/dl/ServiceTags_Public_20250601.json">b</a>`
			},
			routes: map[string]http.HandlerFunc{
				"/dl/ServiceTags_latest.json":          bad,
				"/dl/ServiceTags_Public_20250601.json": good,
			},
			want: true,
		},
		{
			name: "undated used when alone",
			page: func(b string) string { return `<a href="` + b + `/dl/ServiceTags_latest.json">a</a>` },
			routes: map[string]http.HandlerFunc{
				"/dl/ServiceTags_latest.json": good,
			},
			want: true,
		},
		{
			name: "untrusted host ignored",
			page: func(string) string {
				return `<a href="http://evil.example.com/dl/ServiceTags_Public_20250610.json">a</a>` +
					`<a href="https://127.0.0.1:1/dl/ServiceTags_Public_20250611.json">b</a>`
			},
			routes: map[string]http.HandlerFunc{},
			want:   false,
		},
		{
			name: "redirect refused",
			page: func(b string) string { return `<a href="` + b + `/dl/ServiceTags_Public_20250601.json">a</a>` },
			routes: map[string]http.HandlerFunc{
				"/dl/ServiceTags_Public_20250601.json": func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "/elsewhere", http.StatusFound)
				},
				"/elsewhere": good,
			},
			want: false,
		},
		{
			name: "missing AzureCloud tag",
			page: func(b string) string { return `<a href="` + b + `/dl/ServiceTags_Public_20250601.json">a</a>` },
			routes: map[string]http.HandlerFunc{
				"/dl/ServiceTags_Public_20250601.json": body(`{"values":[{"name":"Other","properties":{"addressPrefixes":["20.0.0.0/8"]}}]}`),
			},
			want: false,
		},
		{
			name: "download is not json",
			page: func(b string) string { return `<a href="` + b + `/dl/ServiceTags_Public_20250601.json">a</a>` },
			routes: map[string]http.HandlerFunc{
				"/dl/ServiceTags_Public_20250601.json": body("nope"),
			},
			want: false,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var base string
			routes := map[string]http.HandlerFunc{
				"/azure-page": func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("User-Agent") == "" {
						http.Error(w, "no ua", http.StatusForbidden)
						return
					}
					_, _ = w.Write([]byte(tt.page(base)))
				},
			}
			for p, h := range tt.routes {
				routes[p] = h
			}
			cs := newCloudServer(t, routes)
			base = cs.srv.URL
			b := mustBlocker(t, []string{"Azure"}, cs.src, newCloudClock())
			b.blocked(ip("20.1.1.1"))
			b.wait()
			_, ok := b.blocked(ip("20.1.1.1"))
			if ok != tt.want {
				t.Fatalf("blocked = %v, want %v", ok, tt.want)
			}
			if _, ok := b.blocked(ip("9.9.9.9")); ok {
				t.Fatal("only the AzureCloud tag may be used")
			}
		})
	}
}

func TestGuardCloudCarveOuts(t *testing.T) {
	t.Parallel()
	clock := newCloudClock()
	b := mustBlocker(t, []string{"aws:!us-east-1", "AWS:!eu-west-1", "GCP", "Vultr"}, guardCloudSources{}, clock)
	b.install("AWS", map[netip.Prefix]string{
		pfx("3.0.0.0/16"): "us-east-1",
		pfx("4.0.0.0/16"): "eu-west-1",
		pfx("5.0.0.0/16"): "ap-south-1",
		pfx("6.0.0.0/16"): "",
		pfx("2a05::/32"):  "us-east-1",
	})
	b.install("GCP", map[netip.Prefix]string{pfx("34.0.0.0/16"): "us-east-1"})
	b.install("Vultr", map[netip.Prefix]string{pfx("203.0.113.0/24"): ""})
	cases := []struct {
		addr string
		want string
	}{
		{"3.0.1.1", ""},
		{"4.0.1.1", ""},
		{"2a05::1", ""},
		{"5.0.1.1", "AWS"},
		{"6.0.1.1", "AWS"},
		{"34.0.1.1", "GCP"},
		{"203.0.113.1", "Vultr"},
		{"8.8.8.8", ""},
	}
	for _, c := range cases {
		got, ok := b.blocked(ip(c.addr))
		if got != c.want || ok != (c.want != "") {
			t.Errorf("blocked(%s) = %q, %v; want %q", c.addr, got, ok, c.want)
		}
	}
}

func TestGuardCloudAddressForms(t *testing.T) {
	t.Parallel()
	b := mustBlocker(t, []string{"AWS"}, guardCloudSources{}, newCloudClock())
	b.install("AWS", map[netip.Prefix]string{pfx("3.0.0.0/16"): "", pfx("2a05:d000::/25"): ""})
	for _, a := range []string{"3.0.0.1", "::ffff:3.0.0.1", "2a05:d000::1", "fe80::1%eth0"} {
		_, ok := b.blocked(ip(a))
		want := a != "fe80::1%eth0"
		if ok != want {
			t.Errorf("blocked(%s) = %v, want %v", a, ok, want)
		}
	}
	if _, ok := b.blocked(netip.Addr{}); ok {
		t.Error("invalid addr must not match")
	}
	var nilBlocker *guardCloudBlocker
	if _, ok := nilBlocker.blocked(ip("3.0.0.1")); ok {
		t.Error("nil blocker must not match")
	}
	nilBlocker.wait()
}

func TestGuardCloudInstallMasksPrefixes(t *testing.T) {
	t.Parallel()
	b := mustBlocker(t, []string{"AWS"}, guardCloudSources{}, newCloudClock())
	b.install("AWS", map[netip.Prefix]string{pfx("3.0.0.7/16"): ""})
	if _, ok := b.blocked(ip("3.0.9.9")); !ok {
		t.Fatal("unmasked prefix should still match its network")
	}
}

func TestGuardCloudRefreshSchedule(t *testing.T) {
	t.Parallel()
	cs := newCloudServer(t, map[string]http.HandlerFunc{"/aws": body(awsJSON)})
	clock := newCloudClock()
	b := mustBlocker(t, []string{"AWS"}, cs.src, clock)

	b.blocked(ip("1.1.1.1"))
	b.wait()
	if cs.count("/aws") != 1 {
		t.Fatalf("first refresh: %d requests", cs.count("/aws"))
	}
	clock.advance(59 * time.Minute)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if cs.count("/aws") != 1 {
		t.Fatalf("refresh must not run before an hour: %d", cs.count("/aws"))
	}
	clock.advance(2 * time.Minute)
	if _, ok := b.blocked(ip("3.1.1.1")); !ok {
		t.Fatal("stale ranges must still answer while the refresh runs")
	}
	b.wait()
	if cs.count("/aws") != 2 {
		t.Fatalf("refresh after an hour: %d", cs.count("/aws"))
	}
}

func TestGuardCloudFailureRetriesAfterOneMinuteAndKeepsRanges(t *testing.T) {
	t.Parallel()
	var failing atomic.Bool
	cs := newCloudServer(t, map[string]http.HandlerFunc{
		"/aws": func(w http.ResponseWriter, r *http.Request) {
			if failing.Load() {
				http.Error(w, "boom body that must not be logged", http.StatusInternalServerError)
				return
			}
			body(awsJSON)(w, r)
		},
	})
	clock := newCloudClock()
	b := mustBlocker(t, []string{"AWS"}, cs.src, clock)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if _, ok := b.blocked(ip("3.1.1.1")); !ok {
		t.Fatal("initial load failed")
	}

	failing.Store(true)
	clock.advance(61 * time.Minute)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if cs.count("/aws") != 2 {
		t.Fatalf("requests = %d", cs.count("/aws"))
	}
	if _, ok := b.blocked(ip("3.1.1.1")); !ok {
		t.Fatal("failed refresh must keep previous ranges")
	}
	b.wait()

	clock.advance(30 * time.Second)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if cs.count("/aws") != 2 {
		t.Fatalf("retry before one minute: %d", cs.count("/aws"))
	}
	clock.advance(31 * time.Second)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if cs.count("/aws") != 3 {
		t.Fatalf("retry after one minute: %d", cs.count("/aws"))
	}

	failing.Store(false)
	clock.advance(61 * time.Second)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if cs.count("/aws") != 4 {
		t.Fatalf("recovery request: %d", cs.count("/aws"))
	}
	clock.advance(30 * time.Minute)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if cs.count("/aws") != 4 {
		t.Fatalf("success must wait an hour: %d", cs.count("/aws"))
	}
}

func TestGuardCloudEmptyResultKeepsRanges(t *testing.T) {
	t.Parallel()
	var empty atomic.Bool
	cs := newCloudServer(t, map[string]http.HandlerFunc{
		"/vultr": func(w http.ResponseWriter, r *http.Request) {
			if empty.Load() {
				_, _ = w.Write([]byte(`{"subnets":[]}`))
				return
			}
			body(vultrJS)(w, r)
		},
	})
	clock := newCloudClock()
	b := mustBlocker(t, []string{"Vultr"}, cs.src, clock)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	empty.Store(true)
	clock.advance(2 * time.Hour)
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if _, ok := b.blocked(ip("203.0.113.9")); !ok {
		t.Fatal("empty refresh must keep previous ranges")
	}
	b.wait()
}

func TestGuardCloudSingleFlight(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	hold := func(payload string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			<-release
			body(payload)(w, r)
		}
	}
	cs := newCloudServer(t, map[string]http.HandlerFunc{"/aws": hold(awsJSON), "/gcp": hold(gcpJSON)})
	b := mustBlocker(t, []string{"AWS", "GCP"}, cs.src, newCloudClock())

	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.blocked(ip("1.1.1.1"))
		}()
	}
	wg.Wait()
	<-started
	close(release)
	b.wait()
	if cs.count("/aws") != 1 || cs.count("/gcp") != 1 {
		t.Fatalf("aws=%d gcp=%d, want 1 each", cs.count("/aws"), cs.count("/gcp"))
	}
	if _, ok := b.blocked(ip("34.81.1.1")); !ok {
		t.Fatal("GCP ranges missing after refresh")
	}
}

func TestGuardCloudConcurrentReadersAndInstall(t *testing.T) {
	t.Parallel()
	b := mustBlocker(t, []string{"AWS", "GCP"}, guardCloudSources{}, newCloudClock())
	b.install("AWS", map[netip.Prefix]string{pfx("3.0.0.0/16"): ""})
	b.install("GCP", map[netip.Prefix]string{pfx("34.0.0.0/16"): ""})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				b.blocked(ip("3.0.0.1"))
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				b.install("AWS", map[netip.Prefix]string{pfx("3.0.0.0/16"): ""})
			}
		}()
	}
	wg.Wait()
}

func TestGuardCloudBodyLimit(t *testing.T) {
	t.Parallel()
	cs := newCloudServer(t, map[string]http.HandlerFunc{
		"/linode": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			line := strings.Repeat("#", 1023) + "\n"
			for i := 0; i < guardCloudMaxBody/1024+8; i++ {
				_, _ = w.Write([]byte(line))
			}
			_, _ = w.Write([]byte("198.51.100.0/24\n"))
		},
	})
	b := mustBlocker(t, []string{"Linode"}, cs.src, newCloudClock())
	b.blocked(ip("1.1.1.1"))
	b.wait()
	if _, ok := b.blocked(ip("198.51.100.7")); ok {
		t.Fatal("bytes past the body cap must be ignored")
	}
}

func TestGuardCloudDefaultSources(t *testing.T) {
	t.Parallel()
	s := guardCloudDefaultSources
	for _, u := range []string{s.aws, s.gcp, s.azurePage, s.digitalOcean, s.linode, s.vultr} {
		if !strings.HasPrefix(u, "https://") {
			t.Errorf("source %q must be https", u)
		}
	}
	if s.azureDownloadHost != "download.microsoft.com" || s.azureDownloadScheme != "https" {
		t.Errorf("azure trust settings: %q %q", s.azureDownloadHost, s.azureDownloadScheme)
	}
}
