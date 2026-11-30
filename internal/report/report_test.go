package report

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository/sqlite"
	"github.com/kaushalacts/vyom/pkg/models"
)

var win = models.NewTimeWindow(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC))

func seed(t *testing.T) (*sqlite.DB, *models.ScanJob) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.New(filepath.Join(t.TempDir(), "vyom.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	done := time.Date(2026, 11, 16, 1, 0, 0, 0, time.UTC)
	scan := &models.ScanJob{Status: models.ScanStatusRunning, Window: win, PolicyName: "default", StartedAt: done.Add(-time.Hour)}
	if err := db.CreateScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	assets := []models.Asset{
		{URL: "https://img.example.com/hero.jpg", StorageKey: "hero.jpg", Format: "jpeg", SizeBytes: 912_000, Width: 4000, Height: 3000,
			Requests: 5_000_000, BytesDelivered: 4_560_000_000_000, FirstSeen: win.Start, LastSeen: win.End, ScanID: scan.ID},
		{URL: "=HYPERLINK(\"http://evil\")", StorageKey: "@evil.png", Format: "png", SizeBytes: 1000,
			Requests: 10, BytesDelivered: 10_000, FirstSeen: win.Start, LastSeen: win.End, ScanID: scan.ID},
	}
	if err := db.UpsertAssetBatch(ctx, assets); err != nil {
		t.Fatal(err)
	}
	impacts := []models.AssetImpact{
		{AssetID: assets[0].ID, URL: assets[0].URL, StorageKey: "hero.jpg", Requests: 5_000_000, CurrentBytes: 4_560_000_000_000,
			ProjectedBytes: 460_000_000_000, PotentialSavings: 4_100_000_000_000, SavingsPercent: 89.9, PriorityScore: 99.5,
			Class: models.ClassCritical, Reasons: []string{"recommendation: optimize (re-encode to webp)"}, ScanID: scan.ID},
		{AssetID: assets[1].ID, URL: assets[1].URL, StorageKey: "@evil.png", Requests: 10, CurrentBytes: 10_000,
			ProjectedBytes: 10_000, Class: models.ClassLow, Reasons: []string{"no action: below min_requests"}, ScanID: scan.ID},
	}
	if err := db.UpsertImpactBatch(ctx, impacts); err != nil {
		t.Fatal(err)
	}
	scan.Status, scan.FinishedAt = models.ScanStatusCompleted, &done
	scan.Counts = models.ScanCounts{
		BytesDelivered: 6_200_000_000_000, Requests: 9_000_000, MediaBytesDelivered: 4_600_000_000_000,
		MatchedTraffic: 4_560_000_010_000, Assets: 2, PotentialSavings: 4_100_000_000_000, Opportunities: 1,
	}
	scan.Warnings = []string{"2 URL mapping(s) were learned from the data"}
	if err := db.UpdateScan(ctx, scan); err != nil {
		t.Fatal(err)
	}
	return db, scan
}

func TestBuildAndRender(t *testing.T) {
	db, scan := seed(t)
	r, err := Build(context.Background(), db, Options{
		Pricing: models.PricingConfig{Currency: "USD", UnitPricePerGB: 0.01}, VyomVersion: "test",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if r.Scan.ID != scan.ID || len(r.Top) != 2 || r.Top[0].Asset == nil || r.Top[0].Asset.Width != 4000 {
		t.Fatalf("report = %+v", r)
	}
	if r.Cost == nil || r.Cost.Window != 41 || r.Cost.Per30Days != 82 {
		t.Errorf("cost = %+v (4100 GB * 0.01 over 15 days)", r.Cost)
	}

	var text bytes.Buffer
	if err := r.WriteText(&text); err != nil {
		t.Fatal(err)
	}
	out := text.String()
	for _, want := range []string{
		scan.ID, "2026-11-01 to 2026-11-16 (15 days", "Projected savings    4.10 TB",
		"Estimated value      USD 41.00", "1 asset (critical 1)", "hero.jpg", "4000x3000",
		"2 URL mapping(s) were learned", "built-in format ratios",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text report missing %q:\n%s", want, out)
		}
	}

	var csvBuf bytes.Buffer
	if err := r.WriteCSV(&csvBuf); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&csvBuf).ReadAll()
	if err != nil || len(rows) != 3 || rows[0][0] != "rank" {
		t.Fatalf("csv = %v, %v", rows, err)
	}
	if rows[1][3] != "https://img.example.com/hero.jpg" || rows[1][12] != "4100000000000" {
		t.Errorf("csv row = %v", rows[1])
	}
	if !strings.HasPrefix(rows[2][3], "'=") || !strings.HasPrefix(rows[2][4], "'@") {
		t.Errorf("formula-looking cells must be neutralized: %v", rows[2])
	}

	var js bytes.Buffer
	if err := r.WriteJSON(&js); err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(js.Bytes(), &back); err != nil || back["scan"] == nil || back["top"] == nil {
		t.Fatalf("json = %s, %v", js.String(), err)
	}
}

func TestBuildErrors(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.New(filepath.Join(t.TempDir(), "vyom.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := Build(ctx, db, Options{}); !providererr.Is(err, providererr.KindNotFound) || !strings.Contains(err.Error(), "vyom scan") {
		t.Errorf("no scans: err = %v", err)
	}
	failed := &models.ScanJob{Status: models.ScanStatusFailed, Window: win, StartedAt: time.Now()}
	_ = db.CreateScan(ctx, failed)
	if _, err := Build(ctx, db, Options{ScanID: failed.ID}); !providererr.Is(err, providererr.KindConfiguration) {
		t.Errorf("failed scan: err = %v", err)
	}
}
