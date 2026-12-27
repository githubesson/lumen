package library

import (
	"context"
	"encoding/hex"
	"errors"
	"os"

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

// WholeFileAliases maps each copy to the originals still identified by
// their file bytes. A retagged copy alone cannot upgrade their identity.
func (s *Store) WholeFileAliases(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT a.file_path, t.file_path FROM track_aliases a JOIN tracks t ON t.id = a.track_id
		JOIN track_audio_files f ON f.track_id = t.id AND f.file_sha256 = t.audio_sha256
		WHERE f.audio_sha256 = t.audio_sha256 AND t.deleted_at IS NULL
		  AND t.owner_id IS NULL AND t.source = 'local' AND a.file_path <> t.file_path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := make(map[string][]string)
	for rows.Next() {
		var path, original string
		if err := rows.Scan(&path, &original); err != nil {
			return nil, err
		}
		paths[path] = append(paths[path], original)
	}
	return paths, rows.Err()
}

type audioQuery interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// ErrUnverifiedAudio means a fallback cannot disprove a stream identity.
// Leave the recording alone until the next successful read.
var ErrUnverifiedAudio = errors.New("cannot verify existing recording without ffmpeg")

// FileAudio identifies a file outside an import, including during moves
// and replacement checks.
func FileAudio(ctx context.Context, q audioQuery, path string) (string, error) {
	id, err := audiofile.Check(ctx, path)
	if err != nil {
		return "", err
	}
	return resolveFileAudio(ctx, q, path, id)
}

// A failed comparison must stop a purge. Only a verified mismatch allows the
// caller to disregard an existing copy.
func (p *RootPurge) aliasMatchesAudio(ctx context.Context, q audioQuery, c rootCopy, id audiofile.Identity) (bool, error) {
	if len(c.Audio) != 40 && len(c.Audio) != 64 {
		return false, errors.New("unknown recording checksum")
	}
	if len(c.Audio) == 40 {
		if _, err := p.observe(c.Original); err != nil {
			return false, err
		}
		return legacyAliasMatches(ctx, id, c.Path, c.Original, c.Audio, c.OriginalSize)
	}
	if c.WholeFile {
		// Different file bytes can be a tag edit. Only compare streams if
		// the original still has the bytes that established this track.
		if id.Fallback {
			return false, ErrUnverifiedAudio
		}
		if _, err := p.observe(c.Original); err != nil {
			return false, err
		}
		src, err := audiofile.Identify(ctx, c.Original)
		if err != nil {
			return false, err
		}
		if src.File != c.Audio || src.Fallback {
			return false, ErrUnverifiedAudio
		}
		return src.Audio == id.Audio, nil
	}
	if id.Audio == c.Audio || id.File == c.Audio || id.Media == c.Audio {
		return true, nil
	}
	if !id.Fallback {
		return false, nil
	}
	sum, err := resolveFileAudio(ctx, q, c.Original, id)
	return sum == c.Audio, err
}

// tag.Sum may cover just the first fragment. Verify the original against
// the old row, then compare both complete recordings. A promoted alias must
// also be able to upgrade the old row on its next ingest.
func legacyAliasMatches(ctx context.Context, id audiofile.Identity, path, original, audio string, originalSize int64) (bool, error) {
	src, err := audiofile.Identify(ctx, original)
	if errors.Is(err, os.ErrNotExist) && id.LegacyM4A == audio {
		// A registered alias with a complete media match can survive loss
		// of the original if the original's recorded size agrees as well.
		info, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		if info.Size() == originalSize {
			return true, nil
		}
		return false, errors.New("missing original for legacy recording")
	}
	if err != nil {
		return false, err
	}
	old, err := audiofile.LegacySum(ctx, original)
	if err != nil {
		return false, err
	}
	if old != audio {
		return false, errors.New("original no longer matches its legacy audio checksum")
	}
	switch {
	case id.File != "" && id.File == src.File:
		return true, nil
	case !id.Fallback && !src.Fallback:
		if id.Audio != src.Audio {
			return false, nil
		}
	case id.Media != "" && src.Media != "":
		if id.Media != src.Media {
			return false, nil
		}
	default:
		return false, ErrUnverifiedAudio
	}
	copySum, err := audiofile.LegacySum(ctx, path)
	if err != nil {
		return false, err
	}
	if copySum != audio {
		return false, errors.New("rescan to upgrade the legacy recording before switching copies")
	}
	return true, nil
}

func resolveFileAudio(ctx context.Context, q audioQuery, path string, id audiofile.Identity) (string, error) {
	if !id.Fallback {
		return id.Audio, nil
	}
	// Prefer a verified stream hash for these bytes, including another
	// copy with different tags. Ignore stale associations after an upgrade.
	var known string
	err := q.QueryRow(ctx, `
		SELECT encode(f.audio_sha256, 'hex') FROM track_audio_files f
		JOIN tracks t ON t.id = f.track_id AND t.audio_sha256 = f.audio_sha256
		WHERE (f.file_sha256 = decode($1, 'hex') OR f.media_sha256 = decode(NULLIF($2, ''), 'hex'))
		  AND f.audio_sha256 <> f.file_sha256 AND f.audio_sha256 IS DISTINCT FROM f.media_sha256
		ORDER BY t.deleted_at NULLS FIRST, t.created_at, t.id LIMIT 1`, id.File, id.Media).Scan(&known)
	if err == nil {
		return known, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// A pre-migration stream has no mapping. A soft-deleted track can
	// still come back at this path, so don't install a new fallback row
	// whose successful-ingest fingerprint would hide it on later rescans.
	var unknown bool
	err = q.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tracks t
			WHERE t.file_path = $1 AND t.source = 'local' AND octet_length(t.audio_sha256) = 32
			  AND t.audio_sha256 <> decode($2, 'hex') AND t.audio_sha256 <> decode($3, 'hex')
			  AND NOT EXISTS (
				SELECT 1 FROM track_audio_files f
				WHERE f.track_id = t.id AND f.audio_sha256 = t.audio_sha256
				  AND (f.file_sha256 = t.audio_sha256 OR ($4 AND f.media_sha256 = t.audio_sha256))
			  )
		)`, path, id.Audio, id.File, id.Media != "").Scan(&unknown)
	if err != nil {
		return "", err
	}
	if unknown {
		return "", ErrUnverifiedAudio
	}
	return id.Audio, nil
}

// ResolveAudio reconciles the complete file with its preferred audio stream
// before InsertTrack runs. Serialize copies of the same media even when just
// one reader has working ffmpeg. The audio lock is the one InsertTrack uses.
func (t *TrackInsert) ResolveAudio(ctx context.Context, tx pgx.Tx, id audiofile.Identity, legacy []byte) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(COALESCE(NULLIF($1, ''), $2), 1))`, id.Media, id.File); err != nil {
		return err
	}
	if id.Fallback {
		sum, err := resolveFileAudio(ctx, tx, t.FilePath, id)
		if err != nil {
			return err
		}
		if t.AudioSHA256, err = hex.DecodeString(sum); err != nil {
			return err
		}
		if sum == id.File && len(legacy) == 0 {
			return nil
		}
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(encode($1::bytea, 'hex'), 0))`, t.AudioSHA256); err != nil {
		return err
	}
	// A fallback can be promoted, but never take the stream hash from a
	// deleted recording: InsertTrack must revive that row with its history.
	// An old tag.Sum can follow a move only for a complete, single mdat
	// with the same file size and, when recorded, modification time.
	var mtime *int64
	if t.Fingerprint != nil {
		mtime = &t.Fingerprint.MTimeNS
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tracks SET audio_sha256 = $1 WHERE id = (
			SELECT t.id FROM tracks t
			WHERE t.id IN (
				SELECT track_id FROM track_audio_files
				WHERE file_sha256 = decode($3, 'hex') OR media_sha256 = decode(NULLIF($6, ''), 'hex')
				UNION ALL SELECT id FROM tracks WHERE file_path = $4
				UNION ALL SELECT id FROM tracks WHERE $7 AND audio_sha256 = $5 AND deleted_at IS NULL
				  AND (owner_id = $2 OR (owner_id IS NULL AND $2 IS NULL))
			)
			  AND t.source = 'local' AND t.owner_id IS NOT DISTINCT FROM $2
			  AND (t.audio_sha256 = decode($3, 'hex') OR t.audio_sha256 = decode(NULLIF($6, ''), 'hex')
			    OR (t.audio_sha256 = $5 AND (
			      (t.file_path = $4 AND ($7 OR (t.ingested_file_size = $8 AND t.ingested_mtime_ns = $9)))
			      OR ($7 AND t.file_size = $8 AND (t.ingested_mtime_ns IS NULL OR t.ingested_mtime_ns = $9))
			    )))
			  AND t.audio_sha256 <> $1
			  AND NOT EXISTS (
				SELECT 1 FROM tracks p
				WHERE p.audio_sha256 = $1 AND p.owner_id IS NOT DISTINCT FROM t.owner_id
			  )
			ORDER BY t.deleted_at NULLS FIRST, t.created_at, t.id LIMIT 1 FOR UPDATE
		)`, t.AudioSHA256, t.OwnerID, id.File, t.FilePath, legacy, id.Media,
		id.LegacyM4A != "", t.FileSize, mtime)
	if tag.RowsAffected() > 0 {
		// A rescan's snapshot of deleted tracks is keyed by the old value.
		t.Deleted = nil
	}
	return err
}

// RememberFileAudio records the verified association for this file, including
// aliases whose tags may differ from those of the canonical file.
func RememberFileAudio(ctx context.Context, tx pgx.Tx, trackID uuid.UUID, id audiofile.Identity, audio []byte) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO track_audio_files(track_id, file_sha256, media_sha256, audio_sha256)
		VALUES ($1, decode($2, 'hex'), decode(NULLIF($3, ''), 'hex'), $4)
		ON CONFLICT (track_id, file_sha256) DO UPDATE
		SET audio_sha256 = excluded.audio_sha256, media_sha256 = excluded.media_sha256
		WHERE track_audio_files.audio_sha256 <> excluded.audio_sha256
		   OR track_audio_files.media_sha256 IS DISTINCT FROM excluded.media_sha256`, trackID, id.File, id.Media, audio)
	return err
}
