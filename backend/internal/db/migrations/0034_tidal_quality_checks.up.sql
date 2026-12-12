-- Keep the latest playlist check separate from tidal_downloads. A failed
-- upgrade must never hide or invalidate a playable library copy.
CREATE TABLE tidal_quality_checks (
    playlist_id UUID NOT NULL REFERENCES playlists(id) ON DELETE CASCADE,
    tidal_id TEXT NOT NULL REFERENCES tidal_downloads(tidal_id) ON DELETE CASCADE,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'unchanged', 'upgraded', 'failed')),
    PRIMARY KEY (playlist_id, tidal_id)
);
CREATE INDEX tidal_quality_checks_pending_idx ON tidal_quality_checks(requested_at, tidal_id)
    WHERE status = 'pending';
