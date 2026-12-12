-- Reserve one decoder across backend processes without holding a connection
-- during filesystem access. A crashed worker's reservation expires.
ALTER TABLE audio_analysis_job
    ADD COLUMN lease_id UUID,
    ADD COLUMN lease_until TIMESTAMPTZ,
    ADD CONSTRAINT analysis_lease_complete CHECK ((lease_id IS NULL) = (lease_until IS NULL));
