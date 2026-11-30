-- Fields a safe rollback needs: where the copy lives and the ETag it had when
-- Vyom wrote it (delete only if unchanged), plus measured output dimensions.
ALTER TABLE manifest_entries ADD COLUMN storage_provider TEXT;
ALTER TABLE manifest_entries ADD COLUMN optimized_etag TEXT;
ALTER TABLE manifest_entries ADD COLUMN asset_id TEXT;
ALTER TABLE manifest_entries ADD COLUMN encoded_width INTEGER NOT NULL DEFAULT 0;
ALTER TABLE manifest_entries ADD COLUMN encoded_height INTEGER NOT NULL DEFAULT 0;
ALTER TABLE manifest_entries ADD COLUMN content_type TEXT;

CREATE INDEX IF NOT EXISTS idx_optimization_jobs_started ON optimization_jobs(started_at DESC);
