package cloudfront

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/cdn/logbucket/logbuckettest"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

type mapResolver map[string]string

func (m mapResolver) Lookup(name string) (string, bool) {
	v, ok := m[name]
	return v, ok
}

const (
	distA = "E2QWRUHAPOMQZL"
	distB = "E1ABCDEFGHIJKL"
	cfA   = "d111111abcdef8.cloudfront.net"
)

func newTestProvider(t *testing.T, f *logbuckettest.S3, opts map[string]string) *Provider {
	t.Helper()
	o := map[string]string{
		"bucket": logbuckettest.Bucket, "region": "us-east-1", "endpoint": f.URL(),
		"prefix": "cf/", "distribution_ids": distA,
	}
	for k, v := range opts {
		o[k] = v
	}
	p, err := New(context.Background(), cdn.FactoryOptions{
		Config: models.ProviderConfig{
			Kind: models.KindCDN, Type: models.ProviderCloudFront, Name: "cf", Options: o,
			Credentials: models.SecretRefs{AccessKeyIDEnv: "CF_ID", SecretAccessKeyEnv: "CF_SECRET"},
		},
		Resolver:  mapResolver{"CF_ID": logbuckettest.KeyID, "CF_SECRET": logbuckettest.SecretKey},
		UserAgent: "vyom-test",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider)
}

var (
	winStart = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	winEnd   = time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
)

func at(day, hour, minute int) time.Time {
	return time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC)
}

func byURL(recs []models.TrafficRecord) map[string]models.TrafficRecord {
	out := map[string]models.TrafficRecord{}
	for _, r := range recs {
		out[r.URL] = r
	}
	return out
}

func TestFetchTrafficAddsUpLogsPerURL(t *testing.T) {
	f := logbuckettest.New(t)
	// Hour 00 of the window, in two files.
	f.Put("cf/"+distA+".2026-11-02-00.aaaa1111.gz", gz(t, legacyLog(
		hit{when: at(2, 0, 5), host: cfA, hostHeader: "img.shop.example", stem: "/a/hero.jpg", query: "w=200", bytes: 1000, ctype: "image/jpeg"},
		hit{when: at(2, 0, 6), host: cfA, hostHeader: "img.shop.example", stem: "/a/hero.jpg", bytes: 500},
	)))
	f.Put("cf/"+distA+".2026-11-02-00.bbbb2222.gz", gz(t, legacyLog(
		// No viewer host: falls back to the distribution domain.
		hit{when: at(2, 0, 30), host: cfA, stem: "/b/logo.png", bytes: 42},
	)))
	// Plain (not gzipped) file, last hour of the window.
	f.Put("cf/"+distA+".2026-11-02-23.cccc3333", legacyLog(
		hit{when: at(2, 23, 59), host: cfA, hostHeader: "IMG.shop.example", stem: "/a/hero.jpg", bytes: 7},
	))
	// The hour before the window: its file can still hold a request from
	// inside the window.
	f.Put("cf/"+distA+".2026-11-01-23.dddd4444.gz", gz(t, legacyLog(
		hit{when: at(1, 23, 59), host: cfA, hostHeader: "img.shop.example", stem: "/a/hero.jpg", bytes: 999999},
		hit{when: at(2, 0, 0), host: cfA, hostHeader: "img.shop.example", stem: "/a/hero.jpg", bytes: 3},
	)))
	// Outside the window, and another distribution not configured.
	f.Put("cf/"+distA+".2026-11-03-05.eeee5555.gz", gz(t, legacyLog(
		hit{when: at(3, 5, 0), host: cfA, stem: "/a/hero.jpg", bytes: 1 << 30},
	)))
	f.Put("cf/"+distB+".2026-11-02-10.ffff6666.gz", gz(t, legacyLog(
		hit{when: at(2, 10, 0), host: cfA, stem: "/other.jpg", bytes: 1},
	)))

	p := newTestProvider(t, f, nil)
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatalf("FetchTraffic: %v", err)
	}
	got := byURL(recs)
	if len(got) != 2 {
		t.Fatalf("got %d URLs, want 2: %+v", len(recs), recs)
	}
	hero := got["https://img.shop.example/a/hero.jpg"]
	if hero.Requests != 4 || hero.BytesDelivered != 1510 {
		t.Errorf("hero: requests=%d bytes=%d, want 4 and 1510", hero.Requests, hero.BytesDelivered)
	}
	if hero.Format != "jpeg" || hero.ContentType != "image/jpeg" || hero.Provider != ProviderName {
		t.Errorf("hero: format=%q content type=%q provider=%q", hero.Format, hero.ContentType, hero.Provider)
	}
	if !hero.StartTime.Equal(winStart) || !hero.EndTime.Equal(winEnd) {
		t.Errorf("hero window = %s..%s", hero.StartTime, hero.EndTime)
	}
	logo := got["https://"+cfA+"/b/logo.png"]
	if logo.Requests != 1 || logo.BytesDelivered != 42 {
		t.Errorf("logo: %+v", logo)
	}
	if recs[0].URL > recs[1].URL {
		t.Errorf("records not sorted by URL")
	}

	// One listing per day touched (the day before, for its last hour, and
	// the window's day), never per hour and never for distB.
	for _, prefix := range f.Listed() {
		if !strings.HasPrefix(prefix, "cf/"+distA+".2026-11-0") {
			t.Errorf("unexpected listing prefix %q", prefix)
		}
	}
}

func TestFetchTrafficPublicBaseURL(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("cf/"+distA+".2026-11-02-12.aaaa.gz", gz(t, legacyLog(
		hit{when: at(2, 12, 0), host: cfA, hostHeader: "img.shop.example", stem: "/x.webp", bytes: 10},
	)))
	p := newTestProvider(t, f, map[string]string{"public_base_url": "https://media.example.com/cdn/"})
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].URL != "https://media.example.com/cdn/x.webp" {
		t.Fatalf("records = %+v", recs)
	}
}

func TestFetchTrafficSeveralDistributions(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("cf/"+distA+".2026-11-02-01.a.gz", gz(t, legacyLog(hit{when: at(2, 1, 0), host: cfA, hostHeader: "a.example", stem: "/1.jpg", bytes: 1})))
	f.Put("cf/"+distB+".2026-11-02-02.b.gz", gz(t, legacyLog(hit{when: at(2, 2, 0), host: cfA, hostHeader: "b.example", stem: "/2.jpg", bytes: 2})))
	p := newTestProvider(t, f, map[string]string{"distribution_ids": distA + ", " + distB, "concurrency": "1"})
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("records = %+v", recs)
	}
}

func TestFetchTrafficReturnsPartialOnUnreadableFile(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("cf/"+distA+".2026-11-02-03.good.gz", gz(t, legacyLog(hit{when: at(2, 3, 0), host: cfA, stem: "/ok.jpg", bytes: 5})))
	f.Put("cf/"+distA+".2026-11-02-04.bad.gz", append([]byte{0x1f, 0x8b}, "not gzip at all"...))
	p := newTestProvider(t, f, nil)
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindPagination) {
		t.Fatalf("err = %v, want a pagination (partial) error", err)
	}
	if !strings.Contains(err.Error(), "1 of 2") {
		t.Errorf("message %q does not say how many files failed", err.Error())
	}
	if len(recs) != 1 || recs[0].URL != "https://"+cfA+"/ok.jpg" {
		t.Errorf("records = %+v", recs)
	}
}

func TestFetchTrafficAccessDenied(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("cf/"+distA+".2026-11-02-03.a.gz", gz(t, legacyLog(hit{when: at(2, 3, 0), host: cfA, stem: "/ok.jpg", bytes: 5})))
	f.DenyGet = true
	p := newTestProvider(t, f, nil)
	_, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindAuthorization) {
		t.Fatalf("err = %v, want authorization", err)
	}
	if !strings.Contains(err.Error(), "s3:GetObject") {
		t.Errorf("message %q has no permission hint", err.Error())
	}
	if strings.Contains(err.Error(), logbuckettest.SecretKey) {
		t.Error("error leaks the secret key")
	}
}

func TestFetchTrafficBadWindow(t *testing.T) {
	p := newTestProvider(t, logbuckettest.New(t), nil)
	if _, err := p.FetchTraffic(context.Background(), winEnd, winStart); !providererr.Is(err, providererr.KindConfiguration) {
		t.Fatalf("err = %v, want configuration", err)
	}
}

func TestFetchTrafficCancelled(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("cf/"+distA+".2026-11-02-03.a.gz", gz(t, legacyLog(hit{when: at(2, 3, 0), host: cfA, stem: "/ok.jpg", bytes: 5})))
	p := newTestProvider(t, f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.FetchTraffic(ctx, winStart, winEnd); !providererr.Is(err, providererr.KindCancelled) {
		t.Fatalf("err = %v, want cancelled", err)
	}
}

func TestPing(t *testing.T) {
	f := logbuckettest.New(t)
	p := newTestProvider(t, f, nil)
	if err := p.Ping(context.Background()); !providererr.Is(err, providererr.KindNotFound) {
		t.Fatalf("Ping with no logs: err = %v, want not found", err)
	} else if !strings.Contains(err.Error(), "standard logging") {
		t.Errorf("message %q does not explain what to check", err.Error())
	}
	f.Put("cf/"+distA+".2026-11-02-03.a.gz", gz(t, legacyLog()))
	if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestPingBadKey(t *testing.T) {
	f := logbuckettest.New(t)
	p, err := New(context.Background(), cdn.FactoryOptions{
		Config: models.ProviderConfig{
			Kind: models.KindCDN, Type: models.ProviderCloudFront, Name: "cf",
			Options: map[string]string{
				"bucket": logbuckettest.Bucket, "region": "us-east-1", "endpoint": f.URL(), "distribution_ids": distA,
			},
			Credentials: models.SecretRefs{AccessKeyIDEnv: "CF_ID", SecretAccessKeyEnv: "CF_SECRET"},
		},
		Resolver: mapResolver{"CF_ID": "AKIAWRONGWRONGWRONG1", "CF_SECRET": logbuckettest.SecretKey},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = p.(*Provider).Ping(context.Background())
	if !providererr.Is(err, providererr.KindAuthentication) {
		t.Fatalf("err = %v, want authentication", err)
	}
	if !strings.Contains(err.Error(), "CF_ID") {
		t.Errorf("message %q does not name the variable to check", err.Error())
	}
}

func TestNewMissingSecret(t *testing.T) {
	_, err := New(context.Background(), cdn.FactoryOptions{
		Config: models.ProviderConfig{
			Kind: models.KindCDN, Type: models.ProviderCloudFront, Name: "cf",
			Options:     map[string]string{"bucket": logbuckettest.Bucket, "region": "us-east-1", "distribution_ids": distA},
			Credentials: models.SecretRefs{AccessKeyIDEnv: "CF_ID", SecretAccessKeyEnv: "CF_SECRET"},
		},
		Resolver: mapResolver{"CF_ID": logbuckettest.KeyID},
	})
	if !providererr.Is(err, providererr.KindConfiguration) || !strings.Contains(err.Error(), "CF_SECRET") {
		t.Fatalf("err = %v, want a configuration error naming CF_SECRET", err)
	}
}

func TestCapabilities(t *testing.T) {
	p := newTestProvider(t, logbuckettest.New(t), nil)
	if !cdn.Supports(p, cdn.CapabilityURLDetail) || p.Granularity() != cdn.GranularityHourly {
		t.Errorf("capabilities = %v, granularity = %s", p.Capabilities(), p.Granularity())
	}
	if p.Name() != "cloudfront" {
		t.Errorf("name = %q", p.Name())
	}
}
