package library

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/audiofile"
)

// LegacyAudioAt reports whether an earlier version ingested this path with
// tag.Sum. Only these files need to be read again with the legacy reader.
func (s *Store) LegacyAudioAt(ctx context.Context, path string) (bool, error) {
	var present bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tracks
			WHERE file_path = $1 AND source = 'local' AND octet_length(audio_sha256) = 20
		)`, path).Scan(&present)
	return present, err
}

type audioQuery interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// knownFileAudio recovers a successful ffmpeg identification from the same
// bytes. A track may since have been upgraded to a different recording.
func knownFileAudio(ctx context.Context, q audioQuery, file []byte) ([]byte, error) {
	var audio []byte
	err := q.QueryRow(ctx, `
		SELECT f.audio_sha256 FROM track_audio_files f
		JOIN tracks t ON t.id = f.track_id AND t.audio_sha256 = f.audio_sha256
		WHERE f.file_sha256 = $1 AND f.audio_sha256 <> $1
		ORDER BY t.deleted_at NULLS FIRST, t.created_at, t.id LIMIT 1`, file).Scan(&audio)
	if errors.Is(err, pgx.ErrNoRows) {
		return file, nil
	}
	return audio, err
}

// FileAudio identifies a file outside an import, including during moves
// and replacement checks.
func FileAudio(ctx context.Context, q audioQuery, path string) (string, error) {
	id, err := audiofile.Check(ctx, path)
	if err != nil {
		return "", err
	}
	return resolveFileAudio(ctx, q, id)
}

// An alias may still have the exact bytes of a track imported without
// ffmpeg even if ffmpeg is now able to identify the stream.
func aliasMatchesAudio(ctx context.Context, tx pgx.Tx, path, audio string) bool {
	id, err := audiofile.Identify(ctx, path)
	if err != nil {
		return false
	}
	if id.File != "" && id.File == audio {
		return true
	}
	sum, err := resolveFileAudio(ctx, tx, id)
	return err == nil && sum == audio
}

func resolveFileAudio(ctx context.Context, q audioQuery, id audiofile.Identity) (string, error) {
	if id.File == "" || id.File != id.Audio {
		return id.Audio, nil
	}
	file, err := hex.DecodeString(id.File)
	if err != nil {
		return "", err
	}
	audio, err := knownFileAudio(ctx, q, file)
	return hex.EncodeToString(audio), err
}

// ResolveAudio reconciles the complete file with its preferred audio stream
// before InsertTrack runs. The file lock serializes two readers when just
// one has working ffmpeg. The audio lock is the one InsertTrack uses.
func (t *TrackInsert) ResolveAudio(ctx context.Context, tx pgx.Tx, file, legacy []byte) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(encode($1::bytea, 'hex'), 1))`, file); err != nil {
		return err
	}
	if bytes.Equal(t.AudioSHA256, file) {
		audio, err := knownFileAudio(ctx, tx, file)
		if err != nil {
			return err
		}
		t.AudioSHA256 = audio
		if bytes.Equal(audio, file) {
			// A pre-migration stream identity has no file mapping yet. If
			// ffmpeg failed on this path we cannot tell which recording is
			// there. Leave the old row alone and retry on the next scan.
			var unknown bool
			err := tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM tracks t
					WHERE t.file_path = $1 AND t.source = 'local' AND t.audio_sha256 <> $2
					  AND octet_length(t.audio_sha256) = 32 AND t.deleted_at IS NULL
					  AND NOT EXISTS (
						SELECT 1 FROM track_audio_files f
						WHERE f.track_id = t.id AND f.audio_sha256 = t.audio_sha256
						  AND f.file_sha256 = t.audio_sha256
					  )
				)`, t.FilePath, file).Scan(&unknown)
			if err != nil {
				return err
			}
			if unknown {
				return errors.New("cannot verify existing recording without ffmpeg")
			}
			if len(legacy) == 0 {
				return nil
			}
		}
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(encode($1::bytea, 'hex'), 0))`, t.AudioSHA256); err != nil {
		return err
	}
	// The file and path indexes narrow the candidates, including a moved
	// fallback recording or a soft-deleted one. Only update a matching
	// identity. A path alone can belong to a different recording by now.
	tag, err := tx.Exec(ctx, `
		UPDATE tracks SET audio_sha256 = $1 WHERE id = (
			SELECT t.id FROM tracks t
			WHERE t.id IN (
				SELECT track_id FROM track_audio_files WHERE file_sha256 = $3
				UNION ALL SELECT id FROM tracks WHERE file_path = $4
			)
			  AND t.source = 'local' AND t.owner_id IS NOT DISTINCT FROM $2
			  AND (t.audio_sha256 = $3 OR (t.file_path = $4 AND t.audio_sha256 = $5))
			  AND t.audio_sha256 <> $1
			  AND NOT EXISTS (
				SELECT 1 FROM tracks p
				WHERE p.audio_sha256 = $1 AND p.deleted_at IS NULL
				  AND (p.owner_id = $2 OR (p.owner_id IS NULL AND $2 IS NULL))
			  )
			ORDER BY t.deleted_at NULLS FIRST, t.created_at, t.id LIMIT 1 FOR UPDATE
		)`, t.AudioSHA256, t.OwnerID, file, t.FilePath, legacy)
	if tag.RowsAffected() > 0 {
		// A rescan's snapshot of deleted tracks is keyed by the old value.
		t.Deleted = nil
	}
	return err
}

// RememberFileAudio records the verified association for this file, including
// aliases whose tags may differ from those of the canonical file.
func RememberFileAudio(ctx context.Context, tx pgx.Tx, trackID uuid.UUID, file, audio []byte) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO track_audio_files(track_id, file_sha256, audio_sha256) VALUES ($1, $2, $3)
		ON CONFLICT (track_id, file_sha256) DO UPDATE SET audio_sha256 = excluded.audio_sha256
		WHERE track_audio_files.audio_sha256 <> excluded.audio_sha256`, trackID, file, audio)
	return err
}
