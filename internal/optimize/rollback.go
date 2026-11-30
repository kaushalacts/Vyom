package optimize

import (
	"context"
	"fmt"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

// RollbackResult summarizes a rollback.
type RollbackResult struct {
	Deleted      int `json:"deleted"`
	AlreadyGone  int `json:"already_gone"`
	KeptModified int `json:"kept_modified"`
	Failed       int `json:"failed"`
}

// Rollback deletes the copies a job wrote, each only if it still has the
// ETag recorded when Vyom wrote it. Originals are never touched: only manifest
// entries with operation generate-copy are considered. Each deletion is
// recorded in the manifest as delete-copy.
func Rollback(ctx context.Context, d Deps, jobID string) (*models.OptimizationJob, RollbackResult, error) {
	var res RollbackResult
	if d.Now == nil {
		d.Now = time.Now
	}
	job, err := d.DB.GetOptimizationJob(ctx, jobID)
	if err != nil {
		return nil, res, err
	}
	if job.DryRun {
		return job, res, providererr.Configuration("optimize", "rollback", "job "+job.ID+" was a dry run and wrote nothing")
	}
	manifest, err := d.DB.GetManifest(ctx, jobID)
	if err != nil {
		return job, res, err
	}

	var log []models.ManifestEntry
	for _, e := range manifest {
		if e.Operation != models.OpGenerateCopy || e.Status != models.ManifestStatusSuccess || e.DryRun || e.OptimizedKey == "" {
			continue
		}
		out := models.ManifestEntry{
			JobID: job.ID, AssetID: e.AssetID, Asset: e.Asset, StorageProvider: e.StorageProvider,
			OriginalKey: e.OriginalKey, OptimizedKey: e.OptimizedKey, OptimizedETag: e.OptimizedETag,
			OriginalFormat: e.OriginalFormat, OptimizedFormat: e.OptimizedFormat,
			Operation: models.OpDeleteCopy, Timestamp: d.Now().UTC(),
		}
		if e.OptimizedKey == e.OriginalKey { // cannot happen; refuse loudly if it ever does
			out.Status, out.Reason = models.ManifestStatusFailed, "refusing to delete: copy key equals the original key"
			res.Failed++
			log = append(log, out)
			continue
		}
		del, ok := d.Storage[e.StorageProvider].(storage.Deleter)
		if !ok || e.OptimizedETag == "" {
			out.Status, out.Reason = models.ManifestStatusFailed, "storage provider is not open, cannot delete, or no ETag was recorded"
			res.Failed++
			log = append(log, out)
			continue
		}
		err := del.DeleteIfMatch(ctx, e.OptimizedKey, e.OptimizedETag)
		switch {
		case err == nil:
			out.Status = models.ManifestStatusRolledBack
			res.Deleted++
		case providererr.Is(err, providererr.KindNotFound):
			out.Status, out.Reason = models.ManifestStatusSkipped, "copy was already deleted"
			res.AlreadyGone++
		case providererr.Is(err, providererr.KindConflict):
			out.Status, out.Reason = models.ManifestStatusSkipped, "copy changed after Vyom wrote it; kept"
			res.KeptModified++
		case ctx.Err() != nil:
			return job, res, providererr.Wrap(ctx.Err(), "optimize", "rollback", providererr.KindCancelled)
		default:
			out.Status, out.Reason = models.ManifestStatusFailed, providererr.Summarize(err).Message
			res.Failed++
		}
		log = append(log, out)
	}

	if err := d.DB.AppendManifest(context.WithoutCancel(ctx), log); err != nil {
		return job, res, err
	}
	if res.Failed == 0 && res.KeptModified == 0 {
		job.Status = models.OptStatusRolledBack
	} else {
		job.Error = fmt.Sprintf("rollback incomplete: %d failed, %d kept because they changed", res.Failed, res.KeptModified)
	}
	if err := d.DB.UpdateOptimizationJob(context.WithoutCancel(ctx), job); err != nil {
		return job, res, err
	}
	return job, res, nil
}
