-- Deleting a track clears its downloads' track_id.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY artistgrid_downloads_track_idx ON artistgrid_downloads(track_id);
