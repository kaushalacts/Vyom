package cloudflare

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/cdn/logbucket/logbuckettest"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

func newLogpushProvider(t *testing.T, f *logbuckettest.S3, opts map[string]string) *Provider {
	t.Helper()
	o := map[string]string{
		"source": "logpush", "bucket": logbuckettest.Bucket, "region": "auto", "endpoint": f.URL(), "prefix": "http/",
	}
	for k, v := range opts {
		o[k] = v
	}
	p, err := New(context.Background(), cdn.FactoryOptions{
		Config: models.ProviderConfig{
			Kind: models.KindCDN, Type: models.ProviderCloudflare, Name: "cf", Options: o,
			Credentials: models.SecretRefs{AccessKeyIDEnv: "R2_ID", SecretAccessKeyEnv: "R2_SECRET"},
		},
		Resolver:  mapResolver{"R2_ID": logbuckettest.KeyID, "R2_SECRET": logbuckettest.SecretKey},
		UserAgent: "vyom-test",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cp := p.(*Provider)
	cp.now = func() time.Time { return testNow }
	return cp
}

// ndjson renders log lines the way Logpush writes them.
func ndjson(t *testing.T, lines ...map[string]any) []byte {
	t.Helper()
	var b strings.Builder
	for _, l := range lines {
		raw, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func line(when any, host, uri string, bytes int64) map[string]any {
	return map[string]any{
		"EdgeStartTimestamp": when, "ClientRequestHost": host, "ClientRequestURI": uri,
		"EdgeResponseBytes": bytes, "EdgeResponseStatus": 200, "ClientRequestMethod": "GET",
	}
}

func rfc(t time.Time) string { return t.Format(time.RFC3339) }

// batch names a Logpush file holding requests from first to last.
func batch(first, last time.Time, rnd string) string {
	return first.Format(batchTimeLayout) + "_" + last.Format(batchTimeLayout) + "_" + rnd + ".log.gz"
}

func TestLogpushAddsUpFilesPerURL(t *testing.T) {
	f := logbuckettest.New(t)
	gz := func(lines ...map[string]any) []byte { return logbuckettest.Gzip(t, ndjson(t, lines...)) }

	ct := line(rfc(at(2, 0, 5)), "img.shop.example", "/a/hero.jpg?w=200", 1000)
	ct["EdgeResponseContentType"] = "image/jpeg"
	f.Put("http/20261102/"+batch(at(2, 0, 5), at(2, 0, 6), "aaaa"), gz(
		ct,
		// Unix nanoseconds and Unix seconds, as jobs with those formats write.
		line(at(2, 0, 6).UnixNano(), "IMG.shop.example", "/a/hero.jpg", 500),
		line(at(2, 12, 0).Unix(), "img.shop.example", "/b/logo.png", 42),
		// A Worker's subrequest, and a line that is not JSON.
		map[string]any{"EdgeStartTimestamp": rfc(at(2, 1, 0)), "ClientRequestHost": "img.shop.example",
			"ClientRequestURI": "/a/hero.jpg", "EdgeResponseBytes": 1 << 30, "WorkerSubrequest": true},
	))
	f.Put("http/20261102/"+batch(at(2, 23, 59), at(2, 23, 59), "bbbb"),
		append(ndjson(t, line(rfc(at(2, 23, 59)), "img.shop.example", "/a/hero.jpg", 7)), "{not json\n"...))
	// The day before: its last batch can hold a request from inside the
	// window.
	f.Put("http/20261101/"+batch(at(1, 23, 59), at(2, 0, 0), "cccc"), gz(
		line(rfc(at(1, 23, 59)), "img.shop.example", "/a/hero.jpg", 999999),
		line(rfc(at(2, 0, 0)), "img.shop.example", "/a/hero.jpg", 3),
	))
	// A batch from well before the window is not read, even in a listed
	// folder.
	f.Put("http/20261101/"+batch(at(1, 10, 0), at(1, 10, 1), "dddd"), gz(
		line(rfc(at(2, 1, 0)), "img.shop.example", "/never-read.jpg", 1),
	))
	// The day after the window is never listed.
	f.Put("http/20261104/"+batch(at(4, 0, 0), at(4, 0, 1), "eeee"), gz(line(rfc(at(4, 0, 0)), "x", "/y.jpg", 1)))

	p := newLogpushProvider(t, f, nil)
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
	if hero.ContentType != "image/jpeg" || hero.Format != "jpeg" || hero.Provider != ProviderName {
		t.Errorf("hero = %+v", hero)
	}
	if logo := got["https://img.shop.example/b/logo.png"]; logo.Requests != 1 || logo.BytesDelivered != 42 {
		t.Errorf("logo = %+v", logo)
	}
	for _, prefix := range f.Listed() {
		if prefix != "http/20261101/" && prefix != "http/20261102/" && prefix != "http/20261103/" {
			t.Errorf("unexpected listing prefix %q", prefix)
		}
	}
}

func TestLogpushWithoutDateFolders(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("http/"+batch(at(2, 3, 0), at(2, 3, 1), "a"), ndjson(t,
		map[string]any{"EdgeStartTimestamp": rfc(at(2, 3, 0)), "ClientRequestHost": "h.example",
			"ClientRequestPath": "/p.jpg", "EdgeResponseBytes": 5}))
	p := newLogpushProvider(t, f, map[string]string{"date_folders": "false", "concurrency": "1"})
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].URL != "https://h.example/p.jpg" || recs[0].BytesDelivered != 5 {
		t.Fatalf("records = %+v", recs)
	}
	if got := f.Listed(); len(got) != 1 || got[0] != "http/" {
		t.Errorf("listed %v, want only the prefix", got)
	}
}

func TestLogpushPartialWhenAFieldIsMissing(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("http/20261102/"+batch(at(2, 3, 0), at(2, 3, 1), "good"),
		ndjson(t, line(rfc(at(2, 3, 0)), "h.example", "/ok.jpg", 5)))
	f.Put("http/20261102/"+batch(at(2, 4, 0), at(2, 4, 1), "nobytes"),
		ndjson(t, map[string]any{"EdgeStartTimestamp": rfc(at(2, 4, 0)), "ClientRequestHost": "h.example", "ClientRequestURI": "/x.jpg"}))
	p := newLogpushProvider(t, f, nil)
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindPagination) || !strings.Contains(err.Error(), "1 of 2") {
		t.Fatalf("err = %v, want a partial error for 1 of 2 files", err)
	}
	if len(recs) != 1 || recs[0].URL != "https://h.example/ok.jpg" {
		t.Errorf("records = %+v", recs)
	}
}

func TestLogpushPublicBaseURLNeedsNoHost(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("http/20261102/"+batch(at(2, 3, 0), at(2, 3, 1), "a"), ndjson(t,
		map[string]any{"EdgeStartTimestamp": rfc(at(2, 3, 0)), "ClientRequestURI": "/p.jpg", "EdgeResponseBytes": 5}))
	p := newLogpushProvider(t, f, map[string]string{"public_base_url": "https://media.example.com"})
	recs, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].URL != "https://media.example.com/p.jpg" {
		t.Fatalf("records = %+v", recs)
	}
}

func TestLogpushAccessDenied(t *testing.T) {
	f := logbuckettest.New(t)
	f.Put("http/20261102/"+batch(at(2, 3, 0), at(2, 3, 1), "a"), ndjson(t, line(rfc(at(2, 3, 0)), "h", "/p.jpg", 1)))
	f.DenyGet = true
	p := newLogpushProvider(t, f, nil)
	_, err := p.FetchTraffic(context.Background(), winStart, winEnd)
	if !providererr.Is(err, providererr.KindAuthorization) {
		t.Fatalf("err = %v, want authorization", err)
	}
	if strings.Contains(err.Error(), logbuckettest.SecretKey) {
		t.Error("error leaks the secret key")
	}
}

func TestLogpushPing(t *testing.T) {
	f := logbuckettest.New(t)
	p := newLogpushProvider(t, f, nil)
	if err := p.Ping(context.Background()); !providererr.Is(err, providererr.KindNotFound) || !strings.Contains(err.Error(), "Logpush job") {
		t.Fatalf("Ping with no logs: err = %v, want not found explaining what to check", err)
	}
	f.Put("http/20261102/"+batch(at(2, 3, 0), at(2, 3, 1), "a"), nil)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestParseTimestamp(t *testing.T) {
	want := time.Date(2026, 11, 2, 3, 4, 5, 0, time.UTC)
	for _, raw := range []string{`"2026-11-02T03:04:05Z"`, `"2026-11-02T04:04:05+01:00"`, `1793588645`, `1793588645000000000`} {
		got, ok := parseTimestamp(json.RawMessage(raw))
		if !ok || !got.Equal(want) {
			t.Errorf("%s: got %s %v, want %s", raw, got, ok, want)
		}
	}
	for _, raw := range []string{`"yesterday"`, `-1`, `null`, `{}`} {
		if _, ok := parseTimestamp(json.RawMessage(raw)); ok {
			t.Errorf("%s: parsed, want rejected", raw)
		}
	}
}

func TestBatchTimes(t *testing.T) {
	first, last, ok := batchTimes("20261102T000012Z_20261102T000043Z_7a8b9c0d.log.gz")
	if !ok || !first.Equal(time.Date(2026, 11, 2, 0, 0, 12, 0, time.UTC)) || !last.Equal(time.Date(2026, 11, 2, 0, 0, 43, 0, time.UTC)) {
		t.Errorf("got %s %s %v", first, last, ok)
	}
	if _, _, ok := batchTimes("random.log.gz"); ok {
		t.Error("parsed a name that is not a batch")
	}
}
