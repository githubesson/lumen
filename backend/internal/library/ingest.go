package library

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// IngestFingerprint describes the file observed during a successful ingest.
// It is separate from file_size, which may belong to older deduplicated tags.
type IngestFingerprint struct {
	Size    int64
	MTimeNS int64
}

func SetIngestFingerprint(ctx context.Context, tx pgx.Tx, trackID uuid.UUID, path string, fingerprint *IngestFingerprint) error {
	var size, mtime *int64
	if fingerprint != nil {
		size, mtime = &fingerprint.Size, &fingerprint.MTimeNS
	}
	// Preserve the path representation used by InsertTrack. A duplicate must
	// never overwrite the canonical file's fingerprint.
	_, err := tx.Exec(ctx, `
		UPDATE tracks SET ingested_file_size = $3, ingested_mtime_ns = $4,
		    ingested_file_path = CASE WHEN $3::bigint IS NULL THEN NULL ELSE $2 END
		WHERE id = $1 AND file_path = $2 AND owner_id IS NULL AND source = 'local'`,
		trackID, path, size, mtime)
	return err
}

// IngestFingerprints loads one snapshot per rescan instead of querying once
// per file. Deleted, moved, private and previously failing files are retried.
func (s *Store) IngestFingerprints(ctx context.Context, roots []string) (map[string]IngestFingerprint, error) {
	out := make(map[string]IngestFingerprint)
	if len(roots) == 0 {
		return out, nil
	}
	cwd, cwdErr := os.Getwd()
	absolutePrefixes := make([]string, 0, len(roots))
	prefixes := make([]string, 0, 3*len(roots))
	for _, root := range roots {
		abs, err := filepath.Abs(root)
		if err != nil {
			continue // a relative root and no working directory: nothing to scan
		}
		prefix := strings.TrimSuffix(abs, string(filepath.Separator)) + string(filepath.Separator)
		absolutePrefixes = append(absolutePrefixes, prefix)
		prefixes = append(prefixes, prefix)
		// Ingest preserves relative MUSIC_PATH values in the database, while
		// the scanner compares absolute paths. Load both representations. A
		// working directory that is gone, or on another Windows volume, has no
		// relative one.
		if cwdErr != nil {
			continue
		}
		rel, err := filepath.Rel(cwd, abs)
		if err != nil {
			continue
		}
		if rel == "." {
			// Files directly under cwd have no directory prefix. Scope the
			// resulting candidates against absolute roots below.
			prefixes = append(prefixes, "")
		} else {
			rel += string(filepath.Separator)
			prefixes = append(prefixes, rel, "."+string(filepath.Separator)+rel)
		}
	}
	rows, err := s.db.Query(ctx, `
		SELECT t.file_path, t.ingested_file_size, t.ingested_mtime_ns
		FROM tracks t
		WHERE t.deleted_at IS NULL AND t.owner_id IS NULL AND t.source = 'local'
		  AND t.ingested_file_size IS NOT NULL AND t.ingested_mtime_ns IS NOT NULL
		  AND t.ingested_file_path = t.file_path AND t.duration_ms > 0
		  AND EXISTS (SELECT 1 FROM unnest($1::text[]) p WHERE starts_with(t.file_path, p))
		  AND NOT EXISTS (SELECT 1 FROM ingest_errors e WHERE e.file_path = t.file_path)`, prefixes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		var fingerprint IngestFingerprint
		if err := rows.Scan(&path, &fingerprint.Size, &fingerprint.MTimeNS); err != nil {
			return nil, err
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		for _, prefix := range absolutePrefixes {
			if strings.HasPrefix(abs, prefix) {
				out[abs] = fingerprint
				break
			}
		}
	}
	return out, rows.Err()
}

// IngestedAlias identifies a copy whose audio and tags have been read.
type IngestedAlias struct {
	TrackID      uuid.UUID
	OriginalPath string
	AudioSHA256  []byte
	Full         Fullness
	HasISRC      bool
}

// AliasCurrent checks a single remembered copy at its turn in a rescan.
// Both paths must still belong to this track alone. Leave tag swaps, old
// unranked aliases and copies that could now supply missing metadata to ingest.
func (s *Store) AliasCurrent(ctx context.Context, path string, a IngestedAlias, fp IngestFingerprint) (bool, error) {
	var current bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tracks t JOIN track_aliases al ON al.track_id = t.id
			WHERE t.id = $1 AND t.file_path = $2 AND al.file_path = $3
			  AND t.deleted_at IS NULL AND t.source = 'local' AND t.owner_id IS NULL
			  AND t.audio_sha256 = $4 AND t.duration_ms > 0
			  AND t.ingested_file_path = t.file_path AND t.ingested_file_size = $5 AND t.ingested_mtime_ns = $6
			  AND NOT al.tags_swapped AND NOT al.unranked
			  AND (t.metadata_edited_at IS NOT NULL OR ROW($7::boolean, $8::boolean) <= ROW(`+trackHasArtists+`, `+trackHasAlbum+`))
			  AND (NOT $9::boolean OR COALESCE(t.isrc, '') <> '')
			  AND NOT EXISTS (SELECT 1 FROM ingest_errors WHERE file_path IN ($2, $3))
			  AND NOT EXISTS (SELECT 1 FROM tracks WHERE file_path IN ($2, $3) AND id <> $1)
			  AND NOT EXISTS (SELECT 1 FROM track_aliases WHERE file_path IN ($2, $3) AND track_id <> $1)
		)`, a.TrackID, a.OriginalPath, path, a.AudioSHA256, fp.Size, fp.MTimeNS, a.Full.HasArtists, a.Full.HasAlbum, a.HasISRC).Scan(&current)
	return current, err
}
