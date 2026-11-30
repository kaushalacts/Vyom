package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/pkg/models"
)

func openTest(t *testing.T) *DB {
	t.Helper()
	d, err := New(filepath.Join(t.TempDir(), "vyom.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func newScan(t *testing.T, d *DB, status models.ScanStatus, started time.Time) *models.ScanJob {
	t.Helper()
	s := &models.ScanJob{
		Status:    status,
		Window:    models.NewTimeWindow(started.Add(-7*24*time.Hour), started),
		StartedAt: started,
	}
	if err := d.CreateScan(context.Background(), s); err != nil {
		t.Fatalf("CreateScan: %v", err)
	}
	return s
}

func TestPragmasAndMigrations(t *testing.T) {
	d := openTest(t)
	ctx := context.Background()

	var fk int
	if err := d.q.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign_keys = %d (%v), want 1", fk, err)
	}
	var mode string
	if err := d.q.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q (%v), want wal", mode, err)
	}
	var versions int
	if err := d.q.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&versions); err != nil || versions < 2 {
		t.Errorf("applied migrations = %d (%v), want >= 2", versions, err)
	}
	// Migrate is idempotent.
	if err := d.Migrate(ctx); err != nil {
		t.Errorf("second Migrate: %v", err)
	}
}

func TestAssetsAndImpactsRoundTrip(t *testing.T) {
	d := openTest(t)
	ctx := context.Background()
	scan := newScan(t, d, models.ScanStatusRunning, time.Now().UTC())

	assets := []models.Asset{
		{URL: "https://cdn/a.jpg", StorageKey: "a.jpg", Format: "jpeg", SizeBytes: 900_000, BytesDelivered: 9e9, Requests: 10_000,
			FirstSeen: scan.Window.Start, LastSeen: scan.Window.End, ScanID: scan.ID, Width: 4000, Height: 3000},
		{URL: "https://cdn/b.png", StorageKey: "b.png", Format: "png", SizeBytes: 300_000, BytesDelivered: 3e9, Requests: 10_000,
			FirstSeen: scan.Window.Start, LastSeen: scan.Window.End, ScanID: scan.ID},
	}
	if err := d.UpsertAssetBatch(ctx, assets); err != nil {
		t.Fatalf("UpsertAssetBatch: %v", err)
	}
	if assets[0].ID == "" || assets[1].ID == "" {
		t.Fatal("UpsertAssetBatch must assign IDs in place")
	}
	got, err := d.GetAsset(ctx, assets[0].ID)
	if err != nil || got.Width != 4000 || got.StorageKey != "a.jpg" || got.LastModified.IsZero() != true {
		t.Fatalf("GetAsset = %+v, %v", got, err)
	}

	impacts := []models.AssetImpact{
		{AssetID: assets[0].ID, URL: assets[0].URL, PriorityScore: 90, PotentialSavings: 6e9, Class: models.ClassCritical,
			Reasons: []string{"big"}, ScanID: scan.ID},
		{AssetID: assets[1].ID, URL: assets[1].URL, PriorityScore: 40, PotentialSavings: 1e9, Class: models.ClassHigh, ScanID: scan.ID},
	}
	if err := d.UpsertImpactBatch(ctx, impacts); err != nil {
		t.Fatalf("UpsertImpactBatch: %v", err)
	}
	// Re-upserting updates rather than duplicating (needs the unique index).
	impacts[1].PriorityScore = 45
	if err := d.UpsertImpactBatch(ctx, impacts); err != nil {
		t.Fatalf("second UpsertImpactBatch: %v", err)
	}
	page, err := d.ListImpacts(ctx, scan.ID, models.PageRequest{})
	if err != nil {
		t.Fatalf("ListImpacts: %v", err)
	}
	if page.Page.Total != 2 || len(page.Items) != 2 || page.Items[0].PriorityScore != 90 || page.Items[1].PriorityScore != 45 {
		t.Fatalf("impacts = %+v", page)
	}
	sum, err := d.ImpactSummary(ctx, scan.ID)
	if err != nil || len(sum) != 2 || sum[0].Class != models.ClassCritical || sum[0].PotentialSavings != 6e9 || sum[1].Assets != 1 {
		t.Fatalf("ImpactSummary = %+v, %v", sum, err)
	}
	if len(page.Items[0].Reasons) != 1 {
		t.Errorf("reasons not round-tripped: %+v", page.Items[0])
	}

	// Impacts are scoped to their scan.
	other := newScan(t, d, models.ScanStatusCompleted, time.Now().UTC())
	top, err := d.TopImpacts(ctx, other.ID, 10)
	if err != nil || len(top) != 0 {
		t.Fatalf("other scan's top impacts = %v, %v", top, err)
	}

	// Foreign keys are enforced: an impact for an unknown asset fails.
	err = d.UpsertImpactBatch(ctx, []models.AssetImpact{{AssetID: "ast_missing", URL: "x", ScanID: scan.ID}})
	if err == nil {
		t.Error("impact for a missing asset should violate the foreign key")
	}
}

func TestSortIsAllowListed(t *testing.T) {
	d := openTest(t)
	ctx := context.Background()
	scan := newScan(t, d, models.ScanStatusCompleted, time.Now().UTC())

	for _, bad := range []string{"bytes_delivered; DROP TABLE assets", "(SELECT 1)", "nope"} {
		_, err := d.ListAssets(ctx, models.AssetFilter{ScanID: scan.ID}, models.PageRequest{Sort: bad})
		if !providererr.Is(err, providererr.KindConfiguration) {
			t.Errorf("sort %q: err = %v, want configuration", bad, err)
		}
		_, err = d.ListImpacts(ctx, scan.ID, models.PageRequest{Sort: bad})
		if !providererr.Is(err, providererr.KindConfiguration) {
			t.Errorf("impacts sort %q: err = %v", bad, err)
		}
		_, err = d.ListScans(ctx, models.PageRequest{Sort: bad})
		if !providererr.Is(err, providererr.KindConfiguration) {
			t.Errorf("scans sort %q: err = %v", bad, err)
		}
	}
	if _, err := d.ListAssets(ctx, models.AssetFilter{}, models.PageRequest{Sort: "requests", Order: models.SortAsc}); err != nil {
		t.Errorf("allowed sort failed: %v", err)
	}
	var n int
	if err := d.q.QueryRowContext(ctx, "SELECT COUNT(*) FROM assets").Scan(&n); err != nil {
		t.Fatalf("assets table missing after injection attempts: %v", err)
	}
}

func TestBatchInsideTx(t *testing.T) {
	d := openTest(t)
	ctx := context.Background()
	scan := newScan(t, d, models.ScanStatusRunning, time.Now().UTC())

	// Batch writers inside Tx used to dereference a nil pool.
	err := d.Tx(ctx, func(tx repository.DB) error {
		as := []models.Asset{{URL: "u", StorageKey: "k", ScanID: scan.ID, FirstSeen: scan.Window.Start, LastSeen: scan.Window.End}}
		if err := tx.UpsertAssetBatch(ctx, as); err != nil {
			return err
		}
		return tx.UpsertImpactBatch(ctx, []models.AssetImpact{{AssetID: as[0].ID, URL: "u", ScanID: scan.ID}})
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}

	// A failing Tx rolls everything back.
	boom := errors.New("boom")
	err = d.Tx(ctx, func(tx repository.DB) error {
		as := []models.Asset{{URL: "u2", StorageKey: "k2", ScanID: scan.ID, FirstSeen: scan.Window.Start, LastSeen: scan.Window.End}}
		if err := tx.UpsertAssetBatch(ctx, as); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	n, _ := d.CountAssets(ctx, models.AssetFilter{ScanID: scan.ID})
	if n != 1 {
		t.Errorf("assets after rollback = %d, want 1", n)
	}
}

func TestLatestReportableScan(t *testing.T) {
	d := openTest(t)
	ctx := context.Background()
	if _, err := d.LatestReportableScan(ctx); !providererr.Is(err, providererr.KindNotFound) {
		t.Fatalf("empty db: err = %v, want not_found", err)
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	done := newScan(t, d, models.ScanStatusCompleted, base)
	partial := newScan(t, d, models.ScanStatusPartial, base.Add(time.Hour))
	newScan(t, d, models.ScanStatusFailed, base.Add(2*time.Hour))
	newScan(t, d, models.ScanStatusRunning, base.Add(3*time.Hour))

	got, err := d.LatestReportableScan(ctx)
	if err != nil || got.ID != partial.ID {
		t.Fatalf("latest reportable = %+v, %v; want %s", got, err, partial.ID)
	}
	_ = done

	// Unfinished scans have NULL finished_at and error; reading must work.
	latest, err := d.LatestScan(ctx)
	if err != nil || latest.Status != models.ScanStatusRunning || latest.FinishedAt != nil {
		t.Fatalf("LatestScan = %+v, %v", latest, err)
	}
	if !strings.HasPrefix(latest.ID, models.PrefixScanJob) {
		t.Errorf("scan id = %q", latest.ID)
	}
}
