// Package optimize runs optimization jobs over a scan's top opportunities and
// rolls them back.
//
// Safety rules, in the order they apply to each asset:
//
//  1. The blob must still be the one the scan saw (same ETag); otherwise it is
//     skipped, because the projection no longer describes it.
//  2. The candidate must pass the optimizer's quality gate.
//  3. The output key must differ from the original key. Writes are
//     create-only at the storage service, so an existing object, including
//     the original, is never replaced.
//  4. Every outcome is appended to the manifest as soon as it is known, so a
//     crash mid-job never leaves a written copy without its rollback record.
//
// Dry runs do everything except the write.
package optimize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaushalacts/vyom/internal/optimizer"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// DefaultKeyTemplate writes the copy next to the original with the target
// format's extension: products/hero.jpg -> products/hero.webp.
const DefaultKeyTemplate = "{dir}{name}.{ext}"

// Deps are the job's collaborators.
type Deps struct {
	DB        repository.DB
	Storage   map[string]storage.Provider // by provider config ID
	Optimizer optimizer.Optimizer
	Policy    models.OptimizationPolicy
	Log       transport.Logger
	Now       func() time.Time
	// Progress, when set, is called with each manifest entry as it is recorded.
	Progress func(models.ManifestEntry)
	// OnCreated, when set, is called once the job record exists.
	OnCreated func(*models.OptimizationJob)
}

// Options select and shape a job.
type Options struct {
	// ScanID selects the scan; empty means the latest completed one.
	ScanID string
	// Limit is how many opportunities to process, highest priority first.
	Limit int
	// Keys restricts the job to these storage keys (still opportunities only).
	Keys []string
	// Apply writes copies; false is a dry run.
	Apply       bool
	Concurrency int
	// KeyTemplate names the copy; see DefaultKeyTemplate and OutputKey.
	KeyTemplate  string
	CacheControl string
}

// Run executes an optimization job and returns it with its manifest.
func Run(ctx context.Context, d Deps, o Options) (*models.OptimizationJob, []models.ManifestEntry, error) {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = transport.NopLogger()
	}
	if o.Limit <= 0 {
		o.Limit = 20
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 2
	}
	if o.KeyTemplate == "" {
		o.KeyTemplate = DefaultKeyTemplate
	}
	if err := ValidateKeyTemplate(o.KeyTemplate); err != nil {
		return nil, nil, err
	}

	scan, err := resolveScan(ctx, d.DB, o.ScanID)
	if err != nil {
		return nil, nil, err
	}
	cands, err := candidates(ctx, d.DB, scan.ID, o)
	if err != nil {
		return nil, nil, err
	}

	job := &models.OptimizationJob{
		DryRun: !o.Apply, Status: models.OptStatusRunning, Policy: d.Policy.Name,
		ScanID: scan.ID, StartedAt: d.Now().UTC(),
	}
	job.Counts.Considered = int64(len(cands))
	if err := d.DB.CreateOptimizationJob(ctx, job); err != nil {
		return nil, nil, err
	}
	if d.OnCreated != nil {
		snapshot := *job
		d.OnCreated(&snapshot)
	}

	r := &runner{d: d, o: o, job: job}
	work := make(chan models.AssetImpact)
	var wg sync.WaitGroup
	for i := 0; i < o.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for imp := range work {
				r.record(r.process(ctx, imp))
			}
		}()
	}
	var runErr error
feed:
	for _, c := range cands {
		if ctx.Err() != nil {
			runErr = ctx.Err()
			break
		}
		select {
		case work <- c:
		case <-ctx.Done():
			runErr = ctx.Err()
			break feed
		}
	}
	close(work)
	wg.Wait()
	if runErr == nil {
		runErr = r.persistErr
	}

	now := d.Now().UTC()
	job.FinishedAt = &now
	c := job.Counts
	switch {
	case errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded):
		job.Status, job.Error = models.OptStatusCancelled, "cancelled"
	case runErr != nil:
		job.Status, job.Error = models.OptStatusFailed, providererr.Summarize(runErr).Message
	case c.Failed > 0 && c.Failed == c.Considered:
		job.Status, job.Error = models.OptStatusFailed, "every asset failed; see the manifest"
	case c.Failed > 0:
		job.Status = models.OptStatusPartial
	default:
		job.Status = models.OptStatusCompleted
	}
	uctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.DB.UpdateOptimizationJob(uctx, job); err != nil {
		d.Log.Error("could not record optimization job", "job", job.ID, "error", err)
	}
	return job, r.entries, runErr
}

type runner struct {
	d          Deps
	o          Options
	job        *models.OptimizationJob
	mu         sync.Mutex
	entries    []models.ManifestEntry
	persistErr error
}

// record persists one manifest entry immediately and updates the counts.
func (r *runner) record(e models.ManifestEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e.JobID = r.job.ID
	e.DryRun = !r.o.Apply
	if e.Timestamp.IsZero() {
		e.Timestamp = r.d.Now().UTC()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.d.DB.AppendManifest(ctx, []models.ManifestEntry{e}); err != nil && r.persistErr == nil {
		r.persistErr = err
	}
	r.entries = append(r.entries, e)

	c := &r.job.Counts
	switch {
	case e.Status == models.ManifestStatusFailed:
		c.Failed++
	case e.Status == models.ManifestStatusSkipped:
		c.Skipped++
		if strings.HasPrefix(e.Reason, rejectedPrefix) {
			c.Rejected++
		}
	case e.Operation == models.OpGenerateCopy:
		c.Candidates++
		if !e.DryRun {
			c.Written++
		}
		c.BytesBefore += e.OriginalSize
		c.BytesAfter += e.OptimizedSize
		c.BytesSaved += e.OriginalSize - e.OptimizedSize
		c.DeliveredBytesBefore += e.BytesDelivered
		c.DeliveredBytesAfter += e.BytesDelivered - e.EstimatedSavingsBytes
	}
	if r.d.Progress != nil {
		r.d.Progress(e)
	}
}

const rejectedPrefix = "quality gate: "

// process optimizes one asset and returns its manifest entry.
func (r *runner) process(ctx context.Context, imp models.AssetImpact) models.ManifestEntry {
	e := models.ManifestEntry{AssetID: imp.AssetID, Asset: imp.StorageKey, OriginalKey: imp.StorageKey,
		Requests: imp.Requests, BytesDelivered: imp.CurrentBytes}
	skip := func(reason string) models.ManifestEntry {
		e.Operation, e.Status, e.Reason = models.OpSkipped, models.ManifestStatusSkipped, reason
		return e
	}
	fail := func(err error) models.ManifestEntry {
		e.Operation, e.Status, e.Reason = models.OpFailed, models.ManifestStatusFailed, providererr.Summarize(err).Message
		return e
	}

	a, err := r.d.DB.GetAsset(ctx, imp.AssetID)
	if err != nil {
		return fail(err)
	}
	e.StorageProvider, e.OriginalFormat = a.StorageProvider, a.Format
	sp := r.d.Storage[a.StorageProvider]
	if sp == nil {
		return fail(providererr.Configuration("optimize", "process", "storage provider "+a.StorageProvider+" is not open"))
	}

	// 1. Unchanged since the scan?
	meta, err := sp.GetMetadata(ctx, a.StorageKey)
	switch {
	case providererr.Is(err, providererr.KindNotFound):
		return skip("object no longer exists")
	case err != nil:
		return fail(err)
	case a.ETag != "" && meta.ETag != "" && meta.ETag != a.ETag:
		return skip("object changed since the scan; re-scan before optimizing")
	}

	rc, err := sp.Download(ctx, a.StorageKey, storage.DownloadOptions{MaxDownloadSize: r.d.Policy.Images.MaxDownloadBytes})
	if err != nil {
		return fail(err)
	}
	out, err := r.d.Optimizer.Optimize(ctx, rc, r.d.Policy)
	_ = rc.Close()
	if err != nil {
		return fail(err)
	}
	res := out.Result
	e.OriginalSize, e.OptimizedSize = res.OriginalSize, res.OptimizedSize
	e.OriginalFormat, e.OptimizedFormat = res.OriginalFormat, res.OptimizedFormat
	e.SSIM, e.PSNR = res.SSIM, res.PSNR
	e.OriginalHash, e.OptimizedHash = res.OriginalHash, res.OptimizedHash
	e.EncodedWidth, e.EncodedHeight, e.ContentType = res.EncodedWidth, res.EncodedHeight, out.ContentType
	e.OriginalWidth, e.OriginalHeight, e.Quality, e.OriginalETag = res.Width, res.Height, res.Quality, meta.ETag

	// 2. Quality gate.
	if res.Rejected {
		return skip(rejectedPrefix + res.Reason)
	}
	// Requests are unchanged by optimization; bytes per request scale with
	// the measured size ratio.
	if res.OriginalSize > 0 {
		after := int64(math.Round(float64(imp.CurrentBytes) * float64(res.OptimizedSize) / float64(res.OriginalSize)))
		e.EstimatedSavingsBytes = imp.CurrentBytes - after
	}

	// 3. Never the original key.
	key, err := OutputKey(r.o.KeyTemplate, a.StorageKey, res.OptimizedFormat)
	if err != nil {
		return fail(err)
	}
	e.OptimizedKey = key
	e.Operation, e.Status = models.OpGenerateCopy, models.ManifestStatusSuccess
	if !r.o.Apply {
		return e
	}

	w, ok := sp.(storage.Writer)
	if !ok {
		return fail(providererr.Unsupported(sp.Name(), "Put", "this storage provider cannot write"))
	}
	written, err := w.Put(ctx, key, bytes.NewReader(out.Data), int64(len(out.Data)), storage.PutOptions{
		ContentType:  out.ContentType,
		CacheControl: r.o.CacheControl,
		Metadata: map[string]string{
			"vyom_job":         r.job.ID,
			"vyom_source_key":  url.PathEscape(a.StorageKey),
			"vyom_source_etag": meta.ETag,
			"vyom_ssim":        strconv.FormatFloat(res.SSIM, 'f', 4, 64),
		},
	})
	switch {
	case providererr.Is(err, providererr.KindConflict):
		e.OptimizedKey = ""
		return skip("an object named " + key + " already exists; Vyom never overwrites")
	case err != nil:
		e.OptimizedKey = ""
		return fail(err)
	}
	e.OptimizedETag = written.ETag
	return e
}

// OutputKey names the optimized copy of key.
//
// Placeholders: {dir} (with trailing slash, or empty), {name} (file name
// without extension), {ext} (target extension) and {key} (the original key).
// When the result would equal the original key (same format, default
// template), ".optimized" is inserted before the extension.
func OutputKey(template, key, format string) (string, error) {
	dir, file := path.Split(key)
	ext := path.Ext(file)
	name := strings.TrimSuffix(file, ext)
	target := format
	switch format {
	case "jpeg":
		target = "jpg"
		if strings.EqualFold(ext, ".jpeg") {
			target = "jpeg"
		}
	case "":
		return "", providererr.Internal("optimize", "OutputKey", errors.New("empty target format"))
	}
	out := strings.NewReplacer("{dir}", dir, "{name}", name, "{ext}", target, "{key}", key).Replace(template)
	if out == key {
		out = dir + name + ".optimized." + target
	}
	out = strings.TrimPrefix(out, "/")
	if out == "" || out == key || strings.HasSuffix(out, "/") {
		return "", providererr.Configuration("optimize", "OutputKey",
			fmt.Sprintf("template %q gives %q for %q; it must name a new object", template, out, key))
	}
	return out, nil
}

// ValidateKeyTemplate rejects templates that cannot produce distinct keys.
func ValidateKeyTemplate(t string) error {
	if !strings.Contains(t, "{name}") && !strings.Contains(t, "{key}") {
		return providererr.Configuration("optimize", "template",
			fmt.Sprintf("output key template %q must contain {name} or {key}", t))
	}
	if strings.Contains(t, "..") {
		return providererr.Configuration("optimize", "template", "output key template must not contain '..'")
	}
	return nil
}

func resolveScan(ctx context.Context, db repository.DB, id string) (*models.ScanJob, error) {
	if id != "" {
		s, err := db.GetScan(ctx, id)
		if err != nil {
			return nil, err
		}
		if s.Status != models.ScanStatusCompleted && s.Status != models.ScanStatusPartial {
			return nil, providererr.Configuration("optimize", "scan", fmt.Sprintf("scan %s is %s and has no results", s.ID, s.Status))
		}
		return s, nil
	}
	s, err := db.LatestReportableScan(ctx)
	if providererr.Is(err, providererr.KindNotFound) {
		return nil, providererr.NotFound("optimize", "scan", "no completed scan yet; run 'vyom scan' first")
	}
	return s, err
}

// candidates returns the scan's opportunities in priority order.
func candidates(ctx context.Context, db repository.DB, scanID string, o Options) ([]models.AssetImpact, error) {
	want := map[string]bool{}
	for _, k := range o.Keys {
		want[k] = true
	}
	var out []models.AssetImpact
	for offset := 0; ; offset += models.MaxPageLimit {
		page, err := db.ListImpacts(ctx, scanID, models.PageRequest{Limit: models.MaxPageLimit, Offset: offset})
		if err != nil {
			return nil, err
		}
		for _, imp := range page.Items {
			if imp.PotentialSavings <= 0 || (len(want) > 0 && !want[imp.StorageKey]) {
				continue
			}
			out = append(out, imp)
			if len(out) >= o.Limit {
				return out, nil
			}
		}
		if len(page.Items) < models.MaxPageLimit {
			return out, nil
		}
	}
}
