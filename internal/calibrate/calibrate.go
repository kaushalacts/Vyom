// Package calibrate learns size ratios from measured encodes.
//
// Scans project savings with per-format ratios (encoded/original size at
// quality 80, no resizing). The built-in ratios are generic averages; every
// optimize job, dry run or applied, measures real encodes of the corpus at
// hand. Calibration turns those measurements back into base ratios:
//
//	base = (optimized / original) / (QualityFactor(quality) * area)
//
// where area is the output/input pixel ratio. The calibrated ratio for a
// conversion is the median base ratio, used once enough samples exist.
// Quality-gate rejections count as samples too: they are real encodes, and
// leaving them out would bias ratios towards images that compress well.
//
// Calibration also indexes the latest measurement of each exact blob
// version, so a later scan can use the measured size instead of any estimate.
package calibrate

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/pkg/models"
)

// DefaultMinSamples is how many measurements a conversion needs before its
// calibrated ratio replaces the built-in one.
const DefaultMinSamples = 5

// Bounds keep one pathological sample (or a bug) from dominating.
const (
	minSample, maxSample = 0.005, 2.0
	minRatio, maxRatio   = 0.02, 1.0
)

// Options tune calibration.
type Options struct {
	MinSamples int
}

// Pair describes one conversion's ratios.
type Pair struct {
	From       models.MediaFormat `json:"from"`
	To         models.MediaFormat `json:"to"`
	Samples    int                `json:"samples"`
	Default    float64            `json:"default,omitempty"`
	HasDefault bool               `json:"has_default"`
	Median     float64            `json:"median"`
	P25        float64            `json:"p25"`
	P75        float64            `json:"p75"`
	// Used reports whether scans use Median instead of Default.
	Used bool `json:"used"`
}

// Key identifies an exact blob version.
type Key struct {
	StorageProvider, StorageKey, ETag string
}

// Measurement is the latest measured encode of a blob version.
type Measurement struct {
	JobID         string             `json:"job_id"`
	Target        models.MediaFormat `json:"target"`
	Quality       int                `json:"quality"`
	OriginalSize  int64              `json:"original_size"`
	OptimizedSize int64              `json:"optimized_size"`
	SSIM          float64            `json:"ssim"`
	PSNR          float64            `json:"psnr"`
	Rejected      bool               `json:"rejected"`
	Reason        string             `json:"reason,omitempty"`
}

// Calibration is the result of learning from a set of measurements.
type Calibration struct {
	Pairs      []Pair              `json:"pairs"`
	Ratios     policy.Ratios       `json:"-"`
	Measured   map[Key]Measurement `json:"-"`
	Samples    int                 `json:"samples"`
	Skipped    int                 `json:"skipped"`
	MinSamples int                 `json:"min_samples"`
}

// Load reads every recorded measurement and calibrates from it.
func Load(ctx context.Context, db repository.OptimizationRepo, o Options) (Calibration, error) {
	entries, err := db.ListMeasurements(ctx)
	if err != nil {
		return Calibration{}, err
	}
	return Build(entries, o), nil
}

// rejectedPrefix marks quality-gate rejections in manifest reasons.
const rejectedPrefix = "quality gate: "

// Build calibrates from manifest entries ordered newest first.
func Build(entries []models.ManifestEntry, o Options) Calibration {
	if o.MinSamples <= 0 {
		o.MinSamples = DefaultMinSamples
	}
	c := Calibration{Ratios: policy.Ratios{}, Measured: map[Key]Measurement{}, MinSamples: o.MinSamples}

	type sampleKey struct {
		provider, key, hash, target string
		quality                     int
	}
	seen := map[sampleKey]bool{}
	samples := map[policy.RatioKey][]float64{}

	for _, e := range entries {
		rejected := strings.HasPrefix(e.Reason, rejectedPrefix)
		isEncode := e.Operation == models.OpGenerateCopy || (e.Operation == models.OpSkipped && rejected)
		if !isEncode || e.OriginalSize <= 0 || e.OptimizedSize <= 0 || e.OptimizedFormat == "" {
			continue
		}
		from, to := models.MediaFormat(e.OriginalFormat), models.MediaFormat(e.OptimizedFormat)

		// The latest measurement of each blob version, for exact projections.
		if e.OriginalETag != "" {
			k := Key{e.StorageProvider, e.OriginalKey, e.OriginalETag}
			if _, ok := c.Measured[k]; !ok {
				c.Measured[k] = Measurement{
					JobID: e.JobID, Target: to, Quality: e.Quality,
					OriginalSize: e.OriginalSize, OptimizedSize: e.OptimizedSize,
					SSIM: e.SSIM, PSNR: e.PSNR, Rejected: rejected,
					Reason: strings.TrimPrefix(e.Reason, rejectedPrefix),
				}
			}
		}

		// One ratio sample per distinct encode (dry run then apply of the same
		// image measures the same thing twice).
		sk := sampleKey{e.StorageProvider, e.OriginalKey, e.OriginalHash, e.OptimizedFormat, e.Quality}
		if seen[sk] {
			continue
		}
		seen[sk] = true
		base, ok := baseRatio(e)
		if !ok {
			c.Skipped++
			continue
		}
		rk := policy.RatioKey{From: from, To: to}
		samples[rk] = append(samples[rk], base)
		c.Samples++
	}

	for rk, xs := range samples {
		sort.Float64s(xs)
		p := Pair{From: rk.From, To: rk.To, Samples: len(xs),
			Median: quantile(xs, 0.5), P25: quantile(xs, 0.25), P75: quantile(xs, 0.75)}
		p.Default, p.HasDefault = policy.DefaultRatio(rk.From)
		if p.Samples >= o.MinSamples {
			p.Used = true
			c.Ratios[rk] = math.Max(minRatio, math.Min(maxRatio, p.Median))
		}
		c.Pairs = append(c.Pairs, p)
	}
	sort.Slice(c.Pairs, func(i, j int) bool {
		if c.Pairs[i].Samples != c.Pairs[j].Samples {
			return c.Pairs[i].Samples > c.Pairs[j].Samples
		}
		return c.Pairs[i].From+c.Pairs[i].To < c.Pairs[j].From+c.Pairs[j].To
	})
	return c
}

// baseRatio undoes resizing and quality to recover the quality-80, no-resize
// ratio a measurement implies.
func baseRatio(e models.ManifestEntry) (float64, bool) {
	if e.OriginalWidth <= 0 || e.OriginalHeight <= 0 || e.EncodedWidth <= 0 || e.EncodedHeight <= 0 || e.Quality <= 0 {
		return 0, false // recorded before calibration fields existed
	}
	area := float64(e.EncodedWidth*e.EncodedHeight) / float64(e.OriginalWidth*e.OriginalHeight)
	if area <= 0 || area > 1.0001 {
		return 0, false
	}
	r := float64(e.OptimizedSize) / float64(e.OriginalSize) / (policy.QualityFactor(e.Quality) * area)
	if math.IsNaN(r) || math.IsInf(r, 0) || r < minSample || r > maxSample {
		return 0, false
	}
	return r, true
}

// quantile interpolates linearly in sorted xs.
func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	pos := q * float64(len(xs)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	return xs[lo] + (xs[hi]-xs[lo])*(pos-float64(lo))
}

// Lookup returns the measurement for an asset's current blob version.
func (c Calibration) Lookup(a models.Asset) (Measurement, bool) {
	if a.ETag == "" || c.Measured == nil {
		return Measurement{}, false
	}
	m, ok := c.Measured[Key{a.StorageProvider, a.StorageKey, a.ETag}]
	return m, ok
}

// UsedPairs counts conversions whose calibrated ratio is in use.
func (c Calibration) UsedPairs() int {
	n := 0
	for _, p := range c.Pairs {
		if p.Used {
			n++
		}
	}
	return n
}
