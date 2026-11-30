package correlate

import (
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/pkg/models"
)

var (
	t0 = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	t1 = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
)

func tr(u string, bytes, hits int64) models.TrafficRecord {
	return models.TrafficRecord{URL: u, BytesDelivered: bytes, Requests: hits, StartTime: t0, EndTime: t1, Provider: "akamai"}
}

func obj(key string) models.ObjectMetadata {
	return models.ObjectMetadata{Key: key, SizeBytes: 1000, ContentType: "image/jpeg"}
}

// run correlates traffic against objects in one storage provider "store".
func run(t *testing.T, cfg Config, traffic []models.TrafficRecord, keys ...string) Result {
	t.Helper()
	return runMulti(t, cfg, traffic, map[string][]string{"store": keys})
}

func runMulti(t *testing.T, cfg Config, traffic []models.TrafficRecord, stores map[string][]string) Result {
	t.Helper()
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := c.Plan(traffic)
	for prov, keys := range stores {
		for _, k := range keys {
			p.Add(prov, obj(k))
		}
	}
	return p.Resolve()
}

// keyFor returns the storage key a URL was matched to, or "" plus the
// unmatched reason.
func keyFor(res Result, u string) (key, reason string) {
	for _, a := range res.Assets {
		if a.URL == u {
			return a.StorageKey, ""
		}
	}
	for _, x := range res.Unmatched {
		if x.URL == u {
			return "", x.Reason
		}
	}
	return "", "absent"
}

func TestDirectMapping(t *testing.T) {
	res := run(t, Config{}, []models.TrafficRecord{
		tr("https://cdn.example.com/products/a.jpg", 100, 10),
	}, "products/a.jpg", "products/b.jpg")
	if k, _ := keyFor(res, "https://cdn.example.com/products/a.jpg"); k != "products/a.jpg" {
		t.Fatalf("key = %q", k)
	}
	if res.Stats.ByMethod[MethodDirect] != 1 {
		t.Errorf("by method = %v", res.Stats.ByMethod)
	}
	a := res.Assets[0]
	if a.SizeBytes != 1000 || a.Format != "jpeg" || a.StorageProvider != "store" || a.CDNProvider != "akamai" ||
		!a.FirstSeen.Equal(t0) || !a.LastSeen.Equal(t1) {
		t.Errorf("asset = %+v", a)
	}
}

func TestLearnsContainerNameInPath(t *testing.T) {
	// Blob account as CDN origin: the container appears as the first segment.
	res := run(t, Config{}, []models.TrafficRecord{
		tr("https://img.example.com/media/products/a.jpg", 300, 3),
		tr("https://img.example.com/media/products/b.jpg", 200, 2),
		tr("https://img.example.com/media/home/c.png", 100, 1),
	}, "products/a.jpg", "products/b.jpg", "home/c.png")

	if res.Stats.MatchedURLs != 3 {
		t.Fatalf("matched %d/3; unmatched %+v", res.Stats.MatchedURLs, res.Unmatched)
	}
	if len(res.Learned) != 1 {
		t.Fatalf("learned = %+v", res.Learned)
	}
	m := res.Learned[0]
	if m.Host != "img.example.com" || m.StripPrefix != "/media" || m.AddPrefix != "" || m.URLs != 3 || m.Storage != "store" {
		t.Errorf("learned mapping = %+v", m)
	}
}

func TestLearnsKeyPrefix(t *testing.T) {
	// Origin path "/static" configured in the CDN: /img/a.jpg -> static/img/a.jpg.
	res := run(t, Config{}, []models.TrafficRecord{
		tr("https://www.example.com/img/a.jpg", 300, 3),
		tr("https://www.example.com/img/b.webp", 200, 2),
	}, "static/img/a.jpg", "static/img/b.webp")
	if res.Stats.MatchedURLs != 2 || len(res.Learned) != 1 || res.Learned[0].AddPrefix != "static/" {
		t.Fatalf("matched=%d learned=%+v unmatched=%+v", res.Stats.MatchedURLs, res.Learned, res.Unmatched)
	}
}

func TestLearnsStripAndAddPerHost(t *testing.T) {
	// Two hosts with different layouts against the same container.
	res := run(t, Config{}, []models.TrafficRecord{
		tr("https://a.example.com/assets/x/1.jpg", 10, 1),
		tr("https://a.example.com/assets/x/2.jpg", 10, 1),
		tr("https://b.example.com/x/1.jpg", 10, 1),
		tr("https://b.example.com/x/2.jpg", 10, 1),
	}, "public/x/1.jpg", "public/x/2.jpg")
	if res.Stats.MatchedURLs != 4 {
		t.Fatalf("matched %d/4: %+v", res.Stats.MatchedURLs, res.Unmatched)
	}
	got := map[string]LearnedMapping{}
	for _, m := range res.Learned {
		got[m.Host] = m
	}
	if m := got["a.example.com"]; m.StripPrefix != "/assets" || m.AddPrefix != "public/" {
		t.Errorf("a.example.com = %+v", m)
	}
	if m := got["b.example.com"]; m.StripPrefix != "" || m.AddPrefix != "public/" {
		t.Errorf("b.example.com = %+v", m)
	}
	// Both hosts' traffic lands on the same two assets.
	if len(res.Assets) != 2 || res.Assets[0].Requests != 2 {
		t.Errorf("assets = %+v", res.Assets)
	}
}

func TestVariantsAndHostsAggregateIntoOneAsset(t *testing.T) {
	res := run(t, Config{}, []models.TrafficRecord{
		tr("https://img1.example.com/p/a.jpg", 100, 1),
		tr("https://img2.example.com/p/a.jpg?v=2", 500, 5),
		tr("https://img1.example.com/p/a.jpg?imwidth=300", 50, 10),
		tr("https://img1.example.com/p/a.jpg", 1, 1), // same URL reported twice
	}, "p/a.jpg")
	if len(res.Assets) != 1 {
		t.Fatalf("assets = %d, want 1", len(res.Assets))
	}
	a := res.Assets[0]
	if a.BytesDelivered != 651 || a.Requests != 17 {
		t.Errorf("aggregate = %d bytes / %d requests", a.BytesDelivered, a.Requests)
	}
	if a.URL != "https://img2.example.com/p/a.jpg?v=2" {
		t.Errorf("canonical URL = %q, want the one with most bytes", a.URL)
	}
	if res.Stats.URLs != 3 {
		t.Errorf("distinct URLs = %d, want 3", res.Stats.URLs)
	}
}

func TestResizeServiceRegexRule(t *testing.T) {
	cfg := Config{Rules: []Rule{{
		Name: "cloudflare-images", Hosts: []string{"*.example.com"},
		PathRegex: `^/cdn-cgi/image/[^/]+/(?P<key>.+)$`,
	}}}
	u := "https://www.example.com/cdn-cgi/image/width=300,quality=80/products/a.jpg"
	res := run(t, cfg, []models.TrafficRecord{tr(u, 10, 1)}, "products/a.jpg")
	if k, r := keyFor(res, u); k != "products/a.jpg" {
		t.Fatalf("key = %q (%s)", k, r)
	}
	if res.Stats.ByMethod["rule:cloudflare-images"] != 1 {
		t.Errorf("by method = %v", res.Stats.ByMethod)
	}
}

func TestQueryParamRule(t *testing.T) {
	cfg := Config{Rules: []Rule{{Name: "next-image", QueryParam: "url", KeyPrefix: "public/"}}}
	u1 := "https://shop.example.com/_next/image?url=%2Fproducts%2Fa.jpg&w=640&q=75"
	u2 := "https://shop.example.com/_next/image?url=https%3A%2F%2Fcdn.example.com%2Fproducts%2Fa.jpg&w=1080"
	res := run(t, cfg, []models.TrafficRecord{tr(u1, 10, 1), tr(u2, 20, 1)}, "public/products/a.jpg")
	if len(res.Assets) != 1 || res.Assets[0].Requests != 2 {
		t.Fatalf("assets = %+v unmatched = %+v", res.Assets, res.Unmatched)
	}
}

func TestExplicitPrefixRuleWinsOverDirect(t *testing.T) {
	cfg := Config{Rules: []Rule{{Hosts: []string{"img.example.com"}, PathPrefix: "/v2", KeyPrefix: "current/"}}}
	u := "https://img.example.com/v2/a.jpg"
	res := run(t, cfg, []models.TrafficRecord{tr(u, 1, 1)}, "v2/a.jpg", "current/a.jpg")
	if k, _ := keyFor(res, u); k != "current/a.jpg" {
		t.Fatalf("key = %q, want rule result", k)
	}
	// A prefix only matches whole segments.
	res = run(t, cfg, []models.TrafficRecord{tr("https://img.example.com/v2beta/a.jpg", 1, 1)}, "current/beta/a.jpg")
	if res.Stats.ByMethod["rule"] != 0 {
		t.Error("path_prefix /v2 must not match /v2beta")
	}
}

func TestCaseAndEncoding(t *testing.T) {
	traffic := []models.TrafficRecord{
		tr("https://cdn.example.com/Products/Hero.JPG", 10, 1),
		tr("https://cdn.example.com/my%20photos/sunset%20beach.jpg", 10, 1),
	}
	keys := []string{"products/hero.jpg", "my photos/sunset beach.jpg"}

	res := run(t, Config{}, traffic, keys...)
	if k, _ := keyFor(res, traffic[1].URL); k != "my photos/sunset beach.jpg" {
		t.Errorf("percent-encoded URL: key = %q", k)
	}
	if _, reason := keyFor(res, traffic[0].URL); reason != ReasonNoObject {
		t.Errorf("case mismatch without case_insensitive: reason = %q", reason)
	}

	res = run(t, Config{CaseInsensitive: true}, traffic, keys...)
	if k, _ := keyFor(res, traffic[0].URL); k != "products/hero.jpg" {
		t.Errorf("case_insensitive: key = %q", k)
	}
}

func TestNonMediaSkippedExtensionlessKept(t *testing.T) {
	traffic := []models.TrafficRecord{
		tr("https://www.example.com/index.html", 1000, 10),
		tr("https://www.example.com/app.js", 500, 10),
		tr("https://img.example.com/images/12345", 300, 3),
		tr("https://img.example.com/v/clip.mp4", 9000, 3),
	}
	res := run(t, Config{}, traffic, "images/12345", "v/clip.mp4")
	if res.Stats.SkippedURLs != 2 || res.Stats.SkippedBytes != 1500 {
		t.Errorf("skipped = %d urls / %d bytes", res.Stats.SkippedURLs, res.Stats.SkippedBytes)
	}
	if res.Stats.MatchedURLs != 2 || res.Stats.MatchedBytesShare() != 1 {
		t.Errorf("stats = %+v", res.Stats)
	}

	res = run(t, Config{IncludeNonMedia: true}, traffic, "index.html")
	if res.Stats.SkippedURLs != 0 {
		t.Errorf("include_non_media: skipped = %d", res.Stats.SkippedURLs)
	}
}

func TestUnmatchedReasons(t *testing.T) {
	res := run(t, Config{}, []models.TrafficRecord{
		tr("https://cdn.example.com/gone/deleted.jpg", 10, 1), // nothing named deleted.jpg
		tr("https://cdn.example.com/x/lonely.jpg", 20, 1),     // one weak file-name match
		tr("https://cdn.example.com/y/logo.png", 30, 1),       // two equally good candidates
	}, "other/lonely.jpg", "a/logo.png", "b/logo.png")

	want := map[string]string{
		"https://cdn.example.com/gone/deleted.jpg": ReasonNoObject,
		"https://cdn.example.com/x/lonely.jpg":     ReasonLowConfidence,
		"https://cdn.example.com/y/logo.png":       ReasonAmbiguous,
	}
	for u, reason := range want {
		if k, r := keyFor(res, u); k != "" || r != reason {
			t.Errorf("%s: key=%q reason=%q, want %s", u, k, r, reason)
		}
	}
	if res.Unmatched[0].Bytes != 30 {
		t.Error("unmatched should be sorted by bytes, largest first")
	}
}

func TestCoincidentalMappingRejected(t *testing.T) {
	// Two URLs agree on "/x -> y/", but six other URLs on the same host whose
	// file names do exist elsewhere contradict it.
	traffic := []models.TrafficRecord{
		tr("https://h.example.com/x/1.jpg", 1, 1),
		tr("https://h.example.com/x/2.jpg", 1, 1),
	}
	keys := []string{"y/1.jpg", "y/2.jpg"}
	for _, n := range []string{"3", "4", "5", "6", "7", "8"} {
		traffic = append(traffic, tr("https://h.example.com/x/"+n+".jpg", 1, 1))
		keys = append(keys, "elsewhere/deep/"+n+".jpg")
	}
	res := run(t, Config{}, traffic, keys...)
	for _, m := range res.Learned {
		if m.StripPrefix == "/x" && m.AddPrefix == "y/" {
			t.Fatalf("coincidental mapping was trusted: %+v", m)
		}
	}
}

func TestDeletedBlobsDoNotBlockMapping(t *testing.T) {
	// Most URLs point at blobs that no longer exist; the layout is still clear.
	traffic := []models.TrafficRecord{
		tr("https://h.example.com/media/a.jpg", 1, 1),
		tr("https://h.example.com/media/b.jpg", 1, 1),
	}
	for _, n := range []string{"3", "4", "5", "6", "7", "8"} {
		traffic = append(traffic, tr("https://h.example.com/media/gone"+n+".jpg", 1, 1))
	}
	res := run(t, Config{}, traffic, "a.jpg", "b.jpg")
	if res.Stats.MatchedURLs != 2 || res.Stats.ByReason[ReasonNoObject] != 6 {
		t.Fatalf("stats = %+v", res.Stats)
	}
}

func TestMultipleStorageProviders(t *testing.T) {
	traffic := []models.TrafficRecord{
		tr("https://eu.example.com/a.jpg", 1, 1),
		tr("https://us.example.com/a.jpg", 1, 1),
	}
	stores := map[string][]string{"azure-eu": {"a.jpg"}, "azure-us": {"a.jpg"}}

	res := runMulti(t, Config{}, traffic, stores)
	if res.Stats.MatchedURLs != 0 || res.Stats.ByReason[ReasonAmbiguous] != 2 {
		t.Fatalf("same key in two stores without rules must be ambiguous: %+v", res.Stats)
	}

	cfg := Config{Rules: []Rule{
		{Hosts: []string{"eu.example.com"}, Storage: "azure-eu"},
		{Hosts: []string{"us.example.com"}, Storage: "azure-us"},
	}}
	res = runMulti(t, cfg, traffic, stores)
	if len(res.Assets) != 2 {
		t.Fatalf("assets = %+v", res.Assets)
	}
	for _, a := range res.Assets {
		if !strings.Contains(a.URL, strings.TrimPrefix(a.StorageProvider, "azure-")) {
			t.Errorf("%s matched %s", a.URL, a.StorageProvider)
		}
	}
}

func TestPlanIndexesOnlyRelevantObjects(t *testing.T) {
	c, _ := New(Config{})
	p := c.Plan([]models.TrafficRecord{tr("https://h.example.com/p/a.jpg", 1, 1)})
	kept := 0
	for _, k := range []string{"p/a.jpg", "old/A.JPG", "p/b.jpg", "x/y/z.png"} {
		if p.Add("s", obj(k)) {
			kept++
		}
	}
	if kept != 2 || p.Indexed() != 2 {
		t.Errorf("kept %d objects, want 2 (same file name, any case)", kept)
	}
}

func TestLearnedRuleReproducesMatches(t *testing.T) {
	traffic := []models.TrafficRecord{
		tr("https://img.example.com/media/p/a.jpg", 1, 1),
		tr("https://img.example.com/media/p/b.jpg", 1, 1),
	}
	keys := []string{"p/a.jpg", "p/b.jpg"}
	res := run(t, Config{}, traffic, keys...)
	if len(res.Learned) != 1 {
		t.Fatalf("learned = %+v", res.Learned)
	}
	off := false
	pinned := run(t, Config{AutoDetect: &off, Rules: []Rule{res.Learned[0].Rule()}}, traffic, keys...)
	if pinned.Stats.MatchedURLs != 2 || pinned.Stats.ByMethod["rule"] != 2 {
		t.Fatalf("pinned rule matched %+v", pinned.Stats)
	}

	noLearn := run(t, Config{AutoDetect: &off}, traffic, keys...)
	if noLearn.Stats.MatchedURLs != 0 {
		t.Error("auto_detect: false must disable learning")
	}
}

func TestConfigValidation(t *testing.T) {
	bad := []struct {
		rule Rule
		want string
	}{
		{Rule{PathRegex: `^/(.+)$`}, "named group"},
		{Rule{PathRegex: `^/(?P<key>`}, "path_regex"},
		{Rule{PathRegex: `(?P<key>.+)`, QueryParam: "url"}, "only one"},
		{Rule{PathPrefix: "assets"}, "must start with '/'"},
		{Rule{KeyPrefix: "/media/"}, "must not start with '/'"},
		{Rule{Hosts: []string{"[bad"}}, "invalid host pattern"},
	}
	for _, b := range bad {
		err := Config{Rules: []Rule{b.rule}}.Validate()
		if err == nil || !strings.Contains(err.Error(), b.want) {
			t.Errorf("%+v: err = %v, want %q", b.rule, err, b.want)
		}
	}
}
