package akamai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

type mapResolver map[string]string

func (m mapResolver) Lookup(name string) (string, bool) { v, ok := m[name]; return v, ok }

var goodSecrets = mapResolver{
	"AK_TOKEN": fakeClientToken, "AK_SECRET": fakeClientSecret, "AK_ACCESS": fakeAccessToken,
}

var creds = models.SecretRefs{ClientTokenEnv: "AK_TOKEN", ClientSecretEnv: "AK_SECRET", AccessTokenEnv: "AK_ACCESS"}

// fixedNow is "today" for every test; the fake accepts any window.
var fixedNow = time.Date(2026, 11, 30, 9, 30, 0, 0, time.UTC)

func newTestProvider(t *testing.T, f *fakeReporting, opts map[string]string, secrets mapResolver) *Provider {
	t.Helper()
	o := map[string]string{OptHost: f.srv.URL, OptCPCodes: "123456,234567"}
	for k, v := range opts {
		o[k] = v
	}
	p, err := New(context.Background(), cdn.FactoryOptions{
		Config:     models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderAkamai, Name: "t", Options: o, Credentials: creds},
		Resolver:   secrets,
		HTTPClient: f.srv.Client(),
		UserAgent:  "vyom-test",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ap := p.(*Provider)
	ap.now = func() time.Time { return fixedNow }
	ap.retryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	return ap
}

func seed(f *fakeReporting) {
	f.urls["images.example.com/hero.jpg"] = fakeURL{bytes: 5_000_000_000, hits: 5_000_000}
	f.urls["images.example.com/banner.png"] = fakeURL{bytes: 900_000_000, hits: 2_500_000}
	f.urls["images.example.com/thumb.webp"] = fakeURL{bytes: 20_000, hits: 1_000}
	f.urls["www.example.com/index.html"] = fakeURL{bytes: 300_000, hits: 9_000_000}
}

var (
	winStart = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	winEnd   = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
)

func TestFetchTrafficMergesReports(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	p := newTestProvider(t, f, nil, goodSecrets)

	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatalf("FetchTraffic: %v", err)
	}
	if len(recs) != 4 {
		t.Fatalf("got %d records, want 4: %+v", len(recs), recs)
	}
	for i := 1; i < len(recs); i++ {
		if recs[i-1].URL >= recs[i].URL {
			t.Fatalf("records not sorted by URL: %q then %q", recs[i-1].URL, recs[i].URL)
		}
	}
	byURL := map[string]models.TrafficRecord{}
	for _, r := range recs {
		byURL[r.URL] = r
	}
	hero, ok := byURL["https://images.example.com/hero.jpg"]
	if !ok {
		t.Fatalf("missing hero.jpg; got %v", byURL)
	}
	if hero.BytesDelivered != 5_000_000_000 || hero.Requests != 5_000_000 {
		t.Errorf("hero = %d bytes / %d requests", hero.BytesDelivered, hero.Requests)
	}
	if hero.Format != "jpeg" && hero.Format != "jpg" {
		t.Errorf("hero format = %q, want jpeg", hero.Format)
	}
	if hero.Provider != "akamai" || !hero.StartTime.Equal(winStart) || !hero.EndTime.Equal(winEnd) {
		t.Errorf("hero window/provider wrong: %+v", hero)
	}
	if html := byURL["https://www.example.com/index.html"]; html.Format != "" {
		t.Errorf("html should have no media format, got %q", html.Format)
	}

	reqs := f.seen()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (bytes + hits)", len(reqs))
	}
	for _, r := range reqs {
		if got := strings.Join(r.body.ObjectIDs, ","); got != "123456,234567" {
			t.Errorf("objectIds = %s", got)
		}
		if r.body.Limit != 25000 {
			t.Errorf("limit = %d, want 25000", r.body.Limit)
		}
		if r.query["start"][0] != "2026-11-01T00:00:00Z" || r.query["end"][0] != "2026-11-29T00:00:00Z" {
			t.Errorf("window = %v..%v", r.query["start"], r.query["end"])
		}
		if _, ok := r.query["accountSwitchKey"]; ok {
			t.Error("accountSwitchKey sent although not configured")
		}
	}
}

func TestAccountSwitchKeyAndHTTPScheme(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	p := newTestProvider(t, f, map[string]string{OptAccountSwitchKey: "1-ABCDE:1-2RBL", OptURLScheme: "http"}, goodSecrets)
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatalf("FetchTraffic: %v", err) // also proves the signature covers the extra query param
	}
	if !strings.HasPrefix(recs[0].URL, "http://") {
		t.Errorf("URL = %q, want http scheme", recs[0].URL)
	}
	for _, r := range f.seen() {
		if got := r.query["accountSwitchKey"]; len(got) != 1 || got[0] != "1-ABCDE:1-2RBL" {
			t.Errorf("accountSwitchKey = %v", got)
		}
	}
}

func TestFetchTrafficTruncatedIsPartial(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	p := newTestProvider(t, f, map[string]string{OptRowLimit: "2"}, goodSecrets)

	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindPagination) {
		t.Fatalf("err = %v, want pagination", err)
	}
	if !strings.Contains(err.Error(), "top 2 URLs") {
		t.Errorf("message should explain the cap: %v", err)
	}
	// Top 2 by bytes (hero, banner) and top 2 by hits (index.html, hero).
	if len(recs) != 3 {
		t.Fatalf("partial records = %d, want 3: %+v", len(recs), recs)
	}
}

func TestRetriesRateLimit(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	f.fail429 = 2
	p := newTestProvider(t, f, nil, goodSecrets)
	if _, err := p.FetchTraffic(context.Background(), winStart, winEnd); err != nil {
		t.Fatalf("FetchTraffic after 429s: %v", err)
	}

	f.fail429 = 10
	_, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindRateLimited) {
		t.Fatalf("err = %v, want rate_limited after retries run out", err)
	}
}

func TestBadSecretIsAuthenticationAndNotLeaked(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	const wrong = "d3Jvbmctc2VjcmV0LXZhbHVlLWhlcmU="
	bad := mapResolver{"AK_TOKEN": fakeClientToken, "AK_SECRET": wrong, "AK_ACCESS": fakeAccessToken}
	p := newTestProvider(t, f, nil, bad)

	err := p.Ping(context.Background())
	if !providererr.Is(err, providererr.KindAuthentication) {
		t.Fatalf("err = %v, want authentication", err)
	}
	for _, s := range []string{err.Error(), providererr.Summarize(err).Message} {
		if strings.Contains(s, wrong) || strings.Contains(s, fakeClientToken) || strings.Contains(s, fakeAccessToken) {
			t.Fatalf("credential leaked: %s", s)
		}
	}
	if !strings.Contains(err.Error(), "AK_SECRET") {
		t.Errorf("error should name the env vars to check: %v", err)
	}
}

func TestUnknownCPCodeIsAuthorization(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	p := newTestProvider(t, f, map[string]string{OptCPCodes: "999999"}, goodSecrets)
	err := p.Ping(context.Background())
	if !providererr.Is(err, providererr.KindAuthorization) || !strings.Contains(err.Error(), "999999") {
		t.Fatalf("err = %v, want authorization naming the CP code", err)
	}
}

func TestMalformedReport(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	f.malformed = true
	p := newTestProvider(t, f, nil, goodSecrets)
	_, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindMalformedResponse) || !strings.Contains(err.Error(), "hostname.url") {
		t.Fatalf("err = %v, want malformed_response mentioning hostname.url", err)
	}
	if n := len(f.seen()); n != 1 {
		t.Errorf("malformed responses must not be retried; requests = %d", n)
	}
}

func TestWindowValidation(t *testing.T) {
	f := newFakeReporting(t)
	p := newTestProvider(t, f, nil, goodSecrets)
	ctx := context.Background()

	if _, err := p.FetchTraffic(ctx, winEnd, winStart); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("reversed window: err = %v", err)
	}
	old := fixedNow.Add(-100 * 24 * time.Hour)
	_, err := p.FetchTraffic(ctx, old, old.Add(24*time.Hour))
	if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "92 days") {
		t.Errorf("window older than retention: err = %v", err)
	}
	if len(f.seen()) != 0 {
		t.Error("invalid windows must not reach the API")
	}
}

func TestPingUsesOneRowOfYesterday(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	p := newTestProvider(t, f, nil, goodSecrets)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	reqs := f.seen()
	if len(reqs) != 1 || reqs[0].body.Limit != 1 || !strings.Contains(reqs[0].path, "urlhits-by-url") {
		t.Fatalf("unexpected ping requests: %+v", reqs)
	}
	if reqs[0].query["start"][0] != "2026-11-29T00:00:00Z" || reqs[0].query["end"][0] != "2026-11-30T00:00:00Z" {
		t.Errorf("ping window = %v..%v", reqs[0].query["start"], reqs[0].query["end"])
	}
}

func TestCancelledDuringRetry(t *testing.T) {
	f := newFakeReporting(t)
	seed(f)
	f.fail429 = 10
	p := newTestProvider(t, f, nil, goodSecrets)
	p.retryDelays = []time.Duration{time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.FetchTraffic(ctx, winStart, winEnd)
	if !providererr.Is(err, providererr.KindCancelled) && !providererr.Is(err, providererr.KindTimeout) {
		t.Fatalf("err = %v, want cancelled/timeout", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("retry wait did not honour context cancellation")
	}
}

func TestNewMissingSecret(t *testing.T) {
	f := newFakeReporting(t)
	_, err := New(context.Background(), cdn.FactoryOptions{
		Config: models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderAkamai,
			Options: map[string]string{OptHost: f.srv.URL, OptCPCodes: "123456"}, Credentials: creds},
		Resolver: mapResolver{"AK_TOKEN": "x", "AK_ACCESS": "y"},
	})
	if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "AK_SECRET") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseMetric(t *testing.T) {
	cases := map[string]int64{`"475"`: 475, `475`: 475, `"0"`: 0, `null`: 0, ``: 0, `"12.0"`: 12, `""`: 0}
	for in, want := range cases {
		got, err := parseMetric(json.RawMessage(in))
		if err != nil || got != want {
			t.Errorf("parseMetric(%s) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{`"-5"`, `"abc"`, `{}`} {
		if _, err := parseMetric(json.RawMessage(in)); err == nil {
			t.Errorf("parseMetric(%s) should fail", in)
		}
	}
}

func TestRetryDelay(t *testing.T) {
	now := fixedNow
	h := http.Header{}
	h.Set("Retry-After", "7")
	if d := retryDelay(h, now); d != 7*time.Second {
		t.Errorf("Retry-After seconds: %v", d)
	}
	h = http.Header{}
	h.Set("Akamai-RateLimit-Next", now.Add(30*time.Second).Format(time.RFC3339))
	if d := retryDelay(h, now); d != 30*time.Second {
		t.Errorf("Akamai-RateLimit-Next: %v", d)
	}
	h = http.Header{}
	h.Set("Retry-After", "3600")
	if d := retryDelay(h, now); d != 0 {
		t.Errorf("excessive delay should be ignored, got %v", d)
	}
}
