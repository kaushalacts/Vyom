package calibrate

import (
	"math"
	"testing"

	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/pkg/models"
)

// encode builds a measurement whose base ratio is exactly base: a 4000x3000
// original resized to 1920x1440 at quality q.
func encode(key, hash, from, to string, base float64, q int) models.ManifestEntry {
	const orig = 1_000_000
	area := float64(1920*1440) / float64(4000*3000)
	opt := int64(math.Round(orig * base * policy.QualityFactor(q) * area))
	return models.ManifestEntry{
		JobID: "opt_1", StorageProvider: "s", Asset: key, OriginalKey: key, OriginalHash: hash, OriginalETag: "e-" + key,
		OriginalFormat: from, OptimizedFormat: to, OriginalSize: orig, OptimizedSize: opt,
		OriginalWidth: 4000, OriginalHeight: 3000, EncodedWidth: 1920, EncodedHeight: 1440, Quality: q,
		Operation: models.OpGenerateCopy, Status: models.ManifestStatusSuccess, SSIM: 0.97,
	}
}

func TestBuildLearnsMedianRatios(t *testing.T) {
	var es []models.ManifestEntry
	for i, b := range []float64{0.10, 0.15, 0.20, 0.25, 0.60} { // with the q90 sample below: median 0.175, robust to the 0.60 outlier
		e := encode("p/"+string(rune('a'+i))+".jpg", "h"+string(rune('a'+i)), "jpeg", "webp", b, 80)
		if i == 4 {
			e.Operation, e.Status, e.Reason = models.OpSkipped, models.ManifestStatusSkipped, "quality gate: SSIM 0.9 below minimum 0.95"
		}
		es = append(es, e)
	}
	// Same image measured again at q90 (dry run, then apply): different
	// quality, so a separate sample; the apply duplicate is not.
	es = append(es, encode("p/a.jpg", "ha", "jpeg", "webp", 0.10, 90), encode("p/a.jpg", "ha", "jpeg", "webp", 0.10, 90))
	// Too few PNG samples to replace the default.
	es = append(es, encode("u/1.png", "p1", "png", "webp", 0.30, 80), encode("u/2.png", "p2", "png", "webp", 0.32, 80))
	// Ignored: failed entries, missing dimensions (pre-0004 rows).
	failed := encode("x.jpg", "hx", "jpeg", "webp", 0.2, 80)
	failed.Operation, failed.Status = models.OpFailed, models.ManifestStatusFailed
	old := encode("old.jpg", "ho", "jpeg", "webp", 0.2, 80)
	old.OriginalWidth, old.Quality = 0, 0
	es = append(es, failed, old)

	c := Build(es, Options{})
	if c.Samples != 8 || c.Skipped != 1 {
		t.Fatalf("samples = %d skipped = %d, want 8 / 1", c.Samples, c.Skipped)
	}
	jpeg := find(t, c, "jpeg", "webp")
	if jpeg.Samples != 6 || !jpeg.Used || !jpeg.HasDefault || jpeg.Default != 0.35 {
		t.Fatalf("jpeg pair = %+v", jpeg)
	}
	if math.Abs(jpeg.Median-0.175) > 0.002 || jpeg.P25 > jpeg.Median || jpeg.P75 < jpeg.Median {
		t.Errorf("jpeg median/quartiles = %.4f %.4f %.4f", jpeg.P25, jpeg.Median, jpeg.P75)
	}
	if r := c.Ratios[policy.RatioKey{From: "jpeg", To: "webp"}]; math.Abs(r-jpeg.Median) > 1e-9 {
		t.Errorf("ratio in use = %v", r)
	}
	png := find(t, c, "png", "webp")
	if png.Used || png.Samples != 2 {
		t.Errorf("png pair should not be used with 2 samples: %+v", png)
	}
	if _, ok := c.Ratios[policy.RatioKey{From: "png", To: "webp"}]; ok || c.UsedPairs() != 1 {
		t.Error("unused pair leaked into ratios")
	}

	// Measurements: newest entry per blob version wins (entries are newest first).
	m, ok := c.Lookup(models.Asset{StorageProvider: "s", StorageKey: "p/a.jpg", ETag: "e-p/a.jpg"})
	if !ok || m.Quality != 80 {
		t.Fatalf("lookup = %+v, %v", m, ok)
	}
	r, ok := c.Lookup(models.Asset{StorageProvider: "s", StorageKey: "p/e.jpg", ETag: "e-p/e.jpg"})
	if !ok || !r.Rejected || r.Reason != "SSIM 0.9 below minimum 0.95" {
		t.Errorf("rejected measurement = %+v, %v", r, ok)
	}
	if _, ok := c.Lookup(models.Asset{StorageProvider: "s", StorageKey: "p/a.jpg", ETag: "changed"}); ok {
		t.Error("a changed blob must not reuse an old measurement")
	}
}

func TestBaseRatioInvertsTheEstimator(t *testing.T) {
	// Round trip: estimate with a ratio, "measure" exactly that, recover it.
	a := models.Asset{Format: "jpeg", SizeBytes: 2_000_000, Width: 3000, Height: 2000}
	img := policy.Default().Images
	img.Quality = 70
	est, ok := policy.EstimateEncodedSizeWith(a, img, policy.Ratios{{From: "jpeg", To: "webp"}: 0.22})
	if !ok {
		t.Fatal("no estimate")
	}
	e := models.ManifestEntry{OriginalSize: a.SizeBytes, OptimizedSize: est, OriginalWidth: 3000, OriginalHeight: 2000,
		EncodedWidth: 1920, EncodedHeight: 1280, Quality: 70}
	got, ok := baseRatio(e)
	if !ok || math.Abs(got-0.22) > 0.001 {
		t.Fatalf("baseRatio = %.4f, %v; want 0.22", got, ok)
	}
}

func TestMinSamplesOption(t *testing.T) {
	es := []models.ManifestEntry{encode("a.png", "1", "png", "webp", 0.3, 80), encode("b.png", "2", "png", "webp", 0.3, 80)}
	if c := Build(es, Options{MinSamples: 2}); c.UsedPairs() != 1 {
		t.Errorf("MinSamples 2 should use the pair: %+v", c.Pairs)
	}
	if c := Build(nil, Options{}); len(c.Pairs) != 0 || c.Samples != 0 {
		t.Errorf("empty = %+v", c)
	}
}

func find(t *testing.T, c Calibration, from, to string) Pair {
	t.Helper()
	for _, p := range c.Pairs {
		if string(p.From) == from && string(p.To) == to {
			return p
		}
	}
	t.Fatalf("no pair %s->%s in %+v", from, to, c.Pairs)
	return Pair{}
}
