package library

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/dbtext"
)

// MoveTrack makes t's file, which holds the track's audio, the track's own in
// place of one that is gone, and brings the track back if it was
// soft-deleted. A file that was rewritten since the track last had it read
// brings its tags along: someone corrected them. They give way only to ones
// set on purpose and to fuller ones. A file that was just moved leaves the
// track's tags alone, which may be from elsewhere, like an attached album.
func MoveTrack(ctx context.Context, q pgx.Tx, trackID uuid.UUID, t TrackInsert) error {
	if err := cleanTrackFilePath(&t); err != nil {
		return err
	}
	last, err := TrackFingerprint(ctx, q, trackID)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `
		UPDATE tracks SET
			file_path = $2, file_size = $3, format = $4,
			duration_ms = COALESCE(NULLIF($5,0), duration_ms), bitrate = COALESCE(NULLIF($6,0), bitrate),
			sample_rate = COALESCE(NULLIF($7,0), sample_rate),
			channels = COALESCE(NULLIF($8,0)::smallint, channels), bit_depth = COALESCE(NULLIF($9,0), bit_depth),
			ingested_file_path = NULL, ingested_file_size = NULL, ingested_mtime_ns = NULL,
			deleted_at = NULL, updated_at = NOW()
		WHERE id = $1`,
		trackID, t.FilePath, t.FileSize, dbtext.Clean(t.Format), t.DurationMS, t.Bitrate,
		t.SampleRate, t.Channels, t.BitDepth); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM track_aliases WHERE track_id = $1 AND file_path = $2`, trackID, t.FilePath); err != nil {
		return err
	}
	if last == nil || t.Fingerprint == nil || !last.rewritten(*t.Fingerprint) {
		return nil
	}
	t.retagged = true
	_, _, err = AdoptDuplicate(ctx, q, trackID, t.Full, t, t.ArtistIDs, t.ArtistRoles, false)
	return err
}

// rewritten reports whether a file moved from where it was f was written to
// since. Its new drive may store times less precisely, to 2 seconds at worst.
func (f IngestFingerprint) rewritten(now IngestFingerprint) bool {
	apart := time.Duration(now.MTimeNS - f.MTimeNS).Abs()
	return now.Size != f.Size || apart >= 2*time.Second
}

// DeletedTracks lists the shared tracks that were soft-deleted when it was
// loaded, by audio. A rescan loads it once: there is no index to look one up
// by, and reading all of them for each new file is slow after a whole folder
// was removed.
type DeletedTracks struct {
	LoadedAt time.Time // the database's clock
	ids      map[string][]uuid.UUID
}

func (s *Store) DeletedTracks(ctx context.Context) (*DeletedTracks, error) {
	d := &DeletedTracks{ids: map[string][]uuid.UUID{}}
	if err := s.db.QueryRow(ctx, `SELECT NOW()`).Scan(&d.LoadedAt); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT id, audio_sha256 FROM tracks
		WHERE deleted_at IS NOT NULL AND owner_id IS NULL AND source = 'local' AND audio_sha256 IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var audio []byte
		if err := rows.Scan(&id, &audio); err != nil {
			return nil, err
		}
		d.ids[string(audio)] = append(d.ids[string(audio)], id)
	}
	return d, rows.Err()
}

// Upload is a file a user uploaded for themselves.
type Upload struct {
	Path    string
	OwnerID uuid.UUID
}

// DeletedUploads lists the files of soft-deleted personal uploads, but for
// songs that their owner has from elsewhere.
func (s *Store) DeletedUploads(ctx context.Context) ([]Upload, error) {
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT d.file_path, d.owner_id FROM tracks d
		WHERE d.deleted_at IS NOT NULL AND d.owner_id IS NOT NULL AND d.source = 'local'
		  AND NOT EXISTS (
		      SELECT 1 FROM tracks l
		      WHERE l.audio_sha256 = d.audio_sha256 AND l.deleted_at IS NULL
		        AND (l.owner_id IS NULL OR l.owner_id = d.owner_id))`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Upload])
}

// reviveTrack brings back the soft-deleted track t's file belongs to, with
// that file: one with the same audio and the same owner, so a personal upload
// only ever comes back for its own user. uuid.Nil when there is none. The
// caller has made sure that no live track has the audio.
func reviveTrack(ctx context.Context, q pgx.Tx, t TrackInsert) (uuid.UUID, error) {
	const deleted = `
		SELECT id FROM tracks
		WHERE deleted_at IS NOT NULL
		  AND audio_sha256 = $1 AND owner_id IS NOT DISTINCT FROM $2 AND source = 'local'
		  AND `
	const newest = ` ORDER BY deleted_at DESC, id LIMIT 1 FOR UPDATE`
	var id uuid.UUID
	err, since := pgx.ErrNoRows, time.Time{}
	if t.Deleted != nil {
		if ids := t.Deleted.ids[string(t.AudioSHA256)]; len(ids) > 0 {
			err = q.QueryRow(ctx, deleted+`id = ANY($3)`+newest, t.AudioSHA256, t.OwnerID, ids).Scan(&id)
		}
		// Those deleted since it was loaded, or by a transaction that was
		// still open then, are looked up as well.
		since = t.Deleted.LoadedAt.Add(-10 * time.Minute)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, deleted+`deleted_at >= $3`+newest, t.AudioSHA256, t.OwnerID, since).Scan(&id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, err
	}
	return id, MoveTrack(ctx, q, id, t)
}

// TrackFingerprint returns what the track's own file looked like when it was
// last ingested, or nil when that isn't known.
func TrackFingerprint(ctx context.Context, q pgx.Tx, trackID uuid.UUID) (*IngestFingerprint, error) {
	var f IngestFingerprint
	err := q.QueryRow(ctx, `
		SELECT ingested_file_size, ingested_mtime_ns FROM tracks
		WHERE id = $1 AND ingested_file_path = file_path
		  AND ingested_file_size IS NOT NULL AND ingested_mtime_ns IS NOT NULL`, trackID).
		Scan(&f.Size, &f.MTimeNS)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// TrackCopy is a file recorded as a duplicate of a track's own.
type TrackCopy struct {
	TrackID uuid.UUID
	Path    string
}

// OtherCopies lists the duplicates recorded for the live shared tracks whose
// own file is one of paths or in one of folders, which end with the path
// separator.
func (s *Store) OtherCopies(ctx context.Context, paths, folders []string) ([]TrackCopy, error) {
	rows, err := s.db.Query(ctx, `
		SELECT t.id, a.file_path
		FROM tracks t JOIN track_aliases a ON a.track_id = t.id
		WHERE t.deleted_at IS NULL AND t.owner_id IS NULL AND t.source = 'local'
		  AND (t.file_path = ANY($1)
		       OR EXISTS (SELECT 1 FROM unnest($2::text[]) f WHERE starts_with(t.file_path, f)))
		ORDER BY t.id, a.id`, cleanPaths(paths), cleanPaths(folders))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TrackCopy])
}

func cleanPaths(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = dbtext.Clean(s)
	}
	return out
}

// TrackFile is a live track's own file as it was last ingested.
type TrackFile struct {
	Path        string
	Fingerprint *IngestFingerprint
}

// TrackFilesAt lists the own files of the live local tracks at path or in the
// folder path is.
func (s *Store) TrackFilesAt(ctx context.Context, path, folder string) ([]TrackFile, error) {
	rows, err := s.db.Query(ctx, `
		SELECT file_path, ingested_file_size, ingested_mtime_ns FROM tracks
		WHERE deleted_at IS NULL AND source = 'local' AND (file_path = $1 OR file_path ^@ $2)
		ORDER BY file_path`, dbtext.Clean(path), dbtext.Clean(folder))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (TrackFile, error) {
		var f TrackFile
		var size, mtime *int64
		err := row.Scan(&f.Path, &size, &mtime)
		if size != nil && mtime != nil {
			f.Fingerprint = &IngestFingerprint{Size: *size, MTimeNS: *mtime}
		}
		return f, err
	})
}

// DeletedTwins lists the files of the tracks that were soft-deleted before
// then and whose audio another track has now.
func (s *Store) DeletedTwins(ctx context.Context, then time.Time) (map[string]bool, error) {
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT d.file_path`+deletedTwins+` AND d.deleted_at < $1`, then)
	if err != nil {
		return nil, err
	}
	paths, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(paths))
	for _, p := range paths {
		out[p] = true
	}
	return out, nil
}

const deletedTwins = `
	FROM tracks d JOIN tracks l ON l.audio_sha256 = d.audio_sha256 AND l.deleted_at IS NULL
	     AND l.source = 'local' AND l.owner_id IS NOT DISTINCT FROM d.owner_id
	WHERE d.source = 'local' AND d.deleted_at IS NOT NULL`

// PruneByPath takes a file a rescan found missing out of the library: its
// tracks are soft-deleted. They stay that way, with their places in playlists,
// stats and history, for the file to turn up again: it may have been moved to
// where it couldn't be read, or be on a drive nobody could tell was away
// (InsertTrack). If it did come back, as a new track, one deleted before the
// rescan started hands all of that to the new track and goes for good.
// removed reports whether there was anything to take out.
func (s *Store) PruneByPath(ctx context.Context, path string, started time.Time) (removed bool, err error) {
	path = dbtext.Clean(path)
	err = s.retryLink(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM tracks WHERE file_path = $1`, path)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			if err := lockTrackGroups(ctx, tx, ids); err != nil {
				return err
			}
		}
		errs, err := tx.Exec(ctx, `DELETE FROM ingest_errors WHERE file_path = $1`, path)
		if err != nil {
			return err
		}
		live, err := tx.Exec(ctx, `
			UPDATE tracks SET deleted_at = NOW()
			WHERE id = ANY($1) AND file_path = $2 AND deleted_at IS NULL`, ids, path)
		if err != nil {
			return err
		}
		removed = errs.RowsAffected()+live.RowsAffected() > 0
		rows, err = tx.Query(ctx, `
			SELECT d.id, move_track_refs(d.id, COALESCE(l.linked_to, l.id))::text`+deletedTwins+`
			  AND d.id = ANY($1) AND d.file_path = $2 AND d.deleted_at < $3`, ids, path, started)
		if err != nil {
			return err
		}
		handedOver, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (id uuid.UUID, err error) {
			return id, row.Scan(&id, nil)
		})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM tracks WHERE id = ANY($1)`, handedOver)
		return err
	})
	return removed, err
}
