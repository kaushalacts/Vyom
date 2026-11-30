// Package scan runs Vyom's end-to-end pipeline and persists its results.
//
//	fetch traffic -> list inventory -> correlate -> read dimensions ->
//	score impact -> persist assets and impacts
//
// Every scan is recorded, including failed and cancelled ones, so the scan
// history explains itself. Assets and impacts are written in one transaction:
// a scan either has a complete result set or none.
package scan

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/internal/analyzer"
	"github.com/kaushalacts/vyom/internal/calibrate"
	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/correlate"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/probe"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Deps are the scan's collaborators. Providers are opened by the caller.
type Deps struct {
	DB repository.DB
	// CDN and CDNID are the traffic source and its provider config ID.
	CDN   cdn.Provider
	CDNID string
	// Storage maps provider config IDs to open storage providers.
	Storage    map[string]storage.Provider
	Correlator *correlate.Correlator
	Policy     models.OptimizationPolicy
	Weights    policy.Weights
	Probe      probe.Options
	// SkipProbe disables dimension reads (no object downloads at all).
	SkipProbe bool
	// NoCalibration projects with the built-in ratios only, ignoring
	// measurements from earlier optimize jobs.
	NoCalibration bool
	Log           transport.Logger
	// Progress, when set, receives a line per stage for interactive output.
	Progress func(stage models.ScanStage, msg string)
	// Source records who started the scan ("cli", "api", ...).
	Source string
	// OnCreated, when set, is called once the scan record exists, before any
	// provider is contacted. The API uses it to return the scan ID at once.
	OnCreated func(*models.ScanJob)
	Now       func() time.Time
}

// Outcome is what a finished scan produced, beyond the persisted job.
type Outcome struct {
	Correlation correlate.Stats            `json:"correlation"`
	Learned     []correlate.LearnedMapping `json:"learned,omitempty"`
	Analysis    analyzer.Summary           `json:"analysis"`
	Probe       probe.Stats                `json:"probe"`
	Calibration []calibrate.Pair           `json:"calibration,omitempty"`
}

// unmatchedWarnShare triggers a warning when this share of media bytes could
// not be correlated.
const unmatchedWarnShare = 0.10

// Run executes a scan over window and returns the persisted job. The job is
// returned even on failure, with Status and Error set.
func Run(ctx context.Context, d Deps, window models.TimeWindow) (*models.ScanJob, *Outcome, error) {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = transport.NopLogger()
	}
	if err := window.Validate(); err != nil {
		return nil, nil, providererr.Configuration("scan", "Run", err.Error())
	}
	if d.CDN == nil || len(d.Storage) == 0 || d.Correlator == nil {
		return nil, nil, providererr.Configuration("scan", "Run", "a CDN provider, at least one storage provider and a correlator are required")
	}

	storageIDs := make([]string, 0, len(d.Storage))
	for id := range d.Storage {
		storageIDs = append(storageIDs, id)
	}
	sort.Strings(storageIDs)

	job := &models.ScanJob{
		Status:          models.ScanStatusRunning,
		CurrentStage:    models.StageValidate,
		Window:          window,
		CDNProvider:     d.CDNID,
		StorageProvider: strings.Join(storageIDs, ","),
		PolicyName:      d.Policy.Name,
		Source:          d.Source,
		StartedAt:       d.Now().UTC(),
	}
	if err := d.DB.CreateScan(ctx, job); err != nil {
		return nil, nil, err
	}
	if d.OnCreated != nil {
		snapshot := *job
		d.OnCreated(&snapshot)
	}

	r := &runner{d: d, job: job, storageIDs: storageIDs, out: &Outcome{}}
	err := r.run(ctx)
	r.finish(err)
	return job, r.out, err
}

type runner struct {
	d          Deps
	job        *models.ScanJob
	storageIDs []string
	out        *Outcome
	partial    bool
}

// stage records progress. Persisting progress is best-effort: a failed
// progress update must not fail the scan.
func (r *runner) stage(ctx context.Context, s models.ScanStage, msg string) {
	r.job.CurrentStage = s
	stages := models.ScanStages()
	for i, x := range stages {
		if x == s {
			r.job.ProgressPct = 100 * float64(i) / float64(len(stages))
		}
	}
	if err := r.d.DB.UpdateScan(ctx, r.job); err != nil {
		r.d.Log.Warn("could not record scan progress", "scan", r.job.ID, "error", err)
	}
	if r.d.Progress != nil && msg != "" {
		r.d.Progress(s, msg)
	}
}

func (r *runner) warn(format string, args ...any) {
	r.job.Warnings = append(r.job.Warnings, fmt.Sprintf(format, args...))
}

func (r *runner) run(ctx context.Context) error {
	d, job := r.d, r.job

	// 1. Traffic.
	r.stage(ctx, models.StageFetchTraffic, fmt.Sprintf("Fetching %s traffic %s to %s",
		d.CDN.Name(), job.Window.Start.Format(time.DateOnly), job.Window.End.Format(time.DateOnly)))
	traffic, err := d.CDN.FetchTraffic(ctx, job.Window.Start, job.Window.End)
	if providererr.Is(err, providererr.KindPagination) {
		r.partial = true
		r.warn("traffic is incomplete: %s", providererr.Summarize(err).Message)
		err = nil
	}
	if err != nil {
		return err
	}
	job.Counts.TrafficRecords = int64(len(traffic))
	for _, t := range traffic {
		job.Counts.BytesDelivered += t.BytesDelivered
		job.Counts.Requests += t.Requests
	}
	if len(traffic) == 0 {
		r.warn("the CDN reported no traffic for this window")
	}
	plan := d.Correlator.Plan(traffic)

	// 2. Inventory, streamed; only objects that can match are kept.
	for _, id := range r.storageIDs {
		sp := d.Storage[id]
		r.stage(ctx, models.StageFetchInventory, "Listing "+sp.Name()+" objects ("+id+")")
		add := func(o models.ObjectMetadata) error {
			job.Counts.Objects++
			plan.Add(id, o)
			return nil
		}
		if w, ok := sp.(storage.Walker); ok {
			err = w.Walk(ctx, add)
		} else {
			var objs []models.ObjectMetadata
			if objs, err = sp.ListObjects(ctx); err == nil {
				for _, o := range objs {
					_ = add(o)
				}
			}
		}
		if err != nil {
			return err
		}
	}

	// 3. Correlate.
	r.stage(ctx, models.StageCorrelate, "")
	res := plan.Resolve()
	cs := res.Stats
	r.out.Correlation, r.out.Learned = cs, res.Learned
	job.Counts.Assets = int64(len(res.Assets))
	job.Counts.MediaBytesDelivered = cs.CandidateBytes
	job.Counts.MatchedTraffic = cs.MatchedBytes
	job.Counts.UnmatchedTraffic = cs.CandidateBytes - cs.MatchedBytes
	if d.Progress != nil {
		d.Progress(models.StageCorrelate, "Correlated: "+cs.String())
	}
	if cs.CandidateBytes > 0 && 1-cs.MatchedBytesShare() > unmatchedWarnShare {
		r.warn("%.1f%% of media traffic could not be matched to a stored object; run 'vyom correlate' to see why",
			100*(1-cs.MatchedBytesShare()))
	}
	if len(res.Learned) > 0 {
		r.warn("%d URL mapping(s) were learned from the data; run 'vyom correlate' to review and pin them", len(res.Learned))
	}

	assets := res.Assets
	for i := range assets {
		assets[i].ScanID = job.ID
		if models.KindForFormat(assets[i].Format) == models.KindImage {
			job.Counts.MediaAssets++
		}
		if assets[i].Format == "" {
			job.Counts.UnknownMedia++
		}
	}

	// 4. Dimensions.
	if !d.SkipProbe && len(assets) > 0 {
		r.stage(ctx, models.StageDetectMedia, "Reading image dimensions")
		st, err := probe.Dimensions(ctx, assets, d.Storage, d.Probe)
		r.out.Probe = st
		if err != nil {
			return err
		}
		job.Counts.Errors += int64(st.Failed)
		if st.Failed > 0 {
			r.warn("could not read dimensions of %d of %d images (e.g. %s); their savings exclude resizing",
				st.Failed, st.Candidates, st.FirstError)
		}
	}

	// 5. Impact, calibrated by earlier optimize jobs' measurements.
	r.stage(ctx, models.StageCalculateImpact, "Scoring impact")
	var opts analyzer.Options
	if !d.NoCalibration {
		cal, err := calibrate.Load(ctx, d.DB, calibrate.Options{})
		if err != nil {
			return err
		}
		opts.Calibration = &cal
		r.out.Calibration = cal.Pairs
		job.Counts.CalibratedPairs = int64(cal.UsedPairs())
		job.Counts.CalibrationSamples = int64(cal.Samples)
	}
	an := analyzer.AnalyzeWith(assets, d.Policy, d.Weights, opts)
	job.Counts.MeasuredAssets = an.Summary.Measured
	job.Counts.CalibratedAssets = an.Summary.Calibrated
	r.out.Analysis = an.Summary
	job.Counts.PotentialSavings = an.Summary.PotentialSavings
	job.Counts.Opportunities = an.Summary.Opportunities
	job.Counts.Oversized = an.Summary.ByClass[models.ClassCritical] + an.Summary.ByClass[models.ClassHigh]

	// 6. Persist atomically.
	r.stage(ctx, models.StagePersist, fmt.Sprintf("Saving %d assets", len(assets)))
	err = d.DB.Tx(ctx, func(tx repository.DB) error {
		if err := tx.UpsertAssetBatch(ctx, assets); err != nil {
			return err
		}
		for i := range an.Impacts {
			an.Impacts[i].AssetID = assets[an.AssetIndex[i]].ID
			an.Impacts[i].ScanID = job.ID
		}
		return tx.UpsertImpactBatch(ctx, an.Impacts)
	})
	return err
}

// finish records the terminal state. It uses a fresh context so a cancelled
// scan is still recorded as cancelled.
func (r *runner) finish(err error) {
	job := r.job
	now := r.d.Now().UTC()
	job.FinishedAt = &now
	switch {
	case err == nil && r.partial:
		job.Status = models.ScanStatusPartial
	case err == nil:
		job.Status = models.ScanStatusCompleted
	case providererr.Is(err, providererr.KindCancelled) || errors.Is(err, context.Canceled):
		job.Status = models.ScanStatusCancelled
		job.Error = "cancelled"
	default:
		job.Status = models.ScanStatusFailed
		job.Error = providererr.Summarize(err).Message
	}
	if err == nil {
		job.CurrentStage, job.ProgressPct = models.StageDone, 100
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if uerr := r.d.DB.UpdateScan(ctx, job); uerr != nil {
		r.d.Log.Error("could not record scan result", "scan", job.ID, "error", uerr)
	}
}
