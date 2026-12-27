-- Keep the same visible error when returning to a single status field.
UPDATE lastfm_connections SET last_error = now_playing_error
WHERE NULLIF(last_error, '') IS NULL AND now_playing_error IS NOT NULL;
ALTER TABLE lastfm_connections DROP COLUMN now_playing_error;
