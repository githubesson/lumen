-- The first two timeouts remain eligible for a later pass. A third
-- becomes a normal, requeueable failure. Results are scoped by audio hash.
ALTER TABLE audio_analysis ADD COLUMN timeout_count SMALLINT NOT NULL DEFAULT 0
    CHECK (timeout_count BETWEEN 0 AND 3);
