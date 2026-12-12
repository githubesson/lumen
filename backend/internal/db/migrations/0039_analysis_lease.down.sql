ALTER TABLE audio_analysis_job
    DROP CONSTRAINT analysis_lease_complete,
    DROP COLUMN lease_id,
    DROP COLUMN lease_until;
