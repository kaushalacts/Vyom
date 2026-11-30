package optimize

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/optimizer"
	"github.com/kaushalacts/vyom/internal/optimizer/imgopt"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository/sqlite"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

// memStore is an in-memory storage provider with create-only writes and
// ETag-conditional deletes.
type memStore struct {
	mu   sync.Mutex
	n    int
	objs map[string]*memObj
}

type memObj struct {
	data        []byte
	etag        string
	contentType string
	meta        map[string]string
}

func newStore() *memStore { return &memStore{objs: map[string]*memObj{}} }

func (m *memStore) set(key string, data []byte) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	o := &memObj{data: data, etag: fmt.Sprintf("etag-%d", m.n), contentType: "image/jpeg"}
	m.objs[key] = o
	return o.etag
}

func (m *memStore) get(key string) *memObj {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.objs[key]
}

func (m *memStore) Name() string { return "mem" }
func (m *memStore) Close() error { return nil }
func (m *memStore) ListObjects(context.Context) ([]models.ObjectMetadata, error) {
	return nil, nil
}
func (m *memStore) GetMetadata(_ context.Context, key string) (*models.ObjectMetadata, error) {
	o := m.get(key)
	if o == nil {
		return nil, providererr.NotFound("mem", "GetMetadata", key)
	}
	return &models.ObjectMetadata{Key: key, ETag: o.etag, SizeBytes: int64(len(o.data))}, nil
}
func (m *memStore) Download(_ context.Context, key string, _ storage.DownloadOptions) (io.ReadCloser, error) {
	o := m.get(key)
	if o == nil {
		return nil, providererr.NotFound("mem", "Download", key)
	}
	return io.NopCloser(bytes.NewReader(o.data)), nil
}
func (m *memStore) Put(_ context.Context, key string, r io.Reader, size int64, opts storage.PutOptions) (*models.ObjectMetadata, error) {
	data, _ := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.objs[key]; exists && !opts.Overwrite {
		return nil, providererr.New(providererr.KindConflict, "mem", "Put", nil, providererr.WithMessage("exists"))
	}
	m.n++
	o := &memObj{data: data, etag: fmt.Sprintf("etag-%d", m.n), contentType: opts.ContentType, meta: opts.Metadata}
	m.objs[key] = o
	return &models.ObjectMetadata{Key: key, ETag: o.etag, SizeBytes: size}, nil
}
func (m *memStore) DeleteIfMatch(_ context.Context, key, etag string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[key]
	switch {
	case !ok:
		return providererr.NotFound("mem", "Delete", key)
	case o.etag != etag:
		return providererr.New(providererr.KindConflict, "mem", "Delete", nil, providererr.WithMessage("changed"))
	}
	delete(m.objs, key)
	return nil
}

func photoJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := 128 + 60*math.Sin(float64(x)/90) + 40*math.Cos(float64(y)/70)
			img.Set(x, y, color.RGBA{uint8(v), uint8(255 - v), uint8(v / 2), 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type fixture struct {
	db    *sqlite.DB
	store *memStore
	scan  *models.ScanJob
	deps  Deps
}

// setup stores a completed scan whose impacts reference the given keys, in
// priority order. The store holds JPEGs for each key.
func setup(t *testing.T, keys ...string) *fixture {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.New(filepath.Join(t.TempDir(), "vyom.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := newStore()
	win := models.NewTimeWindow(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
	scan := &models.ScanJob{Status: models.ScanStatusRunning, Window: win, StartedAt: time.Now().UTC()}
	if err := db.CreateScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	var assets []models.Asset
	for _, k := range keys {
		data := photoJPEG(t, 2000, 1000)
		etag := st.set(k, data)
		assets = append(assets, models.Asset{URL: "https://cdn/" + k, StorageKey: k, StorageProvider: "prv_s", Format: "jpeg",
			SizeBytes: int64(len(data)), ETag: etag, FirstSeen: win.Start, LastSeen: win.End, ScanID: scan.ID})
	}
	if err := db.UpsertAssetBatch(ctx, assets); err != nil {
		t.Fatal(err)
	}
	var imps []models.AssetImpact
	for i, a := range assets {
		imps = append(imps, models.AssetImpact{AssetID: a.ID, URL: a.URL, StorageKey: a.StorageKey, Requests: 1_000_000,
			CurrentBytes: 1_000_000 * a.SizeBytes, PotentialSavings: 1_000, PriorityScore: float64(100 - i),
			Class: models.ClassHigh, ScanID: scan.ID})
	}
	if err := db.UpsertImpactBatch(ctx, imps); err != nil {
		t.Fatal(err)
	}
	scan.Status = models.ScanStatusCompleted
	if err := db.UpdateScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	opt, _ := imgopt.New(ctx, optimizer.DefaultOptions())
	return &fixture{db: db, store: st, scan: scan, deps: Deps{
		DB: db, Storage: map[string]storage.Provider{"prv_s": st}, Optimizer: opt, Policy: policy.Default(),
	}}
}

func TestDryRunWritesNothing(t *testing.T) {
	f := setup(t, "products/a.jpg", "products/b.jpg")
	job, entries, err := Run(context.Background(), f.deps, Options{Limit: 10})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !job.DryRun || job.Status != models.OptStatusCompleted || job.Counts.Candidates != 2 || job.Counts.Written != 0 {
		t.Fatalf("job = %+v", job)
	}
	if len(f.store.objs) != 2 {
		t.Fatalf("dry run wrote objects: %d in store", len(f.store.objs))
	}
	for _, e := range entries {
		if !e.DryRun || e.OptimizedKey == "" || e.OptimizedETag != "" || e.SSIM < 0.95 || e.EncodedWidth != 1920 {
			t.Errorf("entry = %+v", e)
		}
	}
	stored, _ := f.db.GetManifest(context.Background(), job.ID)
	if len(stored) != 2 {
		t.Errorf("manifest rows = %d", len(stored))
	}
}

func TestApplyWritesCopiesAndRollbackRemovesThem(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "products/a.jpg", "products/b.jpg", "products/c.jpg")
	origA := f.store.get("products/a.jpg").data

	var seen int
	f.deps.Progress = func(models.ManifestEntry) { seen++ }
	job, entries, err := Run(ctx, f.deps, Options{Limit: 10, Apply: true, CacheControl: "public, max-age=31536000"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if job.DryRun || job.Status != models.OptStatusCompleted || job.Counts.Written != 3 || seen != 3 {
		t.Fatalf("job = %+v (progress %d)", job, seen)
	}
	c := job.Counts
	if c.BytesSaved <= 0 || c.DeliveredBytesAfter >= c.DeliveredBytesBefore {
		t.Errorf("counts = %+v", c)
	}
	copyA := f.store.get("products/a.webp")
	if copyA == nil || copyA.contentType != "image/webp" || copyA.meta["vyom_source_key"] != "products%2Fa.jpg" || copyA.meta["vyom_job"] != job.ID {
		t.Fatalf("copy = %+v", copyA)
	}
	if !bytes.Equal(f.store.get("products/a.jpg").data, origA) {
		t.Fatal("original modified")
	}
	for _, e := range entries {
		if e.OptimizedETag == "" || e.StorageProvider != "prv_s" || e.AssetID == "" {
			t.Errorf("entry missing rollback data: %+v", e)
		}
	}

	// Someone edits one copy after Vyom wrote it: rollback must keep it.
	f.store.set("products/c.webp", []byte("hand-edited"))

	job, res, err := Rollback(ctx, f.deps, job.ID)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if res.Deleted != 2 || res.KeptModified != 1 || job.Status == models.OptStatusRolledBack || job.Error == "" {
		t.Fatalf("rollback = %+v, job = %+v", res, job)
	}
	if f.store.get("products/a.webp") != nil || f.store.get("products/c.webp") == nil {
		t.Fatal("wrong copies deleted")
	}
	for _, k := range []string{"products/a.jpg", "products/b.jpg", "products/c.jpg"} {
		if f.store.get(k) == nil {
			t.Fatalf("original %s deleted", k)
		}
	}
	m, _ := f.db.GetManifest(ctx, job.ID)
	if len(m) != 6 { // 3 generate-copy + 3 delete-copy
		t.Errorf("manifest rows = %d, want 6", len(m))
	}

	// A second rollback finds the deleted copies gone, keeps the edited one.
	_, res, _ = Rollback(ctx, f.deps, job.ID)
	if res.AlreadyGone != 2 || res.KeptModified != 1 || res.Deleted != 0 {
		t.Errorf("second rollback = %+v", res)
	}
}

func TestSkipsChangedMissingRejectedAndExisting(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "changed.jpg", "missing.jpg", "exists.jpg", "ok.jpg")
	f.store.set("changed.jpg", photoJPEG(t, 2000, 1000)) // new ETag after the scan
	delete(f.store.objs, "missing.jpg")
	f.store.set("exists.webp", []byte("someone else's file"))

	job, entries, err := Run(ctx, f.deps, Options{Limit: 10, Apply: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	reasons := map[string]string{}
	for _, e := range entries {
		reasons[e.Asset] = string(e.Status) + ": " + e.Reason
	}
	want := map[string]string{
		"changed.jpg": "changed since the scan", "missing.jpg": "no longer exists",
		"exists.jpg": "already exists", "ok.jpg": "success",
	}
	for k, w := range want {
		if !strings.Contains(reasons[k], w) {
			t.Errorf("%s: %q, want %q", k, reasons[k], w)
		}
	}
	if string(f.store.get("exists.webp").data) != "someone else's file" {
		t.Fatal("existing object was overwritten")
	}
	if job.Counts.Written != 1 || job.Counts.Skipped != 3 || job.Status != models.OptStatusCompleted {
		t.Errorf("job = %+v", job)
	}

	// Quality gate rejection.
	f2 := setup(t, "q.jpg")
	f2.deps.Policy.Images.MinimumSSIM = 0.99999
	job2, e2, err := Run(ctx, f2.deps, Options{Apply: true})
	if err != nil || len(e2) != 1 || !strings.HasPrefix(e2[0].Reason, rejectedPrefix) || job2.Counts.Rejected != 1 || e2[0].SSIM == 0 {
		t.Fatalf("rejection: %+v, %+v, %v", job2, e2, err)
	}
	if f2.store.get("q.webp") != nil {
		t.Fatal("rejected candidate was written")
	}
}

func TestSelection(t *testing.T) {
	f := setup(t, "a.jpg", "b.jpg", "c.jpg")
	_, e, err := Run(context.Background(), f.deps, Options{Limit: 2})
	if err != nil || len(e) != 2 {
		t.Fatalf("limit: %d entries, %v", len(e), err)
	}
	_, e, err = Run(context.Background(), f.deps, Options{Keys: []string{"c.jpg"}})
	if err != nil || len(e) != 1 || e[0].Asset != "c.jpg" {
		t.Fatalf("keys: %+v, %v", e, err)
	}
	if _, _, err := Run(context.Background(), f.deps, Options{KeyTemplate: "static/{ext}"}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("bad template: %v", err)
	}
	if _, _, err := Run(context.Background(), f.deps, Options{ScanID: "scn_nope"}); !providererr.Is(err, providererr.KindNotFound) {
		t.Errorf("unknown scan: %v", err)
	}
}

func TestRollbackRefusesDryRun(t *testing.T) {
	f := setup(t, "a.jpg")
	job, _, _ := Run(context.Background(), f.deps, Options{})
	if _, _, err := Rollback(context.Background(), f.deps, job.ID); !providererr.Is(err, providererr.KindConfiguration) {
		t.Fatalf("err = %v", err)
	}
}

func TestOutputKey(t *testing.T) {
	cases := []struct{ tmpl, key, format, want string }{
		{DefaultKeyTemplate, "products/hero.jpg", "webp", "products/hero.webp"},
		{DefaultKeyTemplate, "hero.JPG", "webp", "hero.webp"},
		{DefaultKeyTemplate, "products/hero.jpg", "jpeg", "products/hero.optimized.jpg"},
		{DefaultKeyTemplate, "a/b.jpeg", "jpeg", "a/b.optimized.jpeg"},
		{"optimized/{key}.{ext}", "products/hero.jpg", "webp", "optimized/products/hero.jpg.webp"},
		{"{dir}{name}.{ext}", "noext", "webp", "noext.webp"},
	}
	for _, c := range cases {
		got, err := OutputKey(c.tmpl, c.key, c.format)
		if err != nil || got != c.want {
			t.Errorf("OutputKey(%q, %q, %q) = %q, %v; want %q", c.tmpl, c.key, c.format, got, err, c.want)
		}
	}
	if _, err := OutputKey("{key}", "a.jpg", "jpeg"); err != nil {
		t.Errorf("{key} with same format should fall back to .optimized: %v", err)
	}
	for _, bad := range []string{"static/{ext}", "../{name}.{ext}"} {
		if ValidateKeyTemplate(bad) == nil {
			t.Errorf("template %q accepted", bad)
		}
	}
}
