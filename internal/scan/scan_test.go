package scan

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/correlate"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository/sqlite"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

var window = models.NewTimeWindow(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))

type fakeCDN struct {
	recs []models.TrafficRecord
	err  error
}

func (f *fakeCDN) Name() string { return "fakecdn" }
func (f *fakeCDN) Close() error { return nil }
func (f *fakeCDN) FetchTraffic(context.Context, time.Time, time.Time) ([]models.TrafficRecord, error) {
	return f.recs, f.err
}

type fakeStore struct {
	objs    map[string][]byte
	listErr error
	onList  func()
}

func (f *fakeStore) Name() string { return "fakestore" }
func (f *fakeStore) Close() error { return nil }
func (f *fakeStore) GetMetadata(context.Context, string) (*models.ObjectMetadata, error) {
	return nil, nil
}
func (f *fakeStore) ListObjects(context.Context) ([]models.ObjectMetadata, error) {
	if f.onList != nil {
		f.onList()
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []models.ObjectMetadata
	for k, b := range f.objs {
		out = append(out, models.ObjectMetadata{Key: k, SizeBytes: int64(len(b)), ContentType: "image/jpeg", ETag: "etag-" + k})
	}
	return out, nil
}
func (f *fakeStore) Download(_ context.Context, key string, o storage.DownloadOptions) (io.ReadCloser, error) {
	b := f.objs[key]
	end := int64(len(b))
	if o.Length > 0 && o.Length < end {
		end = o.Length
	}
	return io.NopCloser(bytes.NewReader(b[:end])), nil
}

func jpegOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	// Pad so the object is "large" like a real photo.
	return append(buf.Bytes(), make([]byte, 800_000)...)
}

func tr(u string, bytes, hits int64) models.TrafficRecord {
	return models.TrafficRecord{URL: u, BytesDelivered: bytes, Requests: hits, StartTime: window.Start, EndTime: window.End, Provider: "fakecdn"}
}

func deps(t *testing.T, cdnP *fakeCDN, st *fakeStore) (Deps, *sqlite.DB) {
	t.Helper()
	db, err := sqlite.New(filepath.Join(t.TempDir(), "vyom.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c, err := correlate.New(correlate.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return Deps{
		DB: db, CDN: cdnP, CDNID: "prv_cdn", Storage: map[string]storage.Provider{"prv_store": st},
		Correlator: c, Policy: policy.Default(), Weights: policy.DefaultWeights(), Source: "test",
	}, db
}

func TestScanPersistsRankedResults(t *testing.T) {
	ctx := context.Background()
	big := jpegOf(t, 4000, 3000)
	st := &fakeStore{objs: map[string][]byte{"products/hero.jpg": big, "products/thumb.jpg": jpegOf(t, 300, 300)}}
	c := &fakeCDN{recs: []models.TrafficRecord{
		tr("https://img.example.com/products/hero.jpg", 800_000*5_000_000, 5_000_000),
		tr("https://img.example.com/products/hero.jpg?w=300", 800_000*1_000, 1_000),
		tr("https://img.example.com/products/thumb.jpg", 800_000*2_000, 2_000),
		tr("https://img.example.com/products/gone.jpg", 1_000, 10),
		tr("https://www.example.com/index.html", 9_000, 10),
	}}
	var stages []models.ScanStage
	d, db := deps(t, c, st)
	d.Progress = func(s models.ScanStage, _ string) { stages = append(stages, s) }

	job, out, err := Run(ctx, d, window)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if job.Status != models.ScanStatusCompleted || job.FinishedAt == nil || job.ProgressPct != 100 {
		t.Fatalf("job = %+v", job)
	}
	if job.Counts.Assets != 2 || job.Counts.Objects != 2 || job.Counts.TrafficRecords != 5 {
		t.Errorf("counts = %+v", job.Counts)
	}
	if job.Counts.PotentialSavings <= 0 || job.Counts.Opportunities == 0 {
		t.Errorf("no savings projected: %+v", job.Counts)
	}
	// hero.jpg alone carries >99% of traffic, so the default 99% coverage
	// target is met after probing it; thumb.jpg is not read.
	if out.Probe.Probed != 1 || out.Probe.Candidates != 1 {
		t.Errorf("probe = %+v", out.Probe)
	}
	if len(stages) < 5 {
		t.Errorf("progress stages = %v", stages)
	}

	// The stored scan reads back with the same status and counts.
	stored, err := db.LatestReportableScan(ctx)
	if err != nil || stored.ID != job.ID || stored.Counts.Assets != 2 || stored.Window.Start != window.Start {
		t.Fatalf("stored scan = %+v, %v", stored, err)
	}
	top, err := db.TopImpacts(ctx, job.ID, 10)
	if err != nil || len(top) != 2 {
		t.Fatalf("top impacts = %v, %v", top, err)
	}
	if top[0].StorageKey != "products/hero.jpg" || top[0].Requests != 5_001_000 {
		t.Errorf("top = %+v", top[0])
	}
	a, err := db.GetAsset(ctx, top[0].AssetID)
	if err != nil || a.Width != 4000 || a.Height != 3000 || a.ScanID != job.ID {
		t.Fatalf("asset = %+v, %v", a, err)
	}
	// Dimensions known: the projection includes resizing (well above the
	// ~65% a JPEG->WebP re-encode alone gives).
	if top[0].SavingsPercent < 85 {
		t.Errorf("hero savings = %.1f%%", top[0].SavingsPercent)
	}
}

func TestPartialTrafficMarksScanPartial(t *testing.T) {
	st := &fakeStore{objs: map[string][]byte{"a.jpg": jpegOf(t, 10, 10)}}
	c := &fakeCDN{
		recs: []models.TrafficRecord{tr("https://h/a.jpg", 100, 1)},
		err:  providererr.New(providererr.KindPagination, "fakecdn", "FetchTraffic", nil, providererr.WithMessage("top 25000 only")),
	}
	d, _ := deps(t, c, st)
	job, _, err := Run(context.Background(), d, window)
	if err != nil || job.Status != models.ScanStatusPartial {
		t.Fatalf("status = %s, err = %v", job.Status, err)
	}
	if len(job.Warnings) == 0 || !strings.Contains(job.Warnings[0], "top 25000") {
		t.Errorf("warnings = %v", job.Warnings)
	}
}

func TestFailureIsRecordedWithoutResults(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{listErr: providererr.New(providererr.KindAuthentication, "fakestore", "ListObjects", nil, providererr.WithMessage("key rejected"))}
	d, db := deps(t, &fakeCDN{recs: []models.TrafficRecord{tr("https://h/a.jpg", 1, 1)}}, st)
	job, _, err := Run(ctx, d, window)
	if !providererr.Is(err, providererr.KindAuthentication) {
		t.Fatalf("err = %v", err)
	}
	stored, gerr := db.GetScan(ctx, job.ID)
	if gerr != nil || stored.Status != models.ScanStatusFailed || !strings.Contains(stored.Error, "key rejected") ||
		stored.CurrentStage != models.StageFetchInventory {
		t.Fatalf("stored = %+v, %v", stored, gerr)
	}
	if _, err := db.LatestReportableScan(ctx); !providererr.Is(err, providererr.KindNotFound) {
		t.Error("a failed scan must not become the default for reports")
	}
	n, _ := db.CountAssets(ctx, models.AssetFilter{ScanID: job.ID})
	if n != 0 {
		t.Errorf("failed scan left %d assets", n)
	}
}

func TestCancelledScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st := &fakeStore{objs: map[string][]byte{"a.jpg": jpegOf(t, 10, 10)}}
	st.onList = cancel // Ctrl-C while listing
	st.listErr = context.Canceled
	d, db := deps(t, &fakeCDN{recs: []models.TrafficRecord{tr("https://h/a.jpg", 1, 1)}}, st)
	job, _, err := Run(ctx, d, window)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	stored, _ := db.GetScan(context.Background(), job.ID)
	if stored.Status != models.ScanStatusCancelled || stored.FinishedAt == nil {
		t.Fatalf("stored = %+v", stored)
	}
}

func TestRunValidatesInputs(t *testing.T) {
	d, _ := deps(t, &fakeCDN{}, &fakeStore{})
	if _, _, err := Run(context.Background(), d, models.TimeWindow{}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("empty window: %v", err)
	}
	d.Storage = nil
	if _, _, err := Run(context.Background(), d, window); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("no storage: %v", err)
	}
}

func TestRescanUsesMeasuredEncode(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{objs: map[string][]byte{"products/hero.jpg": jpegOf(t, 4000, 3000)}}
	c := &fakeCDN{recs: []models.TrafficRecord{tr("https://img.example.com/products/hero.jpg", 800_000*5_000_000, 5_000_000)}}
	d, db := deps(t, c, st)

	first, _, err := Run(ctx, d, window)
	if err != nil {
		t.Fatal(err)
	}
	// An optimize job measured this exact blob version.
	job := &models.OptimizationJob{DryRun: true, Status: models.OptStatusCompleted, ScanID: first.ID, StartedAt: time.Now().UTC()}
	if err := db.CreateOptimizationJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	size := int64(len(st.objs["products/hero.jpg"]))
	if err := db.AppendManifest(ctx, []models.ManifestEntry{{
		JobID: job.ID, StorageProvider: "prv_store", Asset: "products/hero.jpg", OriginalKey: "products/hero.jpg",
		OriginalETag: "etag-products/hero.jpg", OriginalHash: "h", OriginalFormat: "jpeg", OptimizedFormat: "webp",
		OriginalSize: size, OptimizedSize: 31_000, OriginalWidth: 4000, OriginalHeight: 3000,
		EncodedWidth: 1920, EncodedHeight: 1440, Quality: 80, SSIM: 0.994, DryRun: true,
		Operation: models.OpGenerateCopy, Status: models.ManifestStatusSuccess, Timestamp: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}

	second, out, err := Run(ctx, d, window)
	if err != nil {
		t.Fatal(err)
	}
	if second.Counts.MeasuredAssets != 1 || second.Counts.CalibrationSamples != 1 || len(out.Calibration) != 1 {
		t.Fatalf("counts = %+v, calibration = %+v", second.Counts, out.Calibration)
	}
	top, _ := db.TopImpacts(ctx, second.ID, 1)
	if len(top) != 1 || top[0].EstimatedOptimizedSize != 31_000 || !strings.Contains(strings.Join(top[0].Reasons, "|"), job.ID) {
		t.Fatalf("impact = %+v", top)
	}

	// --no-calibration ignores it.
	d.NoCalibration = true
	third, _, _ := Run(ctx, d, window)
	if third.Counts.MeasuredAssets != 0 {
		t.Errorf("NoCalibration still used measurements: %+v", third.Counts)
	}
}
