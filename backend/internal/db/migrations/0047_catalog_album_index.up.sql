-- The albums list checks each album for a track the viewer can see, and both
-- the album and the track totals are counted from the index alone.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY tracks_visible_album_idx
    ON tracks(album_id, owner_id)
    WHERE deleted_at IS NULL AND library_visible = TRUE;
