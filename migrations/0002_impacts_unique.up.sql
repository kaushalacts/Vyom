-- One impact row per asset per scan. UpsertImpactBatch relies on this
-- constraint for ON CONFLICT(asset_id, scan_id); without it every insert failed.
CREATE UNIQUE INDEX IF NOT EXISTS idx_impacts_asset_scan ON impacts(asset_id, scan_id);

-- Reports read one scan's impacts ordered by priority.
CREATE INDEX IF NOT EXISTS idx_impacts_scan_priority ON impacts(scan_id, priority_score DESC);
CREATE INDEX IF NOT EXISTS idx_assets_scan_bytes ON assets(scan_id, bytes_delivered DESC);
