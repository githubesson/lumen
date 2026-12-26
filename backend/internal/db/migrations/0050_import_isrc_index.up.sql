-- ISRC tags are free-form text too, so use a hash index as for import titles.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY tracks_import_isrc_idx
    ON tracks USING hash (upper(isrc))
    WHERE deleted_at IS NULL AND library_visible = TRUE AND source = 'local' AND isrc IS NOT NULL;
