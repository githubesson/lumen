-- All M4A media blocks, independent of title, artwork and other tags.
ALTER TABLE track_audio_files ADD COLUMN media_sha256 BYTEA;
CREATE INDEX track_audio_files_media_idx ON track_audio_files(media_sha256) WHERE media_sha256 IS NOT NULL;
