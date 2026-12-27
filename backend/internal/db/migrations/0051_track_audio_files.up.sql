-- Different tags can give the same recording several file identities. Keep
-- the audio identity as well, so replacing a track's audio invalidates the
-- association without having to consult or update its older files.
CREATE TABLE track_audio_files (
    track_id UUID NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
    file_sha256 BYTEA NOT NULL,
    audio_sha256 BYTEA NOT NULL,
    PRIMARY KEY (track_id, file_sha256)
);

CREATE INDEX track_audio_files_file_idx ON track_audio_files(file_sha256);
