package middlewares

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	guardCloudRefreshOK      = time.Hour
	guardCloudRefreshFail    = time.Minute
	guardCloudRequestTimeout = 10 * time.Second
	guardCloudAzureTimeout   = 30 * time.Second
	guardCloudMaxBody        = 32 << 20
	guardCloudAzureTag       = "AzureCloud"
	guardCloudAzureAgent     = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"
)

var guardCloudProviderNames = []string{"AWS", "GCP", "Azure", "DigitalOcean", "Linode", "Vultr"}

type guardCloudSources struct {
	aws, gcp, azurePage, digitalOcean, linode, vultr string
	azureDownloadHost                                string
	azureDownloadScheme                              string
}

var guardCloudDefaultSources = guardCloudSources{
	aws:                 "https://ip-ranges.amazonaws.com/ip-ranges.json",
	gcp:                 "https://www.gstatic.com/ipranges/cloud.json",
	azurePage:           "https://www.microsoft.com/en-us/download/details.aspx?id=56519",
	digitalOcean:        "https://www.digitalocean.com/geo/google.csv",
	linode:              "https://geoip.linode.com/",
	vultr:               "https://geofeed.constant.com/?json",
	azureDownloadHost:   "download.microsoft.com",
	azureDownloadScheme: "https",
}

var (
	guardCloudAzureURLPattern  = regexp.MustCompile(`https?://[^"'\s<>]*ServiceTags[^"'\s<>]*\.json(?:\?[^"'\s<>]*)?`)
	guardCloudAzureDatePattern = regexp.MustCompile(`ServiceTags_Public_(\d{8})`)
)

type guardCloudRange struct {
	prefix netip.Prefix
	region string
}

type guardCloudBlocker struct {
	sources    guardCloudSources
	client     *http.Client
	noRedirect *http.Client
	now        func() time.Time
	order      []string
	carve      map[string]map[string]bool

	wg sync.WaitGroup

	mu       sync.RWMutex
	ranges   map[string][]guardCloudRange
	next     map[string]time.Time
	inflight bool
}

func newGuardCloudBlocker(selectors []string, sources guardCloudSources, client *http.Client, now func() time.Time) (*guardCloudBlocker, error) {
	if len(selectors) == 0 {
		return nil, nil
	}
	if client == nil {
		client = &http.Client{}
	}
	if now == nil {
		now = time.Now
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	b := &guardCloudBlocker{
		sources:    sources,
		client:     client,
		noRedirect: &noRedirect,
		now:        now,
		carve:      map[string]map[string]bool{},
		ranges:     map[string][]guardCloudRange{},
		next:       map[string]time.Time{},
	}
	seen := map[string]bool{}
	for _, sel := range selectors {
		name, region, hasRegion := strings.Cut(strings.TrimSpace(sel), ":!")
		provider := guardCloudCanonical(strings.TrimSpace(name))
		region = strings.TrimSpace(region)
		if provider == "" || (hasRegion && region == "") {
			return nil, fmt.Errorf("invalid cloud provider selector %q: expected <Provider> or <Provider>:!<region> with Provider one of %s",
				sel, strings.Join(guardCloudProviderNames, ", "))
		}
		if !seen[provider] {
			seen[provider] = true
			b.order = append(b.order, provider)
		}
		if hasRegion {
			if b.carve[provider] == nil {
				b.carve[provider] = map[string]bool{}
			}
			b.carve[provider][region] = true
		}
	}
	return b, nil
}

func guardCloudCanonical(name string) string {
	for _, p := range guardCloudProviderNames {
		if strings.EqualFold(p, name) {
			return p
		}
	}
	return ""
}

func (b *guardCloudBlocker) blocked(addr netip.Addr) (string, bool) {
	if b == nil || !addr.IsValid() {
		return "", false
	}
	addr = addr.Unmap().WithZone("")
	now := b.now()
	var found string
	due := false
	b.mu.RLock()
	for _, p := range b.order {
		if !now.Before(b.next[p]) {
			due = true
		}
		if found != "" {
			continue
		}
		carve := b.carve[p]
		for _, r := range b.ranges[p] {
			if r.prefix.Contains(addr) && !carve[r.region] {
				found = p
				break
			}
		}
	}
	b.mu.RUnlock()
	if due {
		b.schedule()
	}
	return found, found != ""
}

func (b *guardCloudBlocker) schedule() {
	b.mu.Lock()
	if b.inflight {
		b.mu.Unlock()
		return
	}
	b.inflight = true
	b.wg.Add(1)
	b.mu.Unlock()
	go b.refreshDue()
}

func (b *guardCloudBlocker) wait() {
	if b != nil {
		b.wg.Wait()
	}
}

func (b *guardCloudBlocker) refreshDue() {
	defer func() {
		b.mu.Lock()
		b.inflight = false
		b.mu.Unlock()
		b.wg.Done()
	}()
	for _, p := range b.order {
		b.mu.RLock()
		due := !b.now().Before(b.next[p])
		b.mu.RUnlock()
		if !due {
			continue
		}
		ranges, err := b.fetch(p)
		if err == nil && len(ranges) == 0 {
			err = errors.New("no ranges returned")
		}
		if err != nil {
			slog.Error("cloud provider range refresh failed", "provider", p, "err", err)
			b.mu.Lock()
			b.next[p] = b.now().Add(guardCloudRefreshFail)
			b.mu.Unlock()
			continue
		}
		b.install(p, ranges)
	}
}

func (b *guardCloudBlocker) install(provider string, ranges map[netip.Prefix]string) {
	list := make([]guardCloudRange, 0, len(ranges))
	for p, region := range ranges {
		list = append(list, guardCloudRange{prefix: p.Masked(), region: region})
	}
	b.mu.Lock()
	b.ranges[provider] = list
	b.next[provider] = b.now().Add(guardCloudRefreshOK)
	b.mu.Unlock()
}

func (b *guardCloudBlocker) fetch(provider string) (map[netip.Prefix]string, error) {
	ctx := context.Background()
	switch provider {
	case "AWS":
		return b.fetchAWS(ctx)
	case "GCP":
		return b.fetchGCP(ctx)
	case "Azure":
		return b.fetchAzure(ctx)
	case "DigitalOcean":
		return b.fetchCSV(ctx, b.sources.digitalOcean)
	case "Linode":
		return b.fetchCSV(ctx, b.sources.linode)
	case "Vultr":
		return b.fetchVultr(ctx)
	}
	return nil, fmt.Errorf("unknown provider %q", provider)
}

func (b *guardCloudBlocker) get(ctx context.Context, client *http.Client, rawURL, agent string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, guardCloudRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if agent != "" {
		req.Header.Set("User-Agent", agent)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("GET %s: unexpected status %d", rawURL, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, guardCloudMaxBody))
}

func guardCloudAdd(out map[netip.Prefix]string, raw, region string) {
	p, err := netip.ParsePrefix(strings.TrimSpace(raw))
	if err != nil {
		return
	}
	out[p.Masked()] = region
}

func (b *guardCloudBlocker) getJSON(ctx context.Context, rawURL string, v any) error {
	data, err := b.get(ctx, b.client, rawURL, "")
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func (b *guardCloudBlocker) fetchAWS(ctx context.Context) (map[netip.Prefix]string, error) {
	var doc struct {
		Prefixes []struct {
			IPPrefix string `json:"ip_prefix"`
			Service  string `json:"service"`
			Region   string `json:"region"`
		} `json:"prefixes"`
	}
	if err := b.getJSON(ctx, b.sources.aws, &doc); err != nil {
		return nil, err
	}
	out := map[netip.Prefix]string{}
	for _, e := range doc.Prefixes {
		if e.Service == "AMAZON" {
			guardCloudAdd(out, e.IPPrefix, e.Region)
		}
	}
	return out, nil
}

func (b *guardCloudBlocker) fetchGCP(ctx context.Context) (map[netip.Prefix]string, error) {
	var doc struct {
		Prefixes []struct {
			IPv4  string `json:"ipv4Prefix"`
			IPv6  string `json:"ipv6Prefix"`
			Scope string `json:"scope"`
		} `json:"prefixes"`
	}
	if err := b.getJSON(ctx, b.sources.gcp, &doc); err != nil {
		return nil, err
	}
	out := map[netip.Prefix]string{}
	for _, e := range doc.Prefixes {
		raw := e.IPv4
		if raw == "" {
			raw = e.IPv6
		}
		guardCloudAdd(out, raw, e.Scope)
	}
	return out, nil
}

func (b *guardCloudBlocker) fetchVultr(ctx context.Context) (map[netip.Prefix]string, error) {
	var doc struct {
		Subnets []struct {
			IPPrefix string `json:"ip_prefix"`
		} `json:"subnets"`
	}
	if err := b.getJSON(ctx, b.sources.vultr, &doc); err != nil {
		return nil, err
	}
	out := map[netip.Prefix]string{}
	for _, e := range doc.Subnets {
		guardCloudAdd(out, e.IPPrefix, "")
	}
	return out, nil
}

func (b *guardCloudBlocker) fetchCSV(ctx context.Context, rawURL string) (map[netip.Prefix]string, error) {
	data, err := b.get(ctx, b.client, rawURL, "")
	if err != nil {
		return nil, err
	}
	out := map[netip.Prefix]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		first, _, _ := strings.Cut(line, ",")
		guardCloudAdd(out, first, "")
	}
	return out, nil
}

func (b *guardCloudBlocker) fetchAzure(ctx context.Context) (map[netip.Prefix]string, error) {
	ctx, cancel := context.WithTimeout(ctx, guardCloudAzureTimeout)
	defer cancel()
	page, err := b.get(ctx, b.client, b.sources.azurePage, guardCloudAzureAgent)
	if err != nil {
		return nil, err
	}
	target := b.azureDownloadURL(string(page))
	if target == "" {
		return nil, errors.New("no trusted Azure ServiceTags download URL found")
	}
	data, err := b.get(ctx, b.noRedirect, target, guardCloudAzureAgent)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Values []struct {
			Name       string `json:"name"`
			Properties struct {
				AddressPrefixes []string `json:"addressPrefixes"`
			} `json:"properties"`
		} `json:"values"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	for _, v := range doc.Values {
		if v.Name != guardCloudAzureTag {
			continue
		}
		out := map[netip.Prefix]string{}
		for _, raw := range v.Properties.AddressPrefixes {
			guardCloudAdd(out, raw, "")
		}
		return out, nil
	}
	return nil, fmt.Errorf("azure ServiceTags has no %s tag", guardCloudAzureTag)
}

func (b *guardCloudBlocker) azureDownloadURL(page string) string {
	today := b.now().UTC().Truncate(24 * time.Hour)
	var best string
	var bestDate time.Time
	for _, cand := range guardCloudAzureURLPattern.FindAllString(html.UnescapeString(page), -1) {
		u, err := url.Parse(cand)
		if err != nil || u.Scheme != b.sources.azureDownloadScheme || u.Host != b.sources.azureDownloadHost {
			continue
		}
		var date time.Time
		if m := guardCloudAzureDatePattern.FindStringSubmatch(cand); m != nil {
			d, err := time.Parse("20060102", m[1])
			if err == nil {
				if d.After(today) {
					continue
				}
				date = d
			}
		}
		if best == "" || date.After(bestDate) || (date.Equal(bestDate) && cand > best) {
			best, bestDate = cand, date
		}
	}
	return best
}
