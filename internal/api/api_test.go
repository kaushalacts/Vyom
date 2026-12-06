package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/kaushalacts/vyom/internal/auth"
	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/metrics"
	"github.com/kaushalacts/vyom/internal/optimizer"
	"github.com/kaushalacts/vyom/internal/optimizer/imgopt"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository/sqlite"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

// --- fakes -----------------------------------------------------------------

type fakeCDN struct {
	recs  []models.TrafficRecord
	block chan struct{} // when set, FetchTraffic waits for it or ctx
}

func (f *fakeCDN) Name() string { return "fakecdn" }
func (f *fakeCDN) Close() error { return nil }
func (f *fakeCDN) FetchTraffic(ctx context.Context, start, end time.Time) ([]models.TrafficRecord, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out := append([]models.TrafficRecord(nil), f.recs...)
	for i := range out {
		out[i].StartTime, out[i].EndTime = start, end
	}
	return out, nil
}

type memStore struct {
	mu   sync.Mutex
	n    int
	objs map[string][]byte
	tags map[string]string
}

func (m *memStore) Name() string { return "mem" }
func (m *memStore) Close() error { return nil }
func (m *memStore) put(k string, b []byte) {
	m.n++
	m.objs[k], m.tags[k] = b, fmt.Sprintf("e%d", m.n)
}
func (m *memStore) ListObjects(context.Context) ([]models.ObjectMetadata, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []models.ObjectMetadata
	for k, b := range m.objs {
		out = append(out, models.ObjectMetadata{Key: k, SizeBytes: int64(len(b)), ContentType: "image/jpeg", ETag: m.tags[k]})
	}
	return out, nil
}
func (m *memStore) GetMetadata(_ context.Context, k string) (*models.ObjectMetadata, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[k]
	if !ok {
		return nil, providererr.NotFound("mem", "GetMetadata", k)
	}
	return &models.ObjectMetadata{Key: k, SizeBytes: int64(len(b)), ETag: m.tags[k]}, nil
}
func (m *memStore) Download(_ context.Context, k string, o storage.DownloadOptions) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[k]
	if !ok {
		return nil, providererr.NotFound("mem", "Download", k)
	}
	if o.Length > 0 && o.Length < int64(len(b)) {
		b = b[:o.Length]
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
func (m *memStore) Put(_ context.Context, k string, r io.Reader, _ int64, _ storage.PutOptions) (*models.ObjectMetadata, error) {
	data, _ := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objs[k]; ok {
		return nil, providererr.New(providererr.KindConflict, "mem", "Put", nil, providererr.WithMessage("exists"))
	}
	m.put(k, data)
	return &models.ObjectMetadata{Key: k, ETag: m.tags[k]}, nil
}
func (m *memStore) DeleteIfMatch(_ context.Context, k, etag string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objs[k]; !ok {
		return providererr.NotFound("mem", "Delete", k)
	}
	if m.tags[k] != etag {
		return providererr.New(providererr.KindConflict, "mem", "Delete", nil, providererr.WithMessage("changed"))
	}
	delete(m.objs, k)
	return nil
}
func (m *memStore) has(k string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objs[k]
	return ok
}

type fakeOpener struct {
	cdn   *fakeCDN
	store *memStore
}

func (o fakeOpener) CDN(context.Context, models.ProviderConfig) (cdn.Provider, error) {
	return o.cdn, nil
}
func (o fakeOpener) Storage(context.Context, models.ProviderConfig) (storage.Provider, error) {
	return o.store, nil
}
func (o fakeOpener) Optimizer(ctx context.Context) (optimizer.Optimizer, error) {
	return imgopt.New(ctx, optimizer.DefaultOptions())
}

func photo(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := 128 + 60*math.Sin(float64(x)/90) + 40*math.Cos(float64(y)/70)
			img.Set(x, y, color.RGBA{uint8(v), uint8(255 - v), uint8(v / 2), 255})
		}
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, img, &jpeg.Options{Quality: 92})
	return b.Bytes()
}

// --- harness ---------------------------------------------------------------

type env struct {
	t      *testing.T
	url    string
	api    *Server
	db     *sqlite.DB
	cdn    *fakeCDN
	store  *memStore
	tokens map[string]string // scope -> secret
	cdnID  string
	stID   string
}

func newEnv(t *testing.T, authMode string) *env {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.New(filepath.Join(t.TempDir(), "vyom.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	store := &memStore{objs: map[string][]byte{}, tags: map[string]string{}}
	store.put("p/hero.jpg", photo(t, 2000, 1000))
	store.put("p/banner.jpg", photo(t, 1200, 600))
	f := &fakeCDN{recs: []models.TrafficRecord{
		{URL: "https://img.example.com/p/hero.jpg", Requests: 5_000_000, BytesDelivered: 5_000_000 * 600_000, Provider: "fakecdn"},
		{URL: "https://img.example.com/p/banner.jpg", Requests: 2_000_000, BytesDelivered: 2_000_000 * 300_000, Provider: "fakecdn"},
	}}
	cdnCfg := models.ProviderConfig{Kind: models.KindCDN, Type: models.ProviderAkamai, Name: "cdn", Enabled: true}
	stCfg := models.ProviderConfig{Kind: models.KindStorage, Type: models.ProviderAzureBlob, Name: "st", Enabled: true}
	_ = db.UpsertProvider(ctx, &cdnCfg)
	_ = db.UpsertProvider(ctx, &stCfg)

	cfg := config.Default()
	cfg.Server.Auth = authMode
	cfg.Providers.CDN.ID, cfg.Providers.Storage.ID = cdnCfg.ID, stCfg.ID
	s := New(Options{DB: db, Config: cfg, Opener: fakeOpener{cdn: f, store: store}, Metrics: metrics.New(db)})
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		hs.Close()
		_ = s.Close(context.Background())
	})

	e := &env{t: t, url: hs.URL, api: s, db: db, cdn: f, store: store, tokens: map[string]string{}, cdnID: cdnCfg.ID, stID: stCfg.ID}
	for _, sc := range models.Scopes() {
		secret, _, err := auth.Create(ctx, db, sc+"-token", []string{sc}, 0, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		e.tokens[sc] = secret
	}
	return e
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (r resp) json() map[string]any {
	var m map[string]any
	_ = json.Unmarshal(r.body, &m)
	return m
}

func (e *env) do(method, path, scope string, body any) resp {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		js, _ := json.Marshal(b)
		rd = bytes.NewReader(js)
	}
	req, _ := http.NewRequest(method, e.url+path, rd)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if scope != "" {
		tok := e.tokens[scope]
		if tok == "" {
			tok = scope // a literal token value
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, header: res.Header, body: b}
}

// wait polls a job URL until its status is terminal.
func (e *env) wait(path string) map[string]any {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		m := e.do("GET", path, models.ScopeRead, nil).json()
		switch m["status"] {
		case "completed", "partial", "failed", "cancelled", "rolled_back":
			return m
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.t.Fatalf("%s did not finish", path)
	return nil
}

// --- tests -----------------------------------------------------------------

func TestPublicEndpointsAndAuthentication(t *testing.T) {
	e := newEnv(t, "token")
	for _, p := range []string{"/api/v1/health", "/api/v1/version", "/api/v1/openapi.yaml"} {
		if r := e.do("GET", p, "", nil); r.status != 200 {
			t.Errorf("%s = %d", p, r.status)
		}
	}

	r := e.do("GET", "/api/v1/scans", "", nil)
	if r.status != 401 || r.header.Get("WWW-Authenticate") == "" {
		t.Fatalf("no token: %d %v", r.status, r.header)
	}
	if kind := r.json()["error"].(map[string]any)["kind"]; kind != "authentication" {
		t.Errorf("error envelope = %s", r.body)
	}
	for _, bad := range []string{"vyom_" + strings.Repeat("A", 43), "not-a-token", e.tokens[models.ScopeRead] + "x"} {
		if r := e.do("GET", "/api/v1/scans", bad, nil); r.status != 401 {
			t.Errorf("token %q: %d", bad, r.status)
		}
	}
	r = e.do("GET", "/api/v1/scans", models.ScopeRead, nil)
	if r.status != 200 {
		t.Fatalf("read token: %d %s", r.status, r.body)
	}
	if me := e.do("GET", "/api/v1/me", models.ScopeScan, nil).json(); me["name"] != "scan-token" ||
		me["can"].(map[string]any)["apply"] != false || me["can"].(map[string]any)["scan"] != true {
		t.Errorf("me = %v", me)
	}
	for k, v := range map[string]string{"X-Content-Type-Options": "nosniff", "Cache-Control": "no-store", "X-Frame-Options": "DENY"} {
		if r.header.Get(k) != v {
			t.Errorf("header %s = %q", k, r.header.Get(k))
		}
	}

	// Revocation takes effect immediately; last use is recorded.
	toks, _ := e.db.ListTokens(context.Background())
	var readID string
	for _, tk := range toks {
		if tk.Name == "read-token" {
			readID = tk.ID
			if tk.LastUsedAt == nil {
				t.Error("last_used_at not recorded")
			}
		}
	}
	_ = e.db.RevokeToken(context.Background(), readID, time.Now())
	if r := e.do("GET", "/api/v1/scans", models.ScopeRead, nil); r.status != 401 {
		t.Errorf("revoked token: %d", r.status)
	}
}

func TestScopesAreEnforced(t *testing.T) {
	e := newEnv(t, "token")
	cases := []struct {
		method, path, scope string
		body                any
		want                int
	}{
		{"POST", "/api/v1/scans", models.ScopeRead, map[string]any{}, 403},
		{"POST", "/api/v1/optimizations", models.ScopeScan, map[string]any{"apply": true}, 403},
		{"POST", "/api/v1/optimizations/opt_x/rollback", models.ScopeScan, nil, 403},
		{"POST", "/api/v1/providers", models.ScopeApply, map[string]any{}, 403},
		{"PUT", "/api/v1/policies/x", models.ScopeApply, map[string]any{}, 403},
		{"DELETE", "/api/v1/providers/" + e.stID, models.ScopeApply, nil, 403},
		{"GET", "/api/v1/scans", models.ScopeAdmin, nil, 200},
	}
	for _, c := range cases {
		if r := e.do(c.method, c.path, c.scope, c.body); r.status != c.want {
			t.Errorf("%s %s with %s: %d, want %d (%s)", c.method, c.path, c.scope, r.status, c.want, r.body)
		}
	}
}

func TestScanOptimizeApplyRollbackOverHTTP(t *testing.T) {
	e := newEnv(t, "token")

	r := e.do("POST", "/api/v1/scans", models.ScopeScan, map[string]any{"from": "2026-11-01", "to": "2026-11-29"})
	if r.status != 202 || !strings.HasPrefix(r.header.Get("Location"), "/api/v1/scans/scn_") {
		t.Fatalf("start scan: %d %s %v", r.status, r.body, r.header)
	}
	sc := e.wait(r.header.Get("Location"))
	if sc["status"] != "completed" || sc["source"] != "api" {
		t.Fatalf("scan = %v", sc)
	}

	var top []map[string]any
	_ = json.Unmarshal(e.do("GET", "/api/v1/impacts/top?limit=5", models.ScopeRead, nil).body, &top)
	if len(top) != 2 || top[0]["storage_key"] != "p/hero.jpg" {
		t.Fatalf("top impacts = %v", top)
	}
	if r := e.do("GET", "/api/v1/report?format=csv", models.ScopeRead, nil); r.status != 200 ||
		!strings.HasPrefix(r.header.Get("Content-Type"), "text/csv") || !bytes.Contains(r.body, []byte("p/hero.jpg")) {
		t.Errorf("csv report: %d %v", r.status, r.header)
	}

	// Dry run with the scan scope: nothing written.
	r = e.do("POST", "/api/v1/optimizations", models.ScopeScan, map[string]any{"limit": 5})
	if r.status != 202 {
		t.Fatalf("dry run: %d %s", r.status, r.body)
	}
	dry := e.wait(r.header.Get("Location"))
	if dry["dry_run"] != true || dry["status"] != "completed" || e.store.has("p/hero.webp") {
		t.Fatalf("dry run = %v", dry)
	}

	// Apply with the apply scope.
	r = e.do("POST", "/api/v1/optimizations", models.ScopeApply, map[string]any{"limit": 5, "apply": true})
	if r.status != 202 {
		t.Fatalf("apply: %d %s", r.status, r.body)
	}
	applied := e.wait(r.header.Get("Location"))
	if applied["dry_run"] != false || !e.store.has("p/hero.webp") || !e.store.has("p/banner.webp") {
		t.Fatalf("apply = %v", applied)
	}
	jobID := applied["id"].(string)
	var manifest []map[string]any
	_ = json.Unmarshal(e.do("GET", "/api/v1/optimizations/"+jobID+"/manifest", models.ScopeRead, nil).body, &manifest)
	if len(manifest) != 2 || manifest[0]["optimized_etag"] == "" {
		t.Fatalf("manifest = %v", manifest)
	}

	r = e.do("POST", "/api/v1/optimizations/"+jobID+"/rollback", models.ScopeApply, nil)
	if r.status != 200 || e.store.has("p/hero.webp") || !e.store.has("p/hero.jpg") {
		t.Fatalf("rollback: %d %s", r.status, r.body)
	}
	if rb := r.json()["rollback"].(map[string]any); rb["deleted"].(float64) != 2 {
		t.Errorf("rollback = %v", rb)
	}

	if r := e.do("GET", "/api/v1/calibration", models.ScopeRead, nil); r.status != 200 || r.json()["samples"].(float64) < 2 {
		t.Errorf("calibration: %d %s", r.status, r.body)
	}
}

func TestOneScanAtATimeAndShutdownCancels(t *testing.T) {
	e := newEnv(t, "token")
	e.cdn.block = make(chan struct{})

	r := e.do("POST", "/api/v1/scans", models.ScopeScan, map[string]any{})
	if r.status != 202 {
		t.Fatalf("first scan: %d %s", r.status, r.body)
	}
	loc := r.header.Get("Location")
	if r := e.do("POST", "/api/v1/scans", models.ScopeScan, map[string]any{}); r.status != 409 {
		t.Fatalf("second scan: %d, want 409", r.status)
	}

	// Shutting down cancels the running scan and records it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.api.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.wait(loc); got["status"] != "cancelled" {
		t.Fatalf("after shutdown: %v", got)
	}
	if r := e.do("POST", "/api/v1/scans", models.ScopeScan, map[string]any{}); r.status != 503 {
		t.Errorf("scan after shutdown: %d, want 503", r.status)
	}
}

func TestAdminValidation(t *testing.T) {
	e := newEnv(t, "token")
	admin := models.ScopeAdmin
	good := map[string]any{"kind": "storage", "type": "azure_blob", "name": "eu",
		"options": map[string]string{"account": "acct01", "container": "img"}, "credentials": map[string]string{"sas_token_env": "VYOM_EU_SAS"}}

	secretPasted := map[string]any{"kind": "storage", "type": "azure_blob", "name": "eu",
		"options": map[string]string{"account": "acct01", "container": "img"}, "credentials": map[string]string{"account_key_env": "ZmFrZS1rZXk+/w=="}}
	if r := e.do("POST", "/api/v1/providers", admin, secretPasted); r.status != 400 || !bytes.Contains(r.body, []byte("NAME of an environment variable")) {
		t.Errorf("secret value: %d %s", r.status, r.body)
	}
	unbuilt := map[string]any{"kind": "cdn", "type": "cloudfront", "name": "cf"}
	if r := e.do("POST", "/api/v1/providers", admin, unbuilt); r.status != 400 || !bytes.Contains(r.body, []byte("not supported yet")) {
		t.Errorf("unimplemented type: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/providers", admin, `{"kind":"storage","typo":1}`); r.status != 400 {
		t.Errorf("unknown field: %d", r.status)
	}
	if r := e.do("POST", "/api/v1/providers", admin, `{"kind":"storage"} {}`); r.status != 400 {
		t.Errorf("trailing data: %d", r.status)
	}
	big := `{"name":"` + strings.Repeat("x", maxBodyBytes) + `"}`
	if r := e.do("POST", "/api/v1/providers", admin, big); r.status != 413 {
		t.Errorf("oversized body: %d", r.status)
	}
	req, _ := http.NewRequest("POST", e.url+"/api/v1/providers", strings.NewReader("kind=storage"))
	req.Header.Set("Authorization", "Bearer "+e.tokens[admin])
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 415 {
		t.Errorf("form body: %d, want 415", res.StatusCode)
	}

	r := e.do("POST", "/api/v1/providers", admin, good)
	if r.status != 201 || !strings.HasPrefix(r.header.Get("Location"), "/api/v1/providers/prv_") {
		t.Fatalf("create provider: %d %s", r.status, r.body)
	}
	loc := r.header.Get("Location")
	if r := e.do("DELETE", loc, admin, nil); r.status != 204 {
		t.Errorf("delete: %d", r.status)
	}
	if r := e.do("GET", loc, models.ScopeRead, nil); r.status != 404 {
		t.Errorf("after delete: %d", r.status)
	}

	pol := map[string]any{"version": "1", "images": map[string]any{"target_format": "webp", "quality": 75, "minimum_ssim": 0.96}}
	if r := e.do("PUT", "/api/v1/policies/strict", admin, pol); r.status != 200 || r.json()["name"] != "strict" {
		t.Errorf("put policy: %d %s", r.status, r.body)
	}
	pol["images"].(map[string]any)["quality"] = 500
	if r := e.do("PUT", "/api/v1/policies/strict", admin, pol); r.status != 400 {
		t.Errorf("invalid policy: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/api/v1/policies/strict", admin, map[string]any{"name": "other"}); r.status != 400 {
		t.Errorf("name mismatch: %d", r.status)
	}
	if r := e.do("DELETE", "/api/v1/policies/strict", admin, nil); r.status != 204 {
		t.Errorf("delete policy: %d", r.status)
	}

	if r := e.do("GET", "/api/v1/assets?sort=id%3BDROP%20TABLE%20assets", models.ScopeRead, nil); r.status != 400 && r.status != 404 {
		t.Errorf("sort injection: %d", r.status)
	}
	if r := e.do("GET", "/api/v1/scans?sort=x%3BDROP", models.ScopeRead, nil); r.status != 400 {
		t.Errorf("scan sort injection: %d", r.status)
	}
}

func TestOpenReadMode(t *testing.T) {
	e := newEnv(t, "none")
	if r := e.do("GET", "/api/v1/scans", "", nil); r.status != 200 {
		t.Errorf("anonymous read: %d", r.status)
	}
	if r := e.do("POST", "/api/v1/scans", "", map[string]any{}); r.status != 403 {
		t.Errorf("anonymous write: %d, want 403", r.status)
	}
	if r := e.do("GET", "/api/v1/scans", "vyom_bogusbogusbogusbogusbogus", nil); r.status != 401 {
		t.Errorf("a presented bad token must still fail: %d", r.status)
	}
	if r := e.do("POST", "/api/v1/providers/"+e.stID+"/check", models.ScopeScan, nil); r.status != 200 {
		t.Errorf("token still works in open mode: %d", r.status)
	}
}

// TestOpenAPIMatchesRoutes keeps the published document honest.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openAPISpec, &spec); err != nil {
		t.Fatalf("openapi.yaml: %v", err)
	}
	documented := map[string]bool{}
	for path, ops := range spec.Paths {
		for m := range ops {
			documented[strings.ToUpper(m)+" "+path] = true
		}
	}
	routed := map[string]bool{}
	h := New(Options{Config: config.Default()}).Handler().(chi.Routes)
	_ = chi.Walk(h, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/api/") { // the dashboard's routes are not API
			routed[method+" "+strings.TrimSuffix(route, "/")] = true
		}
		return nil
	})
	var missing, extra []string
	for k := range routed {
		if !documented[k] {
			missing = append(missing, k)
		}
	}
	for k := range documented {
		if !routed[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("undocumented routes: %v\ndocumented but not routed: %v", missing, extra)
	}
}

func TestMetrics(t *testing.T) {
	e := newEnv(t, "token")
	if r := e.do("GET", "/metrics", "", nil); r.status != 401 {
		t.Fatalf("/metrics without a token: %d", r.status)
	}
	r := e.do("POST", "/api/v1/scans", models.ScopeScan, map[string]any{})
	if r.status != 202 {
		t.Fatalf("scan: %d %s", r.status, r.body)
	}
	e.wait(r.header.Get("Location"))
	e.do("GET", "/api/v1/scans/scn_nope", models.ScopeRead, nil)
	e.do("GET", "/no/such/path/"+strings.Repeat("x", 20), models.ScopeRead, nil)

	// The job's metrics are recorded when its goroutine returns, just after
	// the scan record turns terminal; poll briefly.
	var body string
	for i := 0; i < 50; i++ {
		body = string(e.do("GET", "/metrics", models.ScopeRead, nil).body)
		if strings.Contains(body, `vyom_jobs_total{kind="scan",outcome="succeeded"} 1`) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, want := range []string{
		`vyom_jobs_total{kind="scan",outcome="succeeded"} 1`,
		`vyom_jobs_running{kind="scan"} 0`,
		`vyom_http_requests_total{code="202",method="POST",route="/api/v1/scans"} 1`,
		`vyom_http_requests_total{code="404",method="GET",route="/api/v1/scans/{id}"} 1`,
		`route="unmatched"`,
		`vyom_latest_scan_bytes{kind="potential_savings"}`,
		`vyom_latest_scan_assets{kind="matched"} 2`,
		`vyom_latest_scan_partial 0`,
		`vyom_build_info{`,
		`go_goroutines`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
	if strings.Contains(body, "scn_nope") || strings.Contains(body, "/no/such/path") {
		t.Error("raw paths leaked into metric labels")
	}
}
