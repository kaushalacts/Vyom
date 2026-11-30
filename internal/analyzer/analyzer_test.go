package analyzer

import (
	"strings"
	"testing"

	"github.com/kaushalacts/vyom/internal/calibrate"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/pkg/models"
)

func asset(key, format string, size, delivered, requests int64, w, h int) models.Asset {
	return models.Asset{URL: "https://cdn.example.com/" + key, StorageKey: key, Format: format,
		SizeBytes: size, BytesDelivered: delivered, Requests: requests, Width: w, Height: h, ScanID: "scn_1"}
}

func find(t *testing.T, r Result, key string) models.AssetImpact {
	t.Helper()
	for _, imp := range r.Impacts {
		if imp.StorageKey == key {
			return imp
		}
	}
	t.Fatalf("no impact for %s", key)
	return models.AssetImpact{}
}

func TestAnalyzeRanksAndProjects(t *testing.T) {
	assets := []models.Asset{
		asset("small-icon.png", "png", 4_000, 4_000*2_000_000, 2_000_000, 64, 64),
		asset("hero.jpg", "jpeg", 900_000, 900_000*5_000_000, 5_000_000, 4000, 3000),
		asset("nodims.jpg", "jpeg", 700_000, 700_000*1_000_000, 1_000_000, 0, 0),
		asset("anim.gif", "gif", 2_000_000, 2_000_000*500_000, 500_000, 0, 0),
		asset("rare.jpg", "jpeg", 900_000, 900_000*10, 10, 4000, 3000),
	}
	r := Analyze(assets, policy.Default(), policy.DefaultWeights())

	if len(r.Impacts) != 5 || len(r.AssetIndex) != 5 {
		t.Fatalf("impacts = %d", len(r.Impacts))
	}
	if r.Impacts[0].StorageKey != "hero.jpg" {
		t.Errorf("top impact = %s, want hero.jpg", r.Impacts[0].StorageKey)
	}
	for i, imp := range r.Impacts {
		if assets[r.AssetIndex[i]].StorageKey != imp.StorageKey {
			t.Fatalf("AssetIndex[%d] does not point at %s", i, imp.StorageKey)
		}
		if imp.ScanID != "scn_1" {
			t.Errorf("scan id not propagated: %+v", imp)
		}
		if i > 0 && imp.PriorityScore > r.Impacts[i-1].PriorityScore {
			t.Error("impacts not sorted by priority")
		}
	}

	hero := find(t, r, "hero.jpg")
	// 4000x3000 capped to 1920x1440 removes ~77% of pixels on top of the
	// JPEG->WebP ratio, so savings must exceed the re-encode-only case.
	if hero.SavingsPercent < 85 || hero.Class != models.ClassCritical {
		t.Errorf("hero = %.1f%% savings, class %s", hero.SavingsPercent, hero.Class)
	}
	if !strings.HasPrefix(hero.Reasons[0], "recommendation: optimize") {
		t.Errorf("hero headline = %q", hero.Reasons[0])
	}

	nodims := find(t, r, "nodims.jpg")
	if nodims.PotentialSavings <= 0 || nodims.SavingsPercent >= hero.SavingsPercent {
		t.Errorf("unknown dimensions should still project a smaller, re-encode-only saving: %+v", nodims)
	}
	if !contains(nodims.Reasons, noteDimensionsUnknown) || r.Summary.DimensionsUnknown != 1 {
		t.Errorf("conservative projection not explained: %v", nodims.Reasons)
	}

	gif := find(t, r, "anim.gif")
	if gif.PotentialSavings != 0 || gif.Class != models.ClassLow || !strings.HasPrefix(gif.Reasons[0], "no action:") {
		t.Errorf("gif = %+v", gif)
	}
	if gif.DeliveredShare <= 0 {
		t.Error("non-optimizable assets must still be ranked by delivered share")
	}

	rare := find(t, r, "rare.jpg")
	if rare.PotentialSavings != 0 || !strings.Contains(rare.Reasons[0], "min_requests") {
		t.Errorf("below traffic floor = %+v", rare)
	}

	var sum int64
	for _, imp := range r.Impacts {
		sum += imp.PotentialSavings
	}
	s := r.Summary
	if s.PotentialSavings != sum || s.Assets != 5 || s.Opportunities != 3 {
		t.Errorf("summary = %+v (sum %d)", s, sum)
	}
	var shareSum float64
	for _, imp := range r.Impacts {
		shareSum += imp.SavingsShare
	}
	if shareSum < 0.999 || shareSum > 1.001 {
		t.Errorf("savings shares sum to %.4f, want 1", shareSum)
	}
	if s.ByFormat[0].Format != "jpeg" || s.SavingsPercent() <= 0 {
		t.Errorf("by format = %+v", s.ByFormat)
	}
}

func TestAnalyzeEmpty(t *testing.T) {
	r := Analyze(nil, policy.Default(), policy.DefaultWeights())
	if len(r.Impacts) != 0 || r.Summary.SavingsPercent() != 0 {
		t.Errorf("empty = %+v", r)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func TestCalibratedAndMeasuredProjections(t *testing.T) {
	p := policy.Default()
	mk := func(key, etag string) models.Asset {
		a := asset(key, "jpeg", 900_000, 900_000*1_000_000, 1_000_000, 4000, 3000)
		a.StorageProvider, a.ETag = "s", etag
		return a
	}
	assets := []models.Asset{mk("default.jpg", "e1"), mk("measured.jpg", "e2"), mk("rejected.jpg", "e3"), mk("stale.jpg", "e4")}

	base := Analyze(assets, p, policy.DefaultWeights())
	cal := &calibrate.Calibration{
		Ratios: policy.Ratios{{From: "jpeg", To: "webp"}: 0.20}, // smaller than the 0.35 default
		Measured: map[calibrate.Key]calibrate.Measurement{
			{StorageProvider: "s", StorageKey: "measured.jpg", ETag: "e2"}: {JobID: "opt_9", Target: "webp", Quality: 80,
				OriginalSize: 900_000, OptimizedSize: 27_000, SSIM: 0.991},
			{StorageProvider: "s", StorageKey: "rejected.jpg", ETag: "e3"}: {JobID: "opt_9", Target: "webp", Quality: 80,
				OriginalSize: 900_000, OptimizedSize: 50_000, Rejected: true, Reason: "SSIM 0.91 below minimum 0.95"},
			// Measured at another quality: not comparable, so the estimate is used.
			{StorageProvider: "s", StorageKey: "stale.jpg", ETag: "e4"}: {Target: "webp", Quality: 60, OptimizedSize: 1},
		},
	}
	r := AnalyzeWith(assets, p, policy.DefaultWeights(), Options{Calibration: cal})

	def0, def1 := find(t, base, "default.jpg"), find(t, r, "default.jpg")
	if def1.EstimatedOptimizedSize >= def0.EstimatedOptimizedSize || !contains(def1.Reasons, noteCalibrated) {
		t.Errorf("calibrated estimate %d should be below default %d: %v", def1.EstimatedOptimizedSize, def0.EstimatedOptimizedSize, def1.Reasons)
	}

	m := find(t, r, "measured.jpg")
	if m.EstimatedOptimizedSize != 27_000 || m.ProjectedBytes != 27_000_000_000 {
		t.Errorf("measured: est %d, projected %d; want 27000 and 3%% of traffic", m.EstimatedOptimizedSize, m.ProjectedBytes)
	}
	if !strings.Contains(strings.Join(m.Reasons, "|"), "measured by optimize job opt_9") {
		t.Errorf("measured reasons = %v", m.Reasons)
	}

	rej := find(t, r, "rejected.jpg")
	if rej.PotentialSavings != 0 || !strings.Contains(rej.Reasons[0], "failed the quality gate (SSIM 0.91") {
		t.Errorf("rejected = %+v", rej)
	}

	stale := find(t, r, "stale.jpg")
	if stale.EstimatedOptimizedSize != def1.EstimatedOptimizedSize {
		t.Errorf("measurement at another quality must be ignored: %d vs %d", stale.EstimatedOptimizedSize, def1.EstimatedOptimizedSize)
	}

	if r.Summary.Measured != 2 || r.Summary.Calibrated != 2 {
		t.Errorf("summary measured=%d calibrated=%d, want 2/2", r.Summary.Measured, r.Summary.Calibrated)
	}
}
