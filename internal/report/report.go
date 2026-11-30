// Package report builds and renders a scan's findings.
//
// A report answers the product's question for one scan: which assets carry
// the media traffic, which of them are optimization opportunities, and how
// much traffic optimizing them would save. Every number comes from the stored
// scan; nothing is re-fetched.
package report

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Report is one scan's findings.
type Report struct {
	Scan        models.ScanJob        `json:"scan"`
	Classes     []models.ClassSummary `json:"classes"`
	Top         []Row                 `json:"top"`
	Cost        *Cost                 `json:"cost,omitempty"`
	GeneratedAt time.Time             `json:"generated_at"`
	VyomVersion string                `json:"vyom_version"`
	Notes       []string              `json:"notes"`
}

// Row is one ranked asset.
type Row struct {
	Rank   int                `json:"rank"`
	Impact models.AssetImpact `json:"impact"`
	Asset  *models.Asset      `json:"asset,omitempty"`
}

// Cost prices the projected savings when pricing is configured.
type Cost struct {
	Currency string  `json:"currency"`
	PerGB    float64 `json:"price_per_gb"`
	// Window is the saving over the scan window; Per30Days scales it.
	Window    float64 `json:"window"`
	Per30Days float64 `json:"per_30_days"`
}

// Options control what a report includes.
type Options struct {
	// ScanID selects the scan; empty means the latest completed or partial.
	ScanID      string
	Limit       int
	Pricing     models.PricingConfig
	VyomVersion string
	Now         func() time.Time
}

// Build loads a scan's findings from the database.
func Build(ctx context.Context, db repository.DB, o Options) (*Report, error) {
	if o.Limit <= 0 {
		o.Limit = 20
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	var (
		scan *models.ScanJob
		err  error
	)
	if o.ScanID != "" {
		scan, err = db.GetScan(ctx, o.ScanID)
	} else {
		scan, err = db.LatestReportableScan(ctx)
		if providererr.Is(err, providererr.KindNotFound) {
			return nil, providererr.NotFound("report", "Build", "no completed scan yet; run 'vyom scan' first")
		}
	}
	if err != nil {
		return nil, err
	}
	if !scan.Status.Terminal() || scan.Status == models.ScanStatusFailed || scan.Status == models.ScanStatusCancelled {
		return nil, providererr.Configuration("report", "Build",
			fmt.Sprintf("scan %s is %s and has no results", scan.ID, scan.Status))
	}

	r := &Report{Scan: *scan, GeneratedAt: o.Now().UTC(), VyomVersion: o.VyomVersion}
	if r.Classes, err = db.ImpactSummary(ctx, scan.ID); err != nil {
		return nil, err
	}
	top, err := db.TopImpacts(ctx, scan.ID, o.Limit)
	if err != nil {
		return nil, err
	}
	for i, imp := range top {
		row := Row{Rank: i + 1, Impact: imp}
		if a, err := db.GetAsset(ctx, imp.AssetID); err == nil {
			row.Asset = a
		}
		r.Top = append(r.Top, row)
	}

	if p := o.Pricing; p.UnitPricePerGB > 0 {
		cur := p.Currency
		if cur == "" {
			cur = "USD"
		}
		window := policy.EstimateCost(scan.Counts.PotentialSavings, p.UnitPricePerGB)
		days := scan.Window.Duration().Hours() / 24
		per30 := 0.0
		if days > 0 {
			per30 = window * 30 / days
		}
		r.Cost = &Cost{Currency: cur, PerGB: p.UnitPricePerGB, Window: window, Per30Days: per30}
	}

	r.Notes = []string{
		"Savings are projections from format ratios and the policy's dimension caps, except where an optimize job measured the asset; 'vyom calibrate' shows the ratios in use.",
		"Request counts are held constant: optimizing an image changes bytes per request, not how often it is requested.",
	}
	return r, nil
}

// basis explains what the savings figures rest on.
func basis(c models.ScanCounts) string {
	var parts []string
	if c.MeasuredAssets > 0 {
		parts = append(parts, fmt.Sprintf("%d asset(s) measured by optimize jobs", c.MeasuredAssets))
	}
	if c.CalibratedPairs > 0 {
		parts = append(parts, fmt.Sprintf("ratios calibrated from %d measured encode(s) for %d format conversion(s)",
			c.CalibrationSamples, c.CalibratedPairs))
	}
	if len(parts) == 0 {
		return "built-in format ratios (run 'vyom optimize' to measure and calibrate)"
	}
	return strings.Join(parts, "; ") + "; built-in ratios elsewhere"
}

// MatchedShare is the share of media traffic matched to stored objects.
func (r *Report) MatchedShare() float64 {
	c := r.Scan.Counts
	if c.MediaBytesDelivered == 0 {
		return 0
	}
	return float64(c.MatchedTraffic) / float64(c.MediaBytesDelivered)
}

// SavingsShare is projected savings as a share of matched media traffic.
func (r *Report) SavingsShare() float64 {
	c := r.Scan.Counts
	if c.MatchedTraffic == 0 {
		return 0
	}
	return float64(c.PotentialSavings) / float64(c.MatchedTraffic)
}

// WriteJSON renders the report as indented JSON.
func (r *Report) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// WriteText renders the report for a terminal.
func (r *Report) WriteText(w io.Writer) error {
	s, c := r.Scan, r.Scan.Counts
	days := s.Window.Duration().Hours() / 24
	b := &strings.Builder{}

	fmt.Fprintf(b, "VYOM REPORT\n===========\n")
	fmt.Fprintf(b, "Scan      %s (%s)\n", s.ID, s.Status)
	fmt.Fprintf(b, "Window    %s to %s (%s days, UTC)\n", s.Window.Start.Format(time.DateOnly),
		s.Window.End.Format(time.DateOnly), strconv.FormatFloat(days, 'f', -1, 64))
	fmt.Fprintf(b, "Policy    %s\n\n", s.PolicyName)

	fmt.Fprintf(b, "TRAFFIC\n")
	fmt.Fprintf(b, "  CDN traffic          %s over %s requests\n", policy.FormatBytes(c.BytesDelivered), policy.FormatCount(c.Requests))
	fmt.Fprintf(b, "  Media traffic        %s\n", policy.FormatBytes(c.MediaBytesDelivered))
	fmt.Fprintf(b, "  Matched to storage   %s (%s of media traffic, %s assets)\n\n",
		policy.FormatBytes(c.MatchedTraffic), policy.FormatPercent(100*r.MatchedShare()), policy.FormatCount(c.Assets))

	fmt.Fprintf(b, "POTENTIAL SAVINGS\n")
	fmt.Fprintf(b, "  Projected savings    %s (%s of matched media traffic)\n",
		policy.FormatBytes(c.PotentialSavings), policy.FormatPercent(100*r.SavingsShare()))
	if r.Cost != nil {
		fmt.Fprintf(b, "  Estimated value      %s %.2f this window, about %s %.2f per 30 days (at %.4f/GB)\n",
			r.Cost.Currency, r.Cost.Window, r.Cost.Currency, r.Cost.Per30Days, r.Cost.PerGB)
	}
	fmt.Fprintf(b, "  Projection basis     %s\n", basis(c))
	var parts []string
	for _, cl := range r.Classes {
		if cl.Class.IsOpportunity() {
			parts = append(parts, fmt.Sprintf("%s %d", cl.Class, cl.Assets))
		}
	}
	if len(parts) == 0 {
		parts = []string{"none"}
	}
	noun := "assets"
	if c.Opportunities == 1 {
		noun = "asset"
	}
	fmt.Fprintf(b, "  Opportunities        %d %s (%s)\n", c.Opportunities, noun, strings.Join(parts, ", "))

	if len(r.Top) > 0 {
		fmt.Fprintf(b, "\nTOP %d ASSETS BY PRIORITY\n", len(r.Top))
		tw := tabwriter.NewWriter(b, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "#\tCLASS\tSCORE\tDELIVERED\tREQUESTS\tSIZE\tDIMENSIONS\tSAVINGS\tURL")
		for _, row := range r.Top {
			imp := row.Impact
			size, dims := "-", "-"
			if row.Asset != nil {
				size = policy.FormatBytes(row.Asset.SizeBytes)
				if row.Asset.Width > 0 {
					dims = fmt.Sprintf("%dx%d", row.Asset.Width, row.Asset.Height)
				}
			}
			savings := "-"
			if imp.PotentialSavings > 0 {
				savings = fmt.Sprintf("%s (%s)", policy.FormatBytes(imp.PotentialSavings), policy.FormatPercent(imp.SavingsPercent))
			}
			fmt.Fprintf(tw, "%d\t%s\t%.1f\t%s\t%s\t%s\t%s\t%s\t%s\n", row.Rank, imp.Class, imp.PriorityScore,
				policy.FormatBytes(imp.CurrentBytes), policy.FormatCount(imp.Requests), size, dims, savings, imp.URL)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(s.Warnings) > 0 {
		fmt.Fprintf(b, "\nWARNINGS\n")
		for _, wmsg := range s.Warnings {
			fmt.Fprintf(b, "  - %s\n", wmsg)
		}
	}
	fmt.Fprintf(b, "\nNOTES\n")
	for _, n := range r.Notes {
		fmt.Fprintf(b, "  - %s\n", n)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// csvHeader is the CSV column order.
var csvHeader = []string{
	"rank", "class", "priority_score", "url", "storage_key", "format", "width", "height",
	"object_size_bytes", "requests", "delivered_bytes", "projected_bytes", "potential_savings_bytes",
	"savings_percent", "estimated_optimized_size_bytes", "recommendation",
}

// WriteCSV renders the ranked assets as CSV.
func (r *Report) WriteCSV(w io.Writer) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(csvHeader); err != nil {
		return err
	}
	for _, row := range r.Top {
		imp := row.Impact
		var format string
		var width, height, size int64
		if a := row.Asset; a != nil {
			format, width, height, size = a.Format, int64(a.Width), int64(a.Height), a.SizeBytes
		}
		rec := ""
		if len(imp.Reasons) > 0 {
			rec = imp.Reasons[0]
		}
		i64 := func(v int64) string { return strconv.FormatInt(v, 10) }
		f2 := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
		if err := cw.Write([]string{
			strconv.Itoa(row.Rank), string(imp.Class), f2(imp.PriorityScore), cell(imp.URL), cell(imp.StorageKey),
			format, i64(width), i64(height), i64(size), i64(imp.Requests), i64(imp.CurrentBytes),
			i64(imp.ProjectedBytes), i64(imp.PotentialSavings), f2(imp.SavingsPercent),
			i64(imp.EstimatedOptimizedSize), cell(rec),
		}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// cell neutralizes values a spreadsheet would execute as a formula. URLs and
// keys come from CDN logs and storage, i.e. from outside Vyom.
func cell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
