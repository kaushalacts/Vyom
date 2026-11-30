DROP INDEX IF EXISTS idx_optimization_jobs_started;
ALTER TABLE manifest_entries DROP COLUMN content_type;
ALTER TABLE manifest_entries DROP COLUMN encoded_height;
ALTER TABLE manifest_entries DROP COLUMN encoded_width;
ALTER TABLE manifest_entries DROP COLUMN asset_id;
ALTER TABLE manifest_entries DROP COLUMN optimized_etag;
ALTER TABLE manifest_entries DROP COLUMN storage_provider;
