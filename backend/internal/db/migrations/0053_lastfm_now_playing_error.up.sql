-- A now-playing update and a scrobble can fail and recover independently.
ALTER TABLE lastfm_connections ADD COLUMN now_playing_error TEXT;
