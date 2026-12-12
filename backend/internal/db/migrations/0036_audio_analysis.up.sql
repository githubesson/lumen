-- Only local, visible tracks are sampled. A changed audio hash invalidates
-- both a success and a failure without invalidating metadata-only edits.
CREATE TABLE audio_analysis (
    track_id UUID PRIMARY KEY REFERENCES tracks(id) ON DELETE CASCADE,
    audio_sha256 BYTEA NOT NULL,
    bpm REAL,
    energy REAL,
    brightness REAL,
    error TEXT,
    elapsed_ms INTEGER NOT NULL,
    CHECK (error IS NOT NULL OR (energy IS NOT NULL AND brightness IS NOT NULL))
);

-- A benchmark has a persistent budget. Restarting the process cannot turn
-- it into a full backfill. Running also watches for new or changed files.
CREATE TABLE audio_analysis_job (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    mode TEXT NOT NULL DEFAULT 'off' CHECK (mode IN ('off', 'sample', 'running', 'paused')),
    sample_left INTEGER NOT NULL DEFAULT 0 CHECK (sample_left >= 0),
    CHECK ((mode = 'sample') = (sample_left > 0))
);
INSERT INTO audio_analysis_job DEFAULT VALUES;
