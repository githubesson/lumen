-- Playlist imports compare folded titles for equality. Hash indexes accept
-- long tags and PostgreSQL rechecks the full text on a hash hit.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY tracks_import_title_idx
    ON tracks USING hash (lower(regexp_replace(title,'[[:space:][:punct:]]+','','g')))
    WHERE deleted_at IS NULL AND library_visible = TRUE AND source = 'local';
