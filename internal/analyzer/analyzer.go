// Package analyzer turns correlated assets into ranked impacts.
//
// It combines the two halves of the policy package: Evaluate decides whether
// an asset is an optimization opportunity at all, and ComputeImpact ranks it
// against the corpus. Only assets the policy would optimize get projected
// savings; everything else is still ranked by the traffic it delivers, with
// zero savings and the reason it was left alone.
package analyzer

import (
	"sort"

	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Result is the analysis of one corpus.
type Result struct {
	// Impacts are sorted by descending priority; Impacts[i].AssetID is empty
	// and AssetIndex[i] points into the analyzed slice, so callers can set IDs
	// after persisting assets.
	Impacts    []models.AssetImpact `json:"impacts"`
	AssetIndex []int                `json:"-"`
	Summary    Summary              `json:"summary"`
}

// Summary aggregates a corpus.
type Summary struct {
	Assets           int64                        `json:"assets"`
	Requests         int64                        `json:"requests"`
	BytesDelivered   int64                        `json:"bytes_delivered"`
	PotentialSavings int64                        `json:"potential_savings"`
	Opportunities    int64                        `json:"opportunities"`
	ByClass          map[models.ImpactClass]int64 `json:"by_class"`
	ByFormat         []models.FormatTraffic       `json:"by_format"`
	// DimensionsUnknown counts opportunities whose projection excludes
	// resizing because width and height could not be read.
	DimensionsUnknown int64 `json:"dimensions_unknown"`
}

// SavingsPercent is projected savings as a share of delivered bytes.
func (s Summary) SavingsPercent() float64 {
	if s.BytesDelivered == 0 {
		return 0
	}
	return 100 * float64(s.PotentialSavings) / float64(s.BytesDelivered)
}

// noteDimensionsUnknown is added to the reasons of conservative projections.
const noteDimensionsUnknown = "dimensions unknown: projection covers re-encoding only, not resizing"

// Analyze scores assets under a policy. It is pure: no I/O, no clock.
func Analyze(assets []models.Asset, p models.OptimizationPolicy, w policy.Weights) Result {
	type plan struct {
		projected int64
		decision  policy.Decision
		noDims    bool
	}
	plans := make([]plan, len(assets))
	for i, a := range assets {
		d := policy.Evaluate(p, a)
		pl := plan{decision: d, projected: a.SizeBytes}
		if d.Opportunity() {
			if est, ok := policy.EstimateEncodedSize(a, p.Images); ok {
				pl.projected = est
			} else if a.Width <= 0 || a.Height <= 0 {
				// The policy caps dimensions but these are unknown. Project the
				// re-encode alone: it understates savings rather than inventing
				// a resize that may not happen.
				img := p.Images
				img.MaxWidth, img.MaxHeight = 0, 0
				if est, ok := policy.EstimateEncodedSize(a, img); ok {
					pl.projected, pl.noDims = est, true
				}
			}
		}
		plans[i] = pl
	}

	// Pass 1: per-asset savings, to know the corpus total that savings
	// shares are measured against.
	totals := policy.CorpusTotals{Assets: int64(len(assets))}
	for _, a := range assets {
		totals.BytesDelivered += a.BytesDelivered
		totals.Requests += a.Requests
	}
	for i, a := range assets {
		totals.PotentialSavings += policy.ComputeImpact(a, plans[i].projected, p, totals, w).PotentialSavings
	}

	// Pass 2: final scores.
	res := Result{Summary: Summary{
		Assets: totals.Assets, Requests: totals.Requests, BytesDelivered: totals.BytesDelivered,
		ByClass: map[models.ImpactClass]int64{},
	}}
	formats := map[string]*models.FormatTraffic{}
	order := make([]int, len(assets))
	impacts := make([]models.AssetImpact, len(assets))
	for i, a := range assets {
		imp := policy.ComputeImpact(a, plans[i].projected, p, totals, w)
		imp.AssetID = a.ID
		imp.ScanID = a.ScanID
		imp.Reasons = append([]string{recommendation(plans[i].decision, imp)}, imp.Reasons...)
		if plans[i].noDims && imp.PotentialSavings > 0 {
			imp.Reasons = append(imp.Reasons, noteDimensionsUnknown)
			res.Summary.DimensionsUnknown++
		}
		impacts[i], order[i] = imp, i

		res.Summary.PotentialSavings += imp.PotentialSavings
		res.Summary.ByClass[imp.Class]++
		if imp.PotentialSavings > 0 {
			res.Summary.Opportunities++
		}
		f := a.Format
		if f == "" {
			f = "unknown"
		}
		ft, ok := formats[f]
		if !ok {
			ft = &models.FormatTraffic{Format: f, Kind: string(models.KindForFormat(f))}
			formats[f] = ft
		}
		ft.Assets++
		ft.Requests += a.Requests
		ft.BytesDelivered += a.BytesDelivered
	}

	sort.SliceStable(order, func(x, y int) bool {
		a, b := impacts[order[x]], impacts[order[y]]
		if a.PriorityScore != b.PriorityScore {
			return a.PriorityScore > b.PriorityScore
		}
		if a.PotentialSavings != b.PotentialSavings {
			return a.PotentialSavings > b.PotentialSavings
		}
		return a.URL < b.URL
	})
	for _, i := range order {
		res.Impacts = append(res.Impacts, impacts[i])
		res.AssetIndex = append(res.AssetIndex, i)
	}

	for _, ft := range formats {
		if totals.BytesDelivered > 0 {
			ft.SharePercent = 100 * float64(ft.BytesDelivered) / float64(totals.BytesDelivered)
		}
		res.Summary.ByFormat = append(res.Summary.ByFormat, *ft)
	}
	sort.Slice(res.Summary.ByFormat, func(i, j int) bool {
		return res.Summary.ByFormat[i].BytesDelivered > res.Summary.ByFormat[j].BytesDelivered
	})
	return res
}

// recommendation is the first, headline reason for an impact.
func recommendation(d policy.Decision, imp models.AssetImpact) string {
	switch {
	case d.Opportunity() && imp.PotentialSavings > 0:
		target := d.TargetFormat
		if target == "" {
			target = "the same format"
		}
		return "recommendation: optimize (re-encode to " + target + ")"
	case d.Action == policy.ActionAlreadyOptimized:
		return "no action: already meets the policy"
	case len(d.Reasons) > 0:
		return "no action: " + d.Reasons[len(d.Reasons)-1]
	default:
		return "no action: no defensible size projection"
	}
}
