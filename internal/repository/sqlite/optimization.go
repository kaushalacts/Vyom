package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

func (d *DB) CreateOptimizationJob(ctx context.Context, job *models.OptimizationJob) error {
	if job.ID == "" {
		job.ID = models.NewID(models.PrefixOptimizationJob)
	}
	countsJSON, _ := json.Marshal(job.Counts)
	_, err := d.q.ExecContext(ctx, `
		INSERT INTO optimization_jobs (id, dry_run, status, policy_name, scan_id, counts_json,
			started_at, error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, job.ID, job.DryRun, job.Status, job.Policy, nullString(job.ScanID),
		string(countsJSON), job.StartedAt.UTC().Format(time.RFC3339), job.Error)
	if err != nil {
		return providererr.Wrap(err, "sqlite", "CreateOptimizationJob", providererr.KindInternal)
	}
	return nil
}

func (d *DB) UpdateOptimizationJob(ctx context.Context, job *models.OptimizationJob) error {
	countsJSON, _ := json.Marshal(job.Counts)
	var finishedAt any
	if job.FinishedAt != nil {
		finishedAt = job.FinishedAt.UTC().Format(time.RFC3339)
	}
	_, err := d.q.ExecContext(ctx, `
		UPDATE optimization_jobs SET dry_run = ?, status = ?, policy_name = ?, scan_id = ?,
			counts_json = ?, finished_at = ?, error = ?
		WHERE id = ?
	`, job.DryRun, job.Status, job.Policy, nullString(job.ScanID),
		string(countsJSON), finishedAt, job.Error, job.ID)
	if err != nil {
		return providererr.Wrap(err, "sqlite", "UpdateOptimizationJob", providererr.KindInternal)
	}
	return nil
}

func (d *DB) GetOptimizationJob(ctx context.Context, id string) (*models.OptimizationJob, error) {
	row := d.q.QueryRowContext(ctx, `
		SELECT id, dry_run, status, policy_name, scan_id, counts_json, started_at, finished_at, error
		FROM optimization_jobs WHERE id = ?
	`, id)
	return scanOptJob(row)
}

func (d *DB) ListOptimizationJobs(ctx context.Context, p models.PageRequest) (*models.OptimizationJobPage, error) {
	p = p.Normalize()
	var total int64
	if err := d.q.QueryRowContext(ctx, "SELECT COUNT(*) FROM optimization_jobs").Scan(&total); err != nil {
		return nil, providererr.Wrap(err, "sqlite", "ListOptimizationJobs:count", providererr.KindInternal)
	}

	order, err := orderBy(p, []string{"started_at", "finished_at", "status"}, "started_at DESC")
	if err != nil {
		return nil, err
	}
	rows, err := d.q.QueryContext(ctx, fmt.Sprintf(`
		SELECT id, dry_run, status, policy_name, scan_id, counts_json, started_at, finished_at, error
		FROM optimization_jobs
		ORDER BY %s, id DESC
		LIMIT ? OFFSET ?
	`, order), p.Limit, p.Offset)
	if err != nil {
		return nil, providererr.Wrap(err, "sqlite", "ListOptimizationJobs:query", providererr.KindInternal)
	}
	defer rows.Close()

	items := []models.OptimizationJob{}
	for rows.Next() {
		j, err := scanOptJob(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *j)
	}
	return &models.OptimizationJobPage{Items: items, Page: models.NewPageInfo(p, len(items), total)}, nil
}

func (d *DB) AppendManifest(ctx context.Context, entries []models.ManifestEntry) error {
	if len(entries) == 0 {
		return nil
	}
	return d.inTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO manifest_entries (id, job_id, asset, original_size, optimized_size,
			original_format, optimized_format, ssim, psnr, original_key, optimized_key,
			original_hash, optimized_hash, requests, bytes_delivered, estimated_savings_bytes,
			timestamp, operation, status, dry_run, reason, storage_provider, optimized_etag,
			asset_id, encoded_width, encoded_height, content_type,
			original_width, original_height, quality, original_etag)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
		if err != nil {
			return providererr.Wrap(err, "sqlite", "AppendManifest:prepare", providererr.KindInternal)
		}
		defer stmt.Close()

		for _, e := range entries {
			id := models.NewID(models.PrefixOptimizationResult)
			_, err := stmt.ExecContext(ctx, id, e.JobID, e.Asset, e.OriginalSize, e.OptimizedSize,
				e.OriginalFormat, e.OptimizedFormat, e.SSIM, e.PSNR, e.OriginalKey,
				e.OptimizedKey, e.OriginalHash, e.OptimizedHash, e.Requests, e.BytesDelivered,
				e.EstimatedSavingsBytes, e.Timestamp.UTC().Format(time.RFC3339), e.Operation,
				e.Status, e.DryRun, e.Reason, e.StorageProvider, e.OptimizedETag,
				e.AssetID, e.EncodedWidth, e.EncodedHeight, e.ContentType,
				e.OriginalWidth, e.OriginalHeight, e.Quality, e.OriginalETag)
			if err != nil {
				return providererr.Wrap(err, "sqlite", "AppendManifest:exec", providererr.KindInternal)
			}
		}
		return nil
	})
}

// ListMeasurements returns every manifest entry that records a real encode:
// written or dry-run copies and quality-gate rejections, newest first.
// Calibration learns size ratios from them.
func (d *DB) ListMeasurements(ctx context.Context) ([]models.ManifestEntry, error) {
	return d.queryManifest(ctx, `
		WHERE original_size > 0 AND optimized_size > 0
		  AND (operation = 'generate-copy' OR (operation = 'skipped' AND reason LIKE 'quality gate:%'))
		ORDER BY timestamp DESC, rowid DESC`)
}

func (d *DB) GetManifest(ctx context.Context, jobID string) ([]models.ManifestEntry, error) {
	return d.queryManifest(ctx, "WHERE job_id = ? ORDER BY timestamp, rowid", jobID)
}

func (d *DB) queryManifest(ctx context.Context, where string, args ...any) ([]models.ManifestEntry, error) {
	rows, err := d.q.QueryContext(ctx, `
		SELECT id, job_id, asset, original_size, optimized_size, original_format, optimized_format,
			ssim, psnr, original_key, optimized_key, original_hash, optimized_hash,
			requests, bytes_delivered, estimated_savings_bytes, timestamp, operation, status, dry_run, reason,
			COALESCE(storage_provider, ''), COALESCE(optimized_etag, ''), COALESCE(asset_id, ''),
			encoded_width, encoded_height, COALESCE(content_type, ''),
			original_width, original_height, quality, COALESCE(original_etag, '')
		FROM manifest_entries `+where, args...)
	if err != nil {
		return nil, providererr.Wrap(err, "sqlite", "Manifest:query", providererr.KindInternal)
	}
	defer rows.Close()

	items := []models.ManifestEntry{}
	for rows.Next() {
		var e models.ManifestEntry
		var ts string
		if err := rows.Scan(
			&e.ID, &e.JobID, &e.Asset, &e.OriginalSize, &e.OptimizedSize,
			&e.OriginalFormat, &e.OptimizedFormat, &e.SSIM, &e.PSNR,
			&e.OriginalKey, &e.OptimizedKey, &e.OriginalHash, &e.OptimizedHash,
			&e.Requests, &e.BytesDelivered, &e.EstimatedSavingsBytes,
			&ts, &e.Operation, &e.Status, &e.DryRun, &e.Reason,
			&e.StorageProvider, &e.OptimizedETag, &e.AssetID, &e.EncodedWidth, &e.EncodedHeight, &e.ContentType,
			&e.OriginalWidth, &e.OriginalHeight, &e.Quality, &e.OriginalETag,
		); err != nil {
			return nil, providererr.Wrap(err, "sqlite", "Manifest:scan", providererr.KindMalformedResponse)
		}
		e.Timestamp, _ = time.Parse(time.RFC3339, ts)
		items = append(items, e)
	}
	return items, nil
}

func scanOptJob(scanner interface {
	Scan(dest ...any) error
}) (*models.OptimizationJob, error) {
	var j models.OptimizationJob
	var countsJSON, startedAt string
	var finishedAt sql.NullString
	var scanID, jobErr, policyName sql.NullString
	err := scanner.Scan(
		&j.ID, &j.DryRun, &j.Status, &policyName, &scanID,
		&countsJSON, &startedAt, &finishedAt, &jobErr,
	)
	j.ScanID, j.Error, j.Policy = scanID.String, jobErr.String, policyName.String
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, providererr.NotFound("sqlite", "GetOptimizationJob", "")
		}
		return nil, providererr.Wrap(err, "sqlite", "ScanOptimizationJob", providererr.KindMalformedResponse)
	}
	_ = json.Unmarshal([]byte(countsJSON), &j.Counts)
	j.StartedAt, _ = time.Parse(time.RFC3339, startedAt)
	if finishedAt.Valid && finishedAt.String != "" {
		t, _ := time.Parse(time.RFC3339, finishedAt.String)
		j.FinishedAt = &t
	}
	return &j, nil
}
