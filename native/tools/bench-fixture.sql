-- Metadata only, in the private database started by bench-server.sh.
-- A 10,000-track library, a long playlist, and a fully populated Favorites.
BEGIN;
UPDATE users SET must_reset_password = false WHERE username = 'bench';
INSERT INTO artists (id, name)
SELECT md5('artist-' || i)::uuid, 'Artist ' || i FROM generate_series(0, 199) AS i;
INSERT INTO albums (id, title, album_artist_id)
SELECT md5('album-' || i)::uuid, 'Record ' || i, md5('artist-' || i % 200)::uuid
FROM generate_series(0, 833) AS i;
INSERT INTO tracks (id, album_id, title, track_no, duration_ms, file_path, file_size, format, sample_rate, channels, audio_sha256)
SELECT md5('track-' || i)::uuid, md5('album-' || i / 12)::uuid, 'Track ' || i || ' · Édition',
       1 + i % 12, 180000 + i, '/music/' || i || '.flac', 25434030, 'flac', 44100, 2, sha256(i::text::bytea)
FROM generate_series(0, 9999) AS i;
INSERT INTO track_artists (track_id, artist_id) SELECT t.id, a.album_artist_id FROM tracks t JOIN albums a ON a.id = t.album_id;
INSERT INTO playlists (id, owner_id, name) SELECT '00000000-0000-4000-8000-000000000001', id, 'Long playlist' FROM users WHERE username = 'bench';
INSERT INTO playlist_tracks (playlist_id, position, track_id, added_by, added_at)
SELECT id, i, md5('track-' || i)::uuid, owner_id, '2026-03-30 06:00:00+00'::timestamptz + interval '1 second' * i
FROM playlists CROSS JOIN generate_series(0, 9999) AS i;
INSERT INTO user_track_stats (user_id, track_id, play_count, favorited, favorited_at)
SELECT id, md5('track-' || i)::uuid, i % 15, true, '2026-03-30 06:00:00+00'::timestamptz + interval '1 second' * i
FROM users CROSS JOIN generate_series(0, 9999) AS i WHERE username = 'bench';
COMMIT;
ANALYZE;
