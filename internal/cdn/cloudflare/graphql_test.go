package cloudflare

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

type mapResolver map[string]string

func (m mapResolver) Lookup(name string) (string, bool) {
	v, ok := m[name]
	return v, ok
}

const (
	zoneA = "023e105f4ecef8ad9ca31a8372d0c353"
	zoneB = "1b2c3d4e5f60718293a4b5c6d7e8f901"
)

var (
	winStart = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	winEnd   = time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	// testNow is a week after the window.
	testNow = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
)

func at(day, hour, minute int) time.Time {
	return time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC)
}

func newGraphQLProvider(t *testing.T, f *fakeGraphQL, opts map[string]string) *Provider {
	t.Helper()
	o := map[string]string{"zone_ids": zoneA, "api_url": f.srv.URL}
	for k, v := range opts {
		o[k] = v
	}
	p, err := New(context.Background(), cdn.FactoryOptions{
		Config: models.ProviderConfig{
			Kind: models.KindCDN, Type: models.ProviderCloudflare, Name: "cf", Options: o,
			Credentials: models.SecretRefs{APIKeyEnv: "CF_TOKEN"},
		},
		Resolver:  mapResolver{"CF_TOKEN": fakeToken},
		UserAgent: "vyom-test",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cp := p.(*Provider)
	cp.now = func() time.Time { return testNow }
	cp.retryDelays = []time.Duration{0, 0, 0}
	return cp
}

func byURL(recs []models.TrafficRecord) map[string]models.TrafficRecord {
	out := map[string]models.TrafficRecord{}
	for _, r := range recs {
		out[r.URL] = r
	}
	return out
}

func TestGraphQLAddsUpChunksAndZones(t *testing.T) {
	f := newFakeGraphQL(t, zoneA, zoneB)
	// The plan allows six hours per query: the day is four chunks.
	f.limits[zoneA].MaxDuration = 6 * 3600
	f.hits = []fakeHit{
		{zone: zoneA, when: at(2, 0, 0), host: "img.shop.example", path: "/a/hero.jpg", bytes: 1000},
		{zone: zoneA, when: at(2, 7, 30), host: "IMG.shop.example", path: "/a/hero.jpg", bytes: 500},
		{zone: zoneA, when: at(2, 23, 59), host: "img.shop.example", path: "/a/hero.jpg", bytes: 7},
		{zone: zoneA, when: at(2, 12, 0), host: "img.shop.example", path: "/b/logo.png", bytes: 42},
		// Outside the window, and not from a visitor.
		{zone: zoneA, when: at(1, 23, 59), host: "img.shop.example", path: "/a/hero.jpg", bytes: 1 << 30},
		{zone: zoneA, when: at(3, 0, 0), host: "img.shop.example", path: "/a/hero.jpg", bytes: 1 << 30},
		{zone: zoneA, when: at(2, 5, 0), host: "img.shop.example", path: "/a/hero.jpg", bytes: 1 << 30, source: "worker"},
		// Another zone.
		{zone: zoneB, when: at(2, 3, 0), host: "media.example.org", path: "/v.webp", bytes: 9},
	}
	p := newGraphQLProvider(t, f, map[string]string{"zone_ids": zoneA + ", " + strings.ToUpper(zoneB) + "," + zoneA})
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatalf("FetchTraffic: %v", err)
	}
	got := byURL(recs)
	if len(got) != 3 {
		t.Fatalf("got %d URLs, want 3: %+v", len(recs), recs)
	}
	hero := got["https://img.shop.example/a/hero.jpg"]
	if hero.Requests != 3 || hero.BytesDelivered != 1507 {
		t.Errorf("hero: requests=%d bytes=%d, want 3 and 1507", hero.Requests, hero.BytesDelivered)
	}
	if hero.Format != "jpeg" || hero.Provider != ProviderName || !hero.StartTime.Equal(winStart) || !hero.EndTime.Equal(winEnd) {
		t.Errorf("hero = %+v", hero)
	}
	if got["https://img.shop.example/b/logo.png"].BytesDelivered != 42 || got["https://media.example.org/v.webp"].Requests != 1 {
		t.Errorf("records = %+v", recs)
	}
	for i := 1; i < len(recs); i++ {
		if recs[i-1].URL > recs[i].URL {
			t.Fatal("records not sorted by URL")
		}
	}

	var groups int
	for _, q := range f.seen() {
		if strings.HasPrefix(q, "groups ") {
			groups++
		}
	}
	// Four chunks for zone A, one for zone B.
	if groups != 5 {
		t.Errorf("sent %d traffic queries, want 5: %v", groups, f.seen())
	}
}

func TestGraphQLSplitsAFullPage(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	f.limits[zoneA].MaxPageSize = 2
	f.hits = []fakeHit{
		{zone: zoneA, when: at(2, 1, 0), host: "h.example", path: "/1.jpg", bytes: 1},
		{zone: zoneA, when: at(2, 9, 0), host: "h.example", path: "/2.jpg", bytes: 2},
		{zone: zoneA, when: at(2, 17, 0), host: "h.example", path: "/3.jpg", bytes: 3},
	}
	p := newGraphQLProvider(t, f, nil)
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatalf("FetchTraffic: %v", err)
	}
	if len(recs) != 3 {
		t.Fatalf("records = %+v, want all three URLs", recs)
	}
}

func TestGraphQLPartialWhenAPageStaysFull(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	f.limits[zoneA].MaxPageSize = 2
	// Three URLs in the same minute: no split separates them.
	f.hits = []fakeHit{
		{zone: zoneA, when: at(2, 10, 0), host: "h.example", path: "/small.jpg", bytes: 1},
		{zone: zoneA, when: at(2, 10, 0), host: "h.example", path: "/mid.jpg", bytes: 20},
		{zone: zoneA, when: at(2, 10, 0), host: "h.example", path: "/big.jpg", bytes: 300},
	}
	p := newGraphQLProvider(t, f, nil)
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindPagination) {
		t.Fatalf("err = %v, want a pagination (partial) error", err)
	}
	got := byURL(recs)
	if len(got) != 2 || got["https://h.example/big.jpg"].BytesDelivered != 300 || got["https://h.example/mid.jpg"].BytesDelivered != 20 {
		t.Errorf("records = %+v, want the two heaviest URLs", recs)
	}
	if len(f.seen()) > 40 {
		t.Errorf("sent %d queries; splitting should stop at %s", len(f.seen()), minChunk)
	}
}

func TestGraphQLPublicBaseURL(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	f.hits = []fakeHit{{zone: zoneA, when: at(2, 1, 0), host: "h.example", path: "/x.webp", bytes: 1}}
	p := newGraphQLProvider(t, f, map[string]string{"public_base_url": "https://media.example.com/cdn/"})
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].URL != "https://media.example.com/cdn/x.webp" {
		t.Fatalf("records = %+v", recs)
	}
}

func TestGraphQLWindowBeyondRetention(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	f.limits[zoneA].NotOlderThan = 3 * 86400
	p := newGraphQLProvider(t, f, nil)
	_, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "3 days") {
		t.Fatalf("err = %v, want a configuration error about the 3-day retention", err)
	}
}

func TestGraphQLDatasetNotEnabled(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	f.limits[zoneA].Enabled = false
	p := newGraphQLProvider(t, f, nil)
	if err := p.Ping(context.Background()); !providererr.Is(err, providererr.KindUnsupported) || !strings.Contains(err.Error(), "logpush") {
		t.Fatalf("Ping: err = %v, want unsupported, suggesting logpush", err)
	}
	if _, err := p.FetchTraffic(context.Background(), winStart, winEnd); !providererr.Is(err, providererr.KindUnsupported) {
		t.Fatalf("FetchTraffic: err = %v, want unsupported", err)
	}
}

func TestGraphQLZoneNotReadable(t *testing.T) {
	f := newFakeGraphQL(t) // knows no zone
	p := newGraphQLProvider(t, f, nil)
	err := p.Ping(context.Background())
	if !providererr.Is(err, providererr.KindAuthorization) || !strings.Contains(err.Error(), "Analytics > Read") {
		t.Fatalf("err = %v, want authorization naming the permission", err)
	}
}

func TestGraphQLBadToken(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	p := newGraphQLProvider(t, f, nil)
	p.token = "wrong-token"
	err := p.Ping(context.Background())
	if !providererr.Is(err, providererr.KindAuthentication) || !strings.Contains(err.Error(), "CF_TOKEN") {
		t.Fatalf("err = %v, want authentication naming CF_TOKEN", err)
	}
}

func TestGraphQLRetriesRateLimit(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	f.fail429 = 2
	p := newGraphQLProvider(t, f, nil)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("Ping after two 429s: %v", err)
	}
	f.fail429 = 10
	if err := p.Ping(context.Background()); !providererr.Is(err, providererr.KindRateLimited) {
		t.Fatalf("err = %v, want rate limited once retries run out", err)
	}
}

func TestGraphQLQueryErrors(t *testing.T) {
	for _, tc := range []struct {
		msg  string
		kind providererr.Kind
	}{
		{"authz: not authorized for that account", providererr.KindAuthorization},
		{"cannot request data older than 2678400s", providererr.KindConfiguration},
		{"rate limiter budget depleted, too many requests", providererr.KindRateLimited},
		{"unknown field clientRequestPath", providererr.KindConfiguration},
	} {
		f := newFakeGraphQL(t, zoneA)
		f.gqlError = tc.msg + " " + fakeToken
		p := newGraphQLProvider(t, f, nil)
		err := p.Ping(context.Background())
		if !providererr.Is(err, tc.kind) || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%q: err = %v, want %s", tc.msg, err, tc.kind)
		}
		if err != nil && strings.Contains(err.Error(), fakeToken) {
			t.Errorf("%q: error leaks the token", tc.msg)
		}
	}
}

func TestGraphQLMalformedResponse(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	f.garbage = true
	p := newGraphQLProvider(t, f, nil)
	if err := p.Ping(context.Background()); !providererr.Is(err, providererr.KindMalformedResponse) {
		t.Fatalf("err = %v, want malformed response", err)
	}
}

func TestGraphQLPingAndCapabilities(t *testing.T) {
	f := newFakeGraphQL(t, zoneA)
	p := newGraphQLProvider(t, f, nil)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if !cdn.Supports(p, cdn.CapabilityURLDetail) || p.Granularity() != cdn.GranularityHourly || p.Name() != "cloudflare" {
		t.Errorf("capabilities = %v, granularity = %s, name = %s", p.Capabilities(), p.Granularity(), p.Name())
	}
	if _, err := p.FetchTraffic(context.Background(), winEnd, winStart); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("reversed window: err = %v, want configuration", err)
	}
}

func TestNewMissingToken(t *testing.T) {
	_, err := New(context.Background(), cdn.FactoryOptions{
		Config: models.ProviderConfig{
			Kind: models.KindCDN, Type: models.ProviderCloudflare, Name: "cf",
			Options: map[string]string{"zone_ids": zoneA}, Credentials: models.SecretRefs{APIKeyEnv: "CF_TOKEN"},
		},
		Resolver: mapResolver{},
	})
	if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "CF_TOKEN") {
		t.Fatalf("err = %v, want a configuration error naming CF_TOKEN", err)
	}
}
