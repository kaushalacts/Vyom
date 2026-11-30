-- Fields calibration needs to turn a measured encode back into a per-format
-- ratio (original dimensions and the quality used) and to tie a measurement
-- to the exact blob version it was taken from (original ETag).
ALTER TABLE manifest_entries ADD COLUMN original_width INTEGER NOT NULL DEFAULT 0;
ALTER TABLE manifest_entries ADD COLUMN original_height INTEGER NOT NULL DEFAULT 0;
ALTER TABLE manifest_entries ADD COLUMN quality INTEGER NOT NULL DEFAULT 0;
ALTER TABLE manifest_entries ADD COLUMN original_etag TEXT;
