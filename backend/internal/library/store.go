package library

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/dbutil"
	"github.com/githubesson/lumen/internal/downloadfile"
	"github.com/githubesson/lumen/internal/pathsafe"
)

var ErrNotFound = errors.New("not found")

// ErrInvalidInput marks a caller mistake (empty title, unknown target album)
// as distinct from a store failure. Handlers used to render *every* non-
// ErrNotFound error as 400 with the raw error string, so a pgx connection
// reset during PATCH told the client its request was malformed and no retry
// ever fired.
var ErrInvalidInput = errors.New("invalid input")

// MaxTrackArtists bounds the artist list a single track may carry. Names come
// straight from user input (TrackPatch.Artists, RemoteTrackInput.ArtistNames)
// and each one is work inside the caller's transaction.
const MaxTrackArtists = 64

type Store struct {
	db *pgxpool.Pool

	// PlayableRoots lists the roots the stream endpoint serves files from.
	// When set, DownloadedTIDALTrack only returns saved copies that are
	// still playable. Assign before serving requests.
	PlayableRoots func(context.Context) []string
}

// FilePlayable reports whether the stream endpoint would serve path: a
// non-empty regular file inside one of roots.
func FilePlayable(roots []string, path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	return pathsafe.WithinAnyRoot(roots, path) && downloadfile.NonEmpty(path)
}

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// UpsertArtist returns an existing artist id by name or creates one. Matching
// is case-insensitive — "Juice Wrld", "juice wrld", and "JUICE WRLD" all
// resolve to the same row. The stored name keeps whatever casing the first
// ingest used.
func UpsertArtist(ctx context.Context, q pgx.Tx, name string) (uuid.UUID, error) {
	name = dbtext.Name(name)
	var id uuid.UUID
	err := q.QueryRow(ctx, `
		INSERT INTO artists (name) VALUES ($1)
		ON CONFLICT (LOWER(name)) DO UPDATE SET updated_at = NOW()
		RETURNING id`, name).Scan(&id)
	return id, err
}

// albumHasGlobalTrack is used inside UpsertAlbum's ON CONFLICT clause, where
// "albums" names the existing row.
const albumHasGlobalTrack = `SELECT 1 FROM tracks g
	WHERE g.album_id = albums.id AND g.owner_id IS NULL AND g.deleted_at IS NULL`

// UpsertAlbum finds or creates an album by (title, album_artist_id). When
// albumArtistID is nil the album is treated as a compilation candidate.
//
// Atomic by way of the albums_title_artist_uniq index (migration 0017): the
// previous SELECT-then-INSERT let two concurrent ingests of the same album both
// miss the SELECT and both INSERT, permanently splitting the tracklist across
// two rows. The index COALESCEs a NULL album_artist_id to the nil UUID so
// compilations collide too, and the ON CONFLICT target has to name the same
// expression.
//
// ownerID is the uploading user for personal ingests (nil for global ingest,
// remote tracks and admin edits). Albums are shared across users, so a
// personal ingest never writes albums.cover_art_path — its cover goes to
// album_personal_covers and is only shown to that user — and it may only fill
// year / compilation on albums that have no global tracks. For the first
// global track of an album, global metadata wins over personal uploads'.
func UpsertAlbum(ctx context.Context, q pgx.Tx, title string, albumArtistID *uuid.UUID, year int, isCompilation bool, coverPath string, ownerID *uuid.UUID) (uuid.UUID, error) {
	title = dbtext.Name(title)
	coverPath = dbtext.Clean(coverPath)
	var ptrYear *int
	if year > 0 {
		ptrYear = &year
	}
	var globalCover *string
	if coverPath != "" && ownerID == nil {
		globalCover = &coverPath
	}
	var id uuid.UUID
	// DO UPDATE rather than DO NOTHING: DO NOTHING suppresses the RETURNING row
	// on conflict, and the SET list is the same opportunistic fill the old
	// read path did — never overwriting a value we already have.
	//
	// albumHasGlobalTrack is evaluated before the track being ingested is
	// inserted, so it is false for an album's first global track.
	err := q.QueryRow(ctx, `
		INSERT INTO albums (title, album_artist_id, release_year, is_compilation, cover_art_path)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (title, COALESCE(album_artist_id, '00000000-0000-0000-0000-000000000000'::uuid))
		DO UPDATE SET
			release_year = CASE
				WHEN $6::uuid IS NULL AND NOT EXISTS (`+albumHasGlobalTrack+`)
					THEN COALESCE(NULLIF(EXCLUDED.release_year, 0), NULLIF(albums.release_year, 0))
				WHEN $6::uuid IS NULL OR NOT EXISTS (`+albumHasGlobalTrack+`)
					THEN COALESCE(NULLIF(albums.release_year, 0), NULLIF(EXCLUDED.release_year, 0))
				ELSE albums.release_year
			END,
			is_compilation = CASE
				WHEN $6::uuid IS NULL OR NOT EXISTS (`+albumHasGlobalTrack+`)
					THEN albums.is_compilation OR EXCLUDED.is_compilation
				ELSE albums.is_compilation
			END,
			cover_art_path = COALESCE(albums.cover_art_path, EXCLUDED.cover_art_path),
			updated_at = NOW()
		RETURNING id`, title, albumArtistID, ptrYear, isCompilation, globalCover, ownerID).Scan(&id)
	if err != nil {
		return uuid.Nil, err
	}
	if ownerID != nil && coverPath != "" {
		// First cover a user uploads for an album sticks, mirroring the
		// COALESCE fill on the shared row. On conflict, created_at is still
		// refreshed: the update row-locks the entry until this ingest
		// commits, and a concurrent SweepOrphanCovers delete (which only
		// takes rows older than its grace cutoff) re-checks the fresh
		// timestamp after the lock and leaves the row alone.
		if _, err := q.Exec(ctx, `
			INSERT INTO album_personal_covers (album_id, user_id, cover_art_path)
			VALUES ($1, $2, $3)
			ON CONFLICT (album_id, user_id) DO UPDATE SET created_at = NOW()`, id, *ownerID, coverPath); err != nil {
			return uuid.Nil, err
		}
	}
	return id, nil
}

type TrackInsert struct {
	OwnerID     *uuid.UUID // nil = global (admin-added); otherwise personal
	AlbumID     *uuid.UUID
	Title       string
	TrackNo     int
	DiscNo      int
	DurationMS  int
	Genre       string
	Year        int
	Composer    string
	ISRC        string
	Comments    string
	FilePath    string
	FileSize    int64
	Format      string
	Bitrate     int
	BitDepth    int
	SampleRate  int
	Channels    int
	AudioSHA256 []byte
	Deleted     *DeletedTracks // the soft-deleted tracks, when already loaded
	TakeOver    bool           // a shared track may take over a user's own: see InsertTrack

	// What a track needs to take over this file with its tags (MoveTrack).
	Fingerprint *IngestFingerprint
	Full        Fullness
	ArtistIDs   []uuid.UUID
	ArtistNames []string
	ArtistRoles []string
	AlbumTitle  string
	AlbumArtist string // "" for a compilation

	retagged bool // tags corrected in a file the track had already: see AdoptDuplicate
}

type RemoteTrackInput struct {
	Source      string
	ExternalID  string
	Title       string
	ArtistNames []string
	AlbumTitle  string
	AlbumArtist string
	DurationMS  int
	TrackNo     int
	DiscNo      int
	Year        int
	ISRC        string
	CoverID     string
	CoverURL    string
	Metadata    map[string]any
}

// UpsertRemoteTrack materializes a streamed catalog item as a hidden track row.
// The row is not shown in the local library, but it gives playlists, favorites,
// and play history the same stable FK target that local files already use.
func (s *Store) UpsertRemoteTrack(ctx context.Context, in RemoteTrackInput) (id uuid.UUID, err error) {
	save := func(tx pgx.Tx) error {
		id, err = writeRemoteTrack(ctx, tx, in, true)
		return err
	}
	err = dbutil.WithTx(ctx, s.db, save)
	if dbutil.IsUniqueViolation(err) {
		// Somebody saved the track in the same instant (writeRemoteTrack has
		// more on it). Its row can be seen now, so this updates it.
		err = dbutil.WithTx(ctx, s.db, save)
	}
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// remoteTrackBatch bounds how many rows one transaction adds, and so how long
// it keeps a library scan waiting for the artists and albums they share.
const remoteTrackBatch = 50

// errRemoteTrackExists rolls back an insert that another request won, along
// with its album and artist changes.
var errRemoteTrackExists = errors.New("remote track already exists")

// InsertRemoteTracks adds rows for catalog items and returns their ids in
// order. An item that already has a row keeps it as it is: another request
// may have saved more about the recording than a listing says. On an error,
// the items before the one that failed are saved, and theirs are the ids
// returned. A batch that was started is saved even if ctx ends meanwhile.
func (s *Store) InsertRemoteTracks(ctx context.Context, in []RemoteTrackInput) ([]uuid.UUID, error) {
	saving, cancel := dbutil.Outlast(ctx)
	defer cancel()
	ids := make([]uuid.UUID, 0, len(in))
	for batch := range slices.Chunk(in, remoteTrackBatch) {
		if len(ids) > 0 && ctx.Err() != nil {
			return ids, ctx.Err()
		}
		added, err := s.insertRemoteTracks(saving, batch)
		if err != nil {
			added, err = s.insertRemoteTracksSingly(saving, batch)
		}
		ids = append(ids, added...)
		if err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// insertRemoteTracksSingly is for when a whole batch was undone, by one bad
// item, one that got a row meanwhile or a lock somebody else holds. That way
// it costs only the item at fault.
func (s *Store) insertRemoteTracksSingly(ctx context.Context, in []RemoteTrackInput) ([]uuid.UUID, error) {
	ids := make([]uuid.UUID, 0, len(in))
	for i, t := range in {
		added, err := s.insertRemoteTracks(ctx, in[i:i+1])
		if errors.Is(err, errRemoteTrackExists) {
			var id uuid.UUID
			id, err = s.TrackIDForExternal(ctx, t.Source, t.ExternalID)
			added = []uuid.UUID{id}
		}
		if err != nil {
			return ids, err
		}
		ids = append(ids, added...)
	}
	return ids, nil
}

func (s *Store) insertRemoteTracks(ctx context.Context, in []RemoteTrackInput) ([]uuid.UUID, error) {
	ids := make([]uuid.UUID, len(in))
	err := dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) (err error) {
		// A batch holds many artists and albums at once, so it can deadlock
		// with a scan or another request that saves one track. Postgres looks
		// for deadlocks after a second and fails whoever noticed. The batch
		// gives up before that, as it's the one that can start over.
		if len(in) > 1 {
			if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout = '500ms'`); err != nil {
				return err
			}
		}
		for i, t := range in {
			if ids[i], err = writeRemoteTrack(ctx, tx, t, false); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, err
}

func writeRemoteTrack(ctx context.Context, tx pgx.Tx, in RemoteTrackInput, update bool) (uuid.UUID, error) {
	source := strings.ToLower(dbtext.Clean(in.Source))
	externalID := dbtext.Clean(strings.TrimSpace(in.ExternalID))
	if source == "" || source == "local" || externalID == "" {
		return uuid.Nil, fmt.Errorf("%w: remote source and external id are required", ErrInvalidInput)
	}
	title := dbtext.Name(in.Title)
	if title == "" {
		title = source + ":" + externalID
	}
	albumTitle := dbtext.Clean(in.AlbumTitle)
	albumArtist := dbtext.Clean(in.AlbumArtist)
	if albumArtist == "" && len(in.ArtistNames) > 0 {
		albumArtist = dbtext.Clean(in.ArtistNames[0])
	}
	meta := map[string]any{}
	for k, v := range in.Metadata {
		meta[k] = v
	}
	if in.CoverID != "" {
		meta["cover_id"] = in.CoverID
	}
	if in.CoverURL != "" {
		meta["cover_url"] = in.CoverURL
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return uuid.Nil, fmt.Errorf("marshal remote metadata: %w", err)
	}
	sum := sha256.Sum256([]byte(source + ":" + externalID))

	var albumID *uuid.UUID
	if albumTitle != "" {
		var albumArtistID *uuid.UUID
		isCompilation := albumArtist == "" || strings.EqualFold(albumArtist, "Various Artists")
		if albumArtist != "" && !isCompilation {
			aid, err := UpsertArtist(ctx, tx, albumArtist)
			if err != nil {
				return uuid.Nil, fmt.Errorf("upsert remote album artist: %w", err)
			}
			albumArtistID = &aid
		}
		aid, err := UpsertAlbum(ctx, tx, albumTitle, albumArtistID, in.Year, isCompilation, "", nil)
		if err != nil {
			return uuid.Nil, fmt.Errorf("upsert remote album: %w", err)
		}
		albumID = &aid
	}

	var id uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO tracks (
			album_id, title, track_no, disc_no, duration_ms, year, isrc,
			file_path, file_size, format, audio_sha256,
			source, external_id, external_meta, library_visible
		) VALUES (
			$1, $2, NULLIF($3, 0), NULLIF($4, 0), $5, NULLIF($6, 0), NULLIF($7, ''),
			$8, 0, $9, $10,
			$11, $12, $13::jsonb, FALSE
		)
		ON CONFLICT (source, external_id)
			WHERE source <> 'local' AND external_id <> '' AND deleted_at IS NULL
		DO UPDATE SET
			album_id = EXCLUDED.album_id,
			title = EXCLUDED.title,
			track_no = EXCLUDED.track_no,
			disc_no = EXCLUDED.disc_no,
			duration_ms = EXCLUDED.duration_ms,
			year = EXCLUDED.year,
			isrc = EXCLUDED.isrc,
			external_meta = EXCLUDED.external_meta,
			library_visible = FALSE,
			updated_at = NOW()
		WHERE $14
		RETURNING id`,
		albumID, title, in.TrackNo, in.DiscNo, in.DurationMS, in.Year, dbtext.Clean(in.ISRC),
		source+":"+externalID, source, sum[:],
		source, externalID, string(metaJSON), update,
	).Scan(&id)
	// Two inserts of one track in the same instant don't see each other as a
	// conflict of ON CONFLICT's index. The later one fails on the hash's.
	if !update && (errors.Is(err, pgx.ErrNoRows) || dbutil.IsUniqueViolation(err)) {
		return uuid.Nil, errRemoteTrackExists
	}
	if err != nil {
		return uuid.Nil, err
	}
	if len(in.ArtistNames) > 0 {
		if err := ReplaceTrackArtists(ctx, tx, id, in.ArtistNames); err != nil {
			return uuid.Nil, fmt.Errorf("replace remote artists: %w", err)
		}
	}
	return id, nil
}

func (s *Store) TrackIDForExternal(ctx context.Context, source, externalID string) (uuid.UUID, error) {
	source = strings.ToLower(dbtext.Clean(source))
	externalID = dbtext.Clean(strings.TrimSpace(externalID))
	var id uuid.UUID
	err := s.db.QueryRow(ctx, `
		SELECT id FROM tracks
		WHERE source = $1 AND external_id = $2 AND deleted_at IS NULL
		LIMIT 1`, source, externalID).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, ErrNotFound
		}
		return uuid.Nil, err
	}
	return id, nil
}

// DownloadedTIDALTrack returns the live library copy that TIDAL playlist
// auto-download saved for tidalID, or ErrNotFound. With PlayableRoots set, a
// copy whose file is gone or under a disabled root also reports ErrNotFound,
// so `tidal:` references fall back to the remote row.
func (s *Store) DownloadedTIDALTrack(ctx context.Context, tidalID string) (uuid.UUID, error) {
	var (
		id   uuid.UUID
		path string
	)
	err := s.db.QueryRow(ctx, `
		SELECT t.id, t.file_path
		FROM tidal_downloads d
		JOIN tracks t ON t.id = d.local_track_id AND t.deleted_at IS NULL
		WHERE d.tidal_id = $1 AND d.status IN ('downloaded', 'existing')`,
		dbtext.Clean(strings.TrimSpace(tidalID))).Scan(&id, &path)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrNotFound
	}
	if err != nil {
		return uuid.Nil, err
	}
	if s.PlayableRoots != nil && !FilePlayable(s.PlayableRoots(ctx), path) {
		return uuid.Nil, ErrNotFound
	}
	return id, nil
}

// CheckTrackVisible returns ErrNotFound unless track id exists, is not
// soft-deleted, and viewer may see it (a global track, or one of viewer's own
// uploads). Write paths that take a track id from the client use it so
// another user's private track can neither be referenced nor probed for
// existence, and a removed track behaves like a missing one.
func (s *Store) CheckTrackVisible(ctx context.Context, id, viewer uuid.UUID) error {
	var ok bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tracks t
			WHERE t.id = $2 AND t.deleted_at IS NULL AND `+trackVisibleP1+`
		)`, viewer, id).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

// ResolveSavedTIDAL maps the row id of a TIDAL track that auto-download has
// saved to its (playable) library copy, and returns any other id unchanged.
// Clients holding a snapshot from before the swap still send the old row id;
// without this their plays and favorites would land on the retired row. It
// also reports the TIDAL id when id is a TIDAL row ("" otherwise), whether or
// not it was redirected.
func (s *Store) ResolveSavedTIDAL(ctx context.Context, id uuid.UUID) (uuid.UUID, string, error) {
	var tidalID string
	err := s.db.QueryRow(ctx, `
		SELECT external_id FROM tracks
		WHERE id = $1 AND source = 'tidal' AND external_id <> ''`, id).Scan(&tidalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, "", nil
	}
	if err != nil {
		return uuid.Nil, "", err
	}
	local, err := s.DownloadedTIDALTrack(ctx, tidalID)
	if errors.Is(err, ErrNotFound) {
		return id, tidalID, nil
	}
	if err != nil {
		return uuid.Nil, "", err
	}
	return local, tidalID, nil
}

// InsertTrack inserts a track honoring the ownership rules:
//
//   - Ingest with OwnerID=nil (global): if a global row already exists for the
//     SHA, return that row (no-op). If only personal rows exist, and the
//     incoming file is there to stay (TakeOver), promote the oldest one to
//     global (keeping its id, so favorites and playlists survive) and
//     overwrite its metadata and file_path with the incoming global file.
//     The personal copy must not win: its tags, artists and aliases are
//     uploader-controlled and would become visible to everyone. The superseded
//     personal path is returned as replacedPath so the caller can remove it.
//     Otherwise insert new global.
//   - Ingest with OwnerID=user: if a global row exists for the SHA, return
//     it (user already "sees" it through global). If the user already has a
//     personal row for the SHA, return that. Otherwise insert new personal.
//   - Either way, a row with the same SHA and owner that was soft-deleted when
//     its file went missing comes back with the incoming file before a row is
//     promoted or inserted: the file was moved, and its playlists, favorites
//     and history are that row's. Tracks deleted on purpose are gone from the
//     table and do come back as new.
//
// `inserted` is true when a brand-new row was written or a personal row was
// promoted and rewritten; either way the caller must link artists.
func InsertTrack(ctx context.Context, q pgx.Tx, t TrackInsert) (id uuid.UUID, inserted bool, replacedPath string, err error) {
	t.Title = dbtext.Name(t.Title)
	t.Genre = dbtext.Clean(t.Genre)
	t.Composer = dbtext.Clean(t.Composer)
	t.ISRC = dbtext.Clean(t.ISRC)
	t.Comments = dbtext.Clean(t.Comments)
	t.Format = dbtext.Clean(t.Format)

	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(encode($1::bytea, 'hex'), 0))`, t.AudioSHA256); err != nil {
		return uuid.Nil, false, "", err
	}

	// 1. Is there already a global row with this SHA?
	var globalID uuid.UUID
	err = q.QueryRow(ctx, `SELECT id FROM tracks WHERE audio_sha256 = $1 AND owner_id IS NULL AND deleted_at IS NULL`, t.AudioSHA256).Scan(&globalID)
	switch {
	case err == nil:
		return globalID, false, "", nil
	case errors.Is(err, pgx.ErrNoRows):
		// fall through
	default:
		return uuid.Nil, false, "", err
	}

	// 2a. Admin uploading: promote any personal row to global, else insert new global.
	if t.OwnerID == nil {
		if revived, err := reviveTrack(ctx, q, t); err != nil || revived != uuid.Nil {
			return revived, false, "", err
		}
		var (
			personalID   uuid.UUID
			personalPath string
		)
		// A file that turned up on disk may go again as it came. It gets a
		// track of its own, and the upload stays its user's: were it to stand
		// in for the file, everyone would get its private name and tags.
		//
		// ORDER BY created_at: without it the promoted row was whichever the
		// planner happened to return. The partial indexes in
		// 0013_track_sha_ignore_deleted permit several live personal rows for the
		// same audio, and the ones left behind stay personal — so those users see
		// the track twice, forever. Joining the owners, which every personal row
		// has, lets the planner look the audio up per user in
		// tracks_personal_sha_uniq instead of reading the whole table.
		err = q.QueryRow(ctx, `
			SELECT t.id, t.file_path FROM tracks t JOIN users u ON u.id = t.owner_id
			WHERE t.audio_sha256 = $1 AND t.deleted_at IS NULL AND $2
			ORDER BY t.created_at ASC, t.id ASC
			LIMIT 1`, t.AudioSHA256, t.TakeOver).Scan(&personalID, &personalPath)
		switch {
		case err == nil:
			if err := cleanTrackFilePath(&t); err != nil {
				return uuid.Nil, false, "", err
			}
			if _, err := q.Exec(ctx, `
				UPDATE tracks SET
					owner_id = NULL, album_id = $2, title = $3,
					track_no = NULLIF($4,0), disc_no = NULLIF($5,0), duration_ms = $6,
					genre = NULLIF($7,''), year = NULLIF($8,0), composer = NULLIF($9,''),
					isrc = NULLIF($10,''), comments = NULLIF($11,''),
					file_path = $12, file_size = $13, format = $14, bitrate = NULLIF($15,0),
					sample_rate = NULLIF($16,0), channels = NULLIF($17,0)::smallint, bit_depth = $18,
					metadata_edited_at = NULL, external_meta = $19, updated_at = NOW()
				WHERE id = $1`,
				personalID, t.AlbumID, t.Title, t.TrackNo, t.DiscNo, t.DurationMS, t.Genre, t.Year, t.Composer,
				t.ISRC, t.Comments, t.FilePath, t.FileSize, t.Format, t.Bitrate, t.SampleRate,
				t.Channels, t.BitDepth, t.fileTagsMeta(),
			); err != nil {
				return uuid.Nil, false, "", err
			}
			// Artists and aliases came from the uploader's tags, and any edit
			// was theirs; the caller relinks artists from the global file.
			if _, err := q.Exec(ctx, `DELETE FROM track_artists WHERE track_id = $1`, personalID); err != nil {
				return uuid.Nil, false, "", err
			}
			if _, err := q.Exec(ctx, `DELETE FROM track_aliases WHERE track_id = $1`, personalID); err != nil {
				return uuid.Nil, false, "", err
			}
			return personalID, true, personalPath, nil
		case errors.Is(err, pgx.ErrNoRows):
			// fall through to insert
		default:
			return uuid.Nil, false, "", err
		}
	} else {
		// 2b. User uploading: do they already have a personal row for this SHA?
		var existing uuid.UUID
		err = q.QueryRow(ctx, `SELECT id FROM tracks WHERE audio_sha256 = $1 AND owner_id = $2 AND deleted_at IS NULL`, t.AudioSHA256, *t.OwnerID).Scan(&existing)
		switch {
		case err == nil:
			return existing, false, "", nil
		case errors.Is(err, pgx.ErrNoRows):
			// fall through to insert
		default:
			return uuid.Nil, false, "", err
		}
		if revived, err := reviveTrack(ctx, q, t); err != nil || revived != uuid.Nil {
			return revived, false, "", err
		}
	}

	if err := cleanTrackFilePath(&t); err != nil {
		return uuid.Nil, false, "", err
	}

	// 3. Insert fresh row.
	err = q.QueryRow(ctx, `
		INSERT INTO tracks (
			owner_id, album_id, title, track_no, disc_no, duration_ms, genre, year, composer,
			isrc, comments, file_path, file_size, format, bitrate, sample_rate,
			channels, bit_depth, audio_sha256, external_meta
		) VALUES (
			$1,$2,$3,NULLIF($4,0),NULLIF($5,0),$6,NULLIF($7,''),NULLIF($8,0),NULLIF($9,''),
			NULLIF($10,''),NULLIF($11,''),$12,$13,$14,NULLIF($15,0),NULLIF($16,0),
			NULLIF($17,0)::smallint,$18,$19,$20
		)
		RETURNING id`,
		t.OwnerID, t.AlbumID, t.Title, t.TrackNo, t.DiscNo, t.DurationMS, t.Genre, t.Year, t.Composer,
		t.ISRC, t.Comments, t.FilePath, t.FileSize, t.Format, t.Bitrate, t.SampleRate,
		t.Channels, t.BitDepth, t.AudioSHA256, t.fileTagsMeta(),
	).Scan(&id)
	if err != nil {
		return uuid.Nil, false, "", err
	}
	return id, true, "", nil
}

// PersonalUploadBytes returns the total size of a user's live personal
// uploads, which is what the per-user upload quota is measured against.
func (s *Store) PersonalUploadBytes(ctx context.Context, userID uuid.UUID) (int64, error) {
	var total int64
	err := s.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(file_size), 0)::bigint
		FROM tracks
		WHERE owner_id = $1 AND deleted_at IS NULL AND source = 'local'`, userID).Scan(&total)
	return total, err
}

// cleanTrackFilePath rejects non-UTF-8 paths before they are written to a row.
func cleanTrackFilePath(t *TrackInsert) error {
	if !dbtext.Valid(t.FilePath) {
		return fmt.Errorf("file path is not valid UTF-8; rename file: %q", dbtext.Clean(t.FilePath))
	}
	t.FilePath = dbtext.Clean(t.FilePath)
	return nil
}

// UpdateTrackAudioInfoIfMissing fills in duration_ms / bitrate / sample_rate
// / channels / bit_depth for a track row when the current value is zero. Used on dedup
// hits during ingest so an older row that was written before native probing
// (or from a re-ingest that couldn't probe) picks up the values without
// overwriting anything the user may already trust.
//
// Each non-zero argument is treated as a candidate replacement. Durations
// use a `WHEN 0 THEN ... ELSE value END` because 0 is the "unknown" marker;
// the nullable columns use COALESCE for the same reason.
func UpdateTrackAudioInfoIfMissing(ctx context.Context, q pgx.Tx, trackID uuid.UUID, durationMS, bitrate, sampleRate, channels, bitDepth int) error {
	if durationMS == 0 && bitrate == 0 && sampleRate == 0 && channels == 0 && bitDepth == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `
		UPDATE tracks SET
			duration_ms = CASE WHEN duration_ms = 0 AND $2 > 0 THEN $2 ELSE duration_ms END,
			bitrate     = COALESCE(bitrate, NULLIF($3, 0)),
			sample_rate = COALESCE(sample_rate, NULLIF($4, 0)),
			channels    = COALESCE(channels, NULLIF($5, 0)::smallint),
			bit_depth   = COALESCE(NULLIF(bit_depth, 0), $6::smallint),
			updated_at  = NOW()
		WHERE id = $1`, trackID, durationMS, bitrate, sampleRate, channels, bitDepth)
	return err
}

// FillTrackISRC gives a track the ISRC of a duplicate file when it has none.
func FillTrackISRC(ctx context.Context, q pgx.Tx, trackID uuid.UUID, isrc string) error {
	isrc = dbtext.Clean(isrc)
	if isrc == "" {
		return nil
	}
	_, err := q.Exec(ctx, `
		UPDATE tracks SET isrc = $2, updated_at = NOW()
		WHERE id = $1 AND COALESCE(isrc, '') = ''`, trackID, isrc)
	return err
}

// AliasInput carries the per-file metadata recorded as a track alias when a
// file is deduplicated by audio SHA. Lets search match the dupe's strings
// without inflating the canonical track row.
type AliasInput struct {
	FilePath    string
	Title       string
	ArtistNames string // display-joined list, e.g. "A, B feat. C"
	AlbumTitle  string
}

// RecordAlias stores alternate metadata for a track that was deduplicated by
// audio_sha256. Skips cases where the alias path is already the track's own
// primary file_path (no new information) and deduplicates via the (track_id,
// file_path) UNIQUE index — idempotent across repeated ingests.
func RecordAlias(ctx context.Context, q pgx.Tx, trackID uuid.UUID, a AliasInput) error {
	a.FilePath = dbtext.Clean(a.FilePath)
	a.Title = dbtext.Clean(a.Title)
	a.ArtistNames = dbtext.Clean(a.ArtistNames)
	a.AlbumTitle = dbtext.Clean(a.AlbumTitle)
	_, err := q.Exec(ctx, `
		INSERT INTO track_aliases (track_id, file_path, title, artist_names, album_title)
		SELECT $1, $2, NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, '')
		WHERE NOT EXISTS (SELECT 1 FROM tracks WHERE id = $1 AND file_path = $2)
		ON CONFLICT (track_id, file_path) DO NOTHING`,
		trackID, a.FilePath, a.Title, a.ArtistNames, a.AlbumTitle)
	return err
}

// ReplaceTrackArtists replaces all credits with the supplied performers.
func ReplaceTrackArtists(ctx context.Context, q pgx.Tx, trackID uuid.UUID, names []string) error {
	return replaceTrackArtists(ctx, q, trackID, names, true)
}

func replaceTrackArtists(ctx context.Context, q pgx.Tx, trackID uuid.UUID, names []string, replaceComposer bool) error {
	if len(names) > MaxTrackArtists {
		return fmt.Errorf("%w: at most %d artists per track", ErrInvalidInput, MaxTrackArtists)
	}
	if _, err := q.Exec(ctx, `
		DELETE FROM track_artists WHERE track_id = $1 AND ($2 OR role <> 'composer')`, trackID, replaceComposer); err != nil {
		return err
	}
	// One statement each for the artist upsert and the link insert, rather than
	// two per name: `names` comes straight from user input, so a 200-name array
	// used to issue 400 sequential statements inside the caller's transaction.
	kept := make([]string, 0, len(names))
	positions := make([]int32, 0, len(names))
	roles := make([]string, 0, len(names))
	for i, name := range names {
		if name == "" {
			continue
		}
		kept = append(kept, dbtext.Name(name))
		positions = append(positions, int32(i))
		if i == 0 {
			roles = append(roles, "primary")
		} else {
			roles = append(roles, "featured")
		}
	}
	if len(kept) == 0 {
		return nil
	}
	// DISTINCT ON is load-bearing: ON CONFLICT DO UPDATE errors out if one
	// statement tries to touch the same row twice, and two spellings of the
	// same artist ("Drake", "drake") collide on the LOWER(name) index.
	if _, err := q.Exec(ctx, `
		INSERT INTO artists (name)
		SELECT DISTINCT ON (LOWER(n)) n
		FROM unnest($1::text[]) AS n
		ORDER BY LOWER(n), n
		ON CONFLICT (LOWER(name)) DO UPDATE SET updated_at = NOW()`, kept); err != nil {
		return err
	}
	// Likewise deduped on the (track, artist, role) primary key before it
	// reaches the insert.
	_, err := q.Exec(ctx, `
		INSERT INTO track_artists (track_id, artist_id, role, position)
		SELECT DISTINCT ON (a.id, t.role) $1, a.id, t.role, t.position
		FROM unnest($2::text[], $3::text[], $4::int[]) AS t(name, role, position)
		JOIN artists a ON LOWER(a.name) = LOWER(t.name)
		ORDER BY a.id, t.role, t.position
		ON CONFLICT DO NOTHING`, trackID, kept, roles, positions)
	return err
}

// LinkTrackArtists inserts track_artists rows for all provided artists.
func LinkTrackArtists(ctx context.Context, q pgx.Tx, trackID uuid.UUID, artistIDs []uuid.UUID, roles []string) error {
	if len(artistIDs) == 0 {
		return nil
	}
	if len(artistIDs) > MaxTrackArtists {
		return fmt.Errorf("%w: at most %d artists per track", ErrInvalidInput, MaxTrackArtists)
	}
	// One multi-row insert rather than one statement per artist.
	roleCol := make([]string, len(artistIDs))
	posCol := make([]int32, len(artistIDs))
	for i := range artistIDs {
		roleCol[i] = "primary"
		if i < len(roles) && roles[i] != "" {
			roleCol[i] = roles[i]
		}
		posCol[i] = int32(i)
	}
	// DISTINCT ON keeps a repeated (artist, role) pair from reaching the insert
	// twice in one statement.
	_, err := q.Exec(ctx, `
		INSERT INTO track_artists (track_id, artist_id, role, position)
		SELECT DISTINCT ON (t.artist_id, t.role) $1, t.artist_id, t.role, t.position
		FROM unnest($2::uuid[], $3::text[], $4::int[]) AS t(artist_id, role, position)
		ORDER BY t.artist_id, t.role, t.position
		ON CONFLICT DO NOTHING`, trackID, artistIDs, roleCol, posCol)
	return err
}

// TrackPatch holds the mutable fields of a track. Any nil pointer means "no
// change" — only provided fields are applied. An empty-string Title is a
// validation error; an empty AlbumTitle means "detach from any album".
type TrackPatch struct {
	Title       *string
	Year        *int
	Genre       *string
	Composer    *string
	Comments    *string
	DiscNo      *int
	TrackNo     *int
	Artists     *[]string  // ordered; first is primary, rest featured
	AlbumID     *uuid.UUID // move the track into this existing album; takes precedence over AlbumTitle
	AlbumTitle  *string    // nil = leave alone; "" = detach; non-empty = attach (upsert)
	AlbumArtist *string    // used alongside AlbumTitle for upsert; "" means compilation
	// Owner limits the patch to that user's own personal upload (ErrNotFound
	// otherwise), and upserts albums as that user's ingest would. nil = admin.
	Owner *uuid.UUID
}

// UpdateTrack applies a patch in a single tx. Returns ErrNotFound if the
// track doesn't exist or is soft-deleted.
func (s *Store) UpdateTrack(ctx context.Context, id uuid.UUID, p TrackPatch) error {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Make sure the track exists and is live (and, for an owner's edit, theirs)
	// before touching anything. No row lock here: the album upsert below
	// locks the album first, as ingest does, and taking the track first
	// would invert that order. The UPDATE re-checks the same conditions.
	var existing uuid.UUID
	if err := tx.QueryRow(ctx,
		`SELECT id FROM tracks WHERE id = $1 AND deleted_at IS NULL
		   AND ($2::uuid IS NULL OR owner_id = $2)`, id, p.Owner).
		Scan(&existing); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}

	// Scalar field updates. Build a dynamic SET list rather than a fixed
	// multi-column update so each column is only written when provided.
	var set dbutil.SetBuilder
	set.AddRaw("updated_at = NOW()")
	if p.Title != nil {
		if *p.Title == "" {
			return fmt.Errorf("%w: title cannot be empty", ErrInvalidInput)
		}
		set.Add("title = $%d", dbtext.Name(*p.Title))
	}
	if p.Year != nil {
		set.Add("year = NULLIF($%d::int, 0)", *p.Year)
	}
	if p.Genre != nil {
		set.Add("genre = NULLIF($%d, '')", *p.Genre)
	}
	if p.Composer != nil {
		set.Add("composer = NULLIF($%d, '')", *p.Composer)
	}
	if p.Comments != nil {
		set.Add("comments = NULLIF($%d, '')", *p.Comments)
	}
	if p.DiscNo != nil {
		set.Add("disc_no = NULLIF($%d::int, 0)", *p.DiscNo)
	}
	if p.TrackNo != nil {
		set.Add("track_no = NULLIF($%d::int, 0)", *p.TrackNo)
	}

	// Album change — resolve the target album_id first, then include it in the
	// same UPDATE. AlbumID moves the track into a specific existing album;
	// AlbumTitle upserts by name ("" detaches). They both assign album_id, so
	// at most one branch may run — AlbumID wins when a caller sends both.
	if p.AlbumID != nil {
		var exists uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM albums WHERE id = $1`, *p.AlbumID).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: album not found", ErrInvalidInput)
		}
		if err != nil {
			return err
		}
		set.Add("album_id = $%d", *p.AlbumID)
	} else if p.AlbumTitle != nil {
		if *p.AlbumTitle == "" {
			set.AddRaw("album_id = NULL")
		} else {
			artistName := ""
			if p.AlbumArtist != nil {
				artistName = *p.AlbumArtist
			}
			var albumArtistID *uuid.UUID
			isComp := strings.EqualFold(artistName, "Various Artists") || artistName == ""
			if artistName != "" && !isComp {
				aid, err := UpsertArtist(ctx, tx, artistName)
				if err != nil {
					return fmt.Errorf("upsert album artist: %w", err)
				}
				albumArtistID = &aid
			}
			aid, err := UpsertAlbum(ctx, tx, *p.AlbumTitle, albumArtistID, 0, isComp, "", p.Owner)
			if err != nil {
				return fmt.Errorf("upsert album: %w", err)
			}
			set.Add("album_id = $%d", aid)
		}
	}

	if set.Count() > 1 || p.Artists != nil { // anything beyond "updated_at = NOW()"
		// Metadata set on purpose outranks a duplicate file's tags: dedup
		// never replaces it (AdoptDuplicate, AdoptFullerAliases).
		set.AddRaw("metadata_edited_at = NOW()")
		setClause, args := set.Build()
		args = append(args, id, p.Owner)
		// The same conditions as the check above, now under the row lock: a
		// track deleted, or promoted out of its owner's hands, since then is
		// no longer theirs to edit.
		stmt := fmt.Sprintf(
			"UPDATE tracks SET %s WHERE id = $%d AND deleted_at IS NULL AND ($%d::uuid IS NULL OR owner_id = $%d)",
			setClause, len(args)-1, len(args), len(args),
		)
		tag, err := tx.Exec(ctx, stmt, args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
	}

	if p.Artists != nil {
		// Artists lists performers only. Keep composer credits when the
		// patch leaves the composer field alone.
		if err := replaceTrackArtists(ctx, tx, id, *p.Artists, p.Composer != nil); err != nil {
			return fmt.Errorf("replace artists: %w", err)
		}
	}

	return tx.Commit(ctx)
}

// AlbumPatch mirrors TrackPatch for albums.
type AlbumPatch struct {
	Title         *string
	AlbumArtist   *string // "" = detach (compilation)
	ReleaseYear   *int
	IsCompilation *bool
}

// UpdateAlbum applies a patch. Returns ErrNotFound when the album is missing.
func (s *Store) UpdateAlbum(ctx context.Context, id uuid.UUID, p AlbumPatch) error {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var existing uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM albums WHERE id = $1`, id).Scan(&existing); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}

	var set dbutil.SetBuilder
	set.AddRaw("updated_at = NOW()")

	if p.Title != nil {
		if *p.Title == "" {
			return fmt.Errorf("%w: title cannot be empty", ErrInvalidInput)
		}
		set.Add("title = $%d", dbtext.Name(*p.Title))
	}
	if p.ReleaseYear != nil {
		set.Add("release_year = NULLIF($%d::int, 0)", *p.ReleaseYear)
	}
	if p.IsCompilation != nil {
		set.Add("is_compilation = $%d", *p.IsCompilation)
	}
	if p.AlbumArtist != nil {
		if *p.AlbumArtist == "" {
			set.AddRaw("album_artist_id = NULL")
		} else {
			aid, err := UpsertArtist(ctx, tx, *p.AlbumArtist)
			if err != nil {
				return fmt.Errorf("upsert album artist: %w", err)
			}
			set.Add("album_artist_id = $%d", aid)
		}
	}

	if set.Count() == 1 { // only updated_at
		return tx.Commit(ctx)
	}
	setClause, args := set.Build()
	args = append(args, id)
	stmt := fmt.Sprintf(
		"UPDATE albums SET %s WHERE id = $%d",
		setClause, len(args),
	)
	if _, err := tx.Exec(ctx, stmt, args...); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetAlbumCover points an album at a new cover-art storage key. Returns
// ErrNotFound when the album row is missing.
func (s *Store) SetAlbumCover(ctx context.Context, albumID uuid.UUID, coverPath string) error {
	coverPath = dbtext.Clean(coverPath)
	tag, err := s.db.Exec(ctx, `
		UPDATE albums SET cover_art_path = $2, updated_at = NOW()
		WHERE id = $1`, albumID, coverPath)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetTrackAlbumCover points the track's album at coverPath when the album does
// not already have local artwork. It is intentionally opportunistic: tracks
// without albums, or albums that already have covers, simply result in no rows
// updated.
func (s *Store) SetTrackAlbumCover(ctx context.Context, trackID uuid.UUID, coverPath string) error {
	coverPath = dbtext.Clean(coverPath)
	if coverPath == "" {
		return nil
	}
	_, err := s.db.Exec(ctx, `
		UPDATE albums a
		SET cover_art_path = $2, updated_at = NOW()
		FROM tracks t
		WHERE t.id = $1
		  AND t.album_id = a.id
		  AND t.owner_id IS NULL
		  AND NULLIF(a.cover_art_path, '') IS NULL`,
		trackID, coverPath)
	return err
}

// SetPersonalTrackCover makes coverPath userID's own cover for the album of
// their personal track trackID (album_personal_covers: only they see it, and
// shared album art still wins). ErrNotFound when the track isn't theirs;
// ErrInvalidInput when it has no album to hang a cover on.
func (s *Store) SetPersonalTrackCover(ctx context.Context, trackID, userID uuid.UUID, coverPath string) error {
	coverPath = dbtext.Clean(coverPath)
	if coverPath == "" {
		return fmt.Errorf("%w: empty cover", ErrInvalidInput)
	}
	var albumID *uuid.UUID
	err := s.db.QueryRow(ctx, `
		SELECT album_id FROM tracks
		WHERE id = $1 AND owner_id = $2 AND deleted_at IS NULL`, trackID, userID).Scan(&albumID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if albumID == nil {
		return fmt.Errorf("%w: give the track an album before adding cover art", ErrInvalidInput)
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO album_personal_covers (album_id, user_id, cover_art_path)
		VALUES ($1, $2, $3)
		ON CONFLICT (album_id, user_id) DO UPDATE
		SET cover_art_path = EXCLUDED.cover_art_path, created_at = NOW()`, *albumID, userID, coverPath)
	return err
}

// TrackAlbumNeedsCover reports whether SetTrackAlbumCover would set a cover:
// the track is global and its album has none yet.
func (s *Store) TrackAlbumNeedsCover(ctx context.Context, trackID uuid.UUID) (bool, error) {
	var needs bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tracks t
			JOIN albums a ON a.id = t.album_id
			WHERE t.id = $1
			  AND t.owner_id IS NULL
			  AND NULLIF(a.cover_art_path, '') IS NULL
		)`, trackID).Scan(&needs)
	return needs, err
}

// ClearAlbumCover removes an album's cover-art reference, reverting it to the
// placeholder. The underlying storage object is intentionally left in place:
// covers are content-addressed and may be shared by other albums, so deleting
// the blob here could orphan another album's artwork. Returns ErrNotFound when
// the album row is missing.
func (s *Store) ClearAlbumCover(ctx context.Context, albumID uuid.UUID) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE albums SET cover_art_path = NULL, updated_at = NOW()
		WHERE id = $1`, albumID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordIngestError stores why a file failed to ingest. These rows are the
// *only* record of that failure, so a dropped write is invisible: the rescan
// counters report N errored files while ListIngestErrors shows a clean
// library. Returns the error so the caller can log it.
func (s *Store) RecordIngestError(ctx context.Context, path, msg string) error {
	path = dbtext.Clean(path)
	msg = dbtext.Clean(msg)
	_, err := s.db.Exec(ctx, `INSERT INTO ingest_errors (file_path, error) VALUES ($1, $2)`, path, msg)
	return err
}

// ClearIngestErrorsForPath removes any stale ingest_errors rows for a path —
// used when the file is successfully (re-)ingested so transient failures don't
// accumulate forever.
func (s *Store) ClearIngestErrorsForPath(ctx context.Context, path string) error {
	path = dbtext.Clean(path)
	_, err := s.db.Exec(ctx, `DELETE FROM ingest_errors WHERE file_path = $1`, path)
	return err
}

// ClearIngestErrors does the same for many paths and returns how many of them
// had any.
func (s *Store) ClearIngestErrors(ctx context.Context, paths []string) (cleared int64, err error) {
	if len(paths) == 0 {
		return 0, nil
	}
	err = s.db.QueryRow(ctx, `
		WITH d AS (DELETE FROM ingest_errors WHERE file_path = ANY($1) RETURNING file_path)
		SELECT COUNT(DISTINCT file_path) FROM d`, cleanPaths(paths)).Scan(&cleared)
	return cleared, err
}

// FilePathInUse reports whether any track (any owner, soft-deleted included)
// or alias still points at path, so a file isn't removed from under one.
func (s *Store) FilePathInUse(ctx context.Context, path string) (bool, error) {
	path = dbtext.Clean(path)
	var inUse bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM tracks WHERE file_path = $1)
		    OR EXISTS (SELECT 1 FROM track_aliases WHERE file_path = $1)`, path).Scan(&inUse)
	return inUse, err
}

// TrackHasFilePath reports whether a live local track row still points at path.
// Importers use this before applying source-specific metadata to a dedup hit,
// where the returned track id may belong to a different canonical file.
func (s *Store) TrackHasFilePath(ctx context.Context, trackID uuid.UUID, path string) (bool, error) {
	path = dbtext.Clean(path)
	if trackID == uuid.Nil || path == "" {
		return false, nil
	}
	var ok bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tracks
			WHERE id = $1
			  AND file_path = $2
			  AND deleted_at IS NULL
			  AND source = 'local'
		)`, trackID, path).Scan(&ok)
	return ok, err
}

// SoftDeleteByPath marks the live tracks of a file deleted, for the watcher
// when the file goes. A linked track's group changes with it (migration
// 0031), so the group is locked the way links lock it first, and a race
// starts over (retryLink).
func (s *Store) SoftDeleteByPath(ctx context.Context, path string) error {
	return s.SoftDeleteReplaced(ctx, path, nil)
}

// SoftDeleteReplaced is SoftDeleteByPath for a file another took the place of:
// tracks with audio, which the file there now holds, stay.
func (s *Store) SoftDeleteReplaced(ctx context.Context, path string, audio []byte) error {
	path = dbtext.Clean(path)
	const at = `file_path = $1 AND deleted_at IS NULL AND ($2::bytea IS NULL OR audio_sha256 IS DISTINCT FROM $2)`
	return s.retryLink(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM tracks WHERE `+at, path, audio)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil || len(ids) == 0 {
			return err
		}
		if err := lockTrackGroups(ctx, tx, ids); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE tracks SET deleted_at = NOW() WHERE `+at, path, audio)
		return err
	})
}

// HardDeleteByPath removes every DB trace of a file: the track row (cascading
// to playlist_tracks, user_track_stats, play_history, track_artists) and any
// ingest_errors for the path. Used when the file is missing from disk so it
// can be cleanly re-ingested if it ever reappears. A linked track's
// references move to its group first (migration 0031), so the group is
// locked the way links lock it, and a race starts over (retryLink).
func (s *Store) HardDeleteByPath(ctx context.Context, path string) error {
	path = dbtext.Clean(path)
	// One transaction: run as two independent pool statements, a cancelled
	// rescan or a lock wait between them left the ingest-error row gone while
	// the stale tracks row survived, and the only caller (pruneMissing) just
	// logs a warning — so the inconsistency was permanent.
	return s.retryLink(ctx, func(tx pgx.Tx) error {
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
		if _, err := tx.Exec(ctx, `DELETE FROM ingest_errors WHERE file_path = $1`, path); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM tracks WHERE file_path = $1`, path)
		return err
	})
}

// DeletePersonalTrack hard-deletes a track from a user's personal library.
// Only rows the user personally uploaded (owner_id = userID) can be removed
// this way — global tracks and other users' personal tracks are left untouched
// and report ErrNotFound. The row delete cascades to playlist_tracks,
// user_track_stats, play_history, track_artists, and track_aliases. Returns
// the on-disk file_path so the caller can delete the uploaded file.
func (s *Store) DeletePersonalTrack(ctx context.Context, trackID, userID uuid.UUID) (string, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	// Lock the user's personal cover row for the track's album before the
	// track row, the same order ingest takes them (UpsertAlbum, then the
	// track), so a delete racing an upload into that album can't deadlock.
	// The lock also serializes two concurrent deletes of the user's last two
	// tracks in the album: without it each would see the other's uncommitted
	// track and both would keep the row; with it, the second waits and its
	// DELETE runs on a snapshot that sees the first commit.
	var albumID *uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT album_id FROM tracks WHERE id = $1 AND owner_id = $2`, trackID, userID).Scan(&albumID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if albumID != nil {
		if _, err := tx.Exec(ctx, `
			SELECT 1 FROM album_personal_covers
			WHERE album_id = $1 AND user_id = $2
			FOR UPDATE`, *albumID, userID); err != nil {
			return "", err
		}
	}

	var filePath string
	err = tx.QueryRow(ctx, `
		DELETE FROM tracks
		WHERE id = $1 AND owner_id = $2
		RETURNING file_path, album_id`, trackID, userID).Scan(&filePath, &albumID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	// Drop the user's personal album art once their last upload in the album
	// is gone. The cover file itself is left to the orphan-cover sweep, which
	// only removes objects no album row references.
	if albumID != nil {
		if _, err := tx.Exec(ctx, `
			DELETE FROM album_personal_covers pc
			WHERE pc.album_id = $1 AND pc.user_id = $2
			  AND NOT EXISTS (
				SELECT 1 FROM tracks t
				WHERE t.album_id = pc.album_id AND t.owner_id = pc.user_id
			  )`, *albumID, userID); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return filePath, nil
}

// DeleteGlobalTrack hard-deletes a global track (owner_id IS NULL) and returns
// every on-disk file that fed it: the canonical file_path plus any
// track_aliases paths (duplicate files that were deduplicated into this track).
// Tracks linked to it (other files of the same song) go too, with the files
// of the live ones: a soft-deleted one's file may have come back since, and
// ingest files it as a new track. The caller must remove the returned files
// from disk — otherwise the watcher/rescan simply re-ingests them. Personal tracks (owner_id set) and
// missing or soft-deleted rows report ErrNotFound: this is the admin path for
// shared content; users remove their own uploads via DeletePersonalTrack.
//
// The row delete cascades to playlist_tracks, user_track_stats, play_history,
// track_artists, and track_aliases; stale ingest_errors for the same paths are
// cleared so the errors list doesn't keep referencing a removed file.
func (s *Store) DeleteGlobalTrack(ctx context.Context, trackID uuid.UUID) ([]string, error) {
	var paths []string
	err := s.retryLink(ctx, func(tx pgx.Tx) error {
		var filePath string
		err := tx.QueryRow(ctx, `
			SELECT file_path FROM tracks
			WHERE id = $1 AND owner_id IS NULL AND deleted_at IS NULL`, trackID).Scan(&filePath)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		// Lock the track's linked group in id order, as links do, before the
		// deletes below take its rows in another order.
		if err := lockTrackGroups(ctx, tx, []uuid.UUID{trackID}); err != nil {
			return err
		}

		// Collect alias paths before the cascade drops the track_aliases rows,
		// for this track and the live tracks linked to it. A duplicate that
		// was removed or replaced left its path to be taken, by now maybe by
		// another track's file, which stays.
		paths = []string{filePath}
		rows, err := tx.Query(ctx, `
			SELECT file_path FROM tracks WHERE linked_to = $1 AND deleted_at IS NULL
			UNION ALL
			SELECT al.file_path FROM track_aliases al
			WHERE (al.track_id = $1
			       OR al.track_id = ANY(ARRAY(SELECT id FROM tracks WHERE linked_to = $1 AND deleted_at IS NULL)))
			  AND NOT EXISTS (SELECT 1 FROM tracks t WHERE t.file_path = al.file_path AND t.deleted_at IS NULL)`, trackID)
		if err != nil {
			return err
		}
		more, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, p := range more {
			if p != "" && !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}

		// Linked tracks first: deleting the track they're linked to would hand
		// its place to one of them (tracks_promote_linked).
		if _, err := tx.Exec(ctx, `DELETE FROM tracks WHERE linked_to = $1`, trackID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM tracks WHERE id = $1`, trackID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM ingest_errors WHERE file_path = ANY($1)`, paths)
		return err
	})
	if err != nil {
		return nil, err
	}
	return paths, nil
}

// DistinctPathsUnder returns distinct file_paths from tracks and ingest_errors
// that begin with any of the given prefixes. Used by the rescan prune pass so
// we only reconcile paths scoped to currently-live roots.
func (s *Store) DistinctPathsUnder(ctx context.Context, prefixes []string) ([]string, error) {
	if len(prefixes) == 0 {
		return nil, nil
	}
	// Clean into a copy: rewriting the caller's slice in place is a trap for
	// anyone who reuses it after the call.
	cleaned := make([]string, len(prefixes))
	for i, pfx := range prefixes {
		cleaned[i] = dbtext.Clean(pfx)
	}
	rows, err := s.db.Query(ctx, `
		SELECT file_path FROM tracks
		WHERE EXISTS (SELECT 1 FROM unnest($1::text[]) pfx WHERE starts_with(file_path, pfx))
		UNION
		SELECT file_path FROM ingest_errors
		WHERE EXISTS (SELECT 1 FROM unnest($1::text[]) pfx WHERE starts_with(file_path, pfx))`, cleaned)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SoftDeleteTracksUnderPath marks every live track whose file_path starts with
// `prefix` as deleted. Used when a watched directory disappears from disk.
// ^@ is starts_with as an operator, which can use tracks_file_path_idx
// whatever plan Postgres caches.
func (s *Store) SoftDeleteTracksUnderPath(ctx context.Context, prefix string) (int64, error) {
	prefix = dbtext.Clean(prefix)
	tag, err := s.db.Exec(ctx, `
		UPDATE tracks SET deleted_at = NOW()
		WHERE deleted_at IS NULL AND source = 'local' AND file_path ^@ $1`, prefix)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// SoftDeleteRootTracks soft-deletes the tracks that stop being watched when
// the root at prefix is removed: those with a file (the canonical path or a
// deduplicated copy recorded as an alias) under prefix, and no file still
// watched. A file is still watched when it's under a live root inside the
// removed one (inner), or outside the removed root and under any live root
// (live); a live root around the removed one doesn't count for files inside
// it, since reaching this means its scan doesn't get there. An alias only
// counts while its file is on disk: ingest unlinks duplicates under the
// primary root and keeps just their metadata. A track kept only by an alias
// gets that copy as its file, since playback opens the canonical path and
// that one is no longer watched. Runs in the caller's transaction, alongside
// the root's own deletion. All prefixes must end with the path separator.
func SoftDeleteRootTracks(ctx context.Context, tx pgx.Tx, prefix string, inner, live []string) (int64, error) {
	clean := func(in []string) []string {
		out := make([]string, len(in))
		for i, p := range in {
			out[i] = dbtext.Clean(p)
		}
		return out
	}
	prefix, inner, live = dbtext.Clean(prefix), clean(inner), clean(live)
	const candidate = `
		t.deleted_at IS NULL AND t.source = 'local'
		AND (starts_with(t.file_path, $1) OR EXISTS (
			SELECT 1 FROM track_aliases a
			WHERE a.track_id = t.id AND starts_with(a.file_path, $1)
		))`
	// watched($x): the path $x is under a location that stays watched.
	watched := func(x string) string {
		return `(EXISTS (SELECT 1 FROM unnest($2::text[]) k WHERE starts_with(` + x + `, k))
			OR (NOT starts_with(` + x + `, $1)
			    AND EXISTS (SELECT 1 FROM unnest($3::text[]) k WHERE starts_with(` + x + `, k))))`
	}

	rows, err := tx.Query(ctx, `
		SELECT a.track_id, a.file_path, t.file_path, `+watched("t.file_path")+`
		FROM track_aliases a
		JOIN tracks t ON t.id = a.track_id
		WHERE `+candidate+` AND `+watched("a.file_path")+`
		ORDER BY a.track_id, a.id`, prefix, inner, live)
	if err != nil {
		return 0, err
	}
	type promotion struct {
		path, oldPath string
		size          int64
	}
	// Non-nil: a nil slice is sent as NULL, and NOT (id = ANY(NULL)) is never
	// true, so nothing would be purged.
	keepIDs := []uuid.UUID{}
	kept := map[uuid.UUID]bool{}
	promote := map[uuid.UUID]promotion{}
	for rows.Next() {
		var id uuid.UUID
		var path, canonical string
		var canonicalWatched bool
		if err := rows.Scan(&id, &path, &canonical, &canonicalWatched); err != nil {
			rows.Close()
			return 0, err
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if kept[id] {
			continue // the first copy found is the one promoted, if any
		}
		kept[id] = true
		keepIDs = append(keepIDs, id)
		if !canonicalWatched {
			promote[id] = promotion{path: path, oldPath: canonical, size: info.Size()}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for id, p := range promote {
		// Same audio, so normally the same container; if the extension
		// differs, fall back to it the way ingest does for untagged files.
		format := ""
		if ext := filepath.Ext(p.path); !strings.EqualFold(ext, filepath.Ext(p.oldPath)) {
			format = strings.TrimPrefix(strings.ToUpper(ext), ".")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tracks SET file_path = $2, file_size = $3,
				format = COALESCE(NULLIF($4, ''), format), updated_at = NOW()
			WHERE id = $1`, id, p.path, p.size, format); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM track_aliases WHERE track_id = $1 AND file_path = $2`, id, p.path); err != nil {
			return 0, err
		}
	}

	tag, err := tx.Exec(ctx, `
		UPDATE tracks t SET deleted_at = NOW()
		WHERE `+candidate+`
		  AND NOT `+watched("t.file_path")+`
		  AND NOT (t.id = ANY($4::uuid[]))`, prefix, inner, live, keepIDs)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// IngestError is the latest failure for one file. Every failed attempt (each
// rescan retries) adds a row, so Attempts counts them.
type IngestError struct {
	ID        int64     `json:"id"`
	FilePath  string    `json:"file_path"`
	Error     string    `json:"error"`
	CreatedAt time.Time `json:"created_at"`
	Attempts  int       `json:"attempts"`
}

// ListIngestErrors returns the newest failure per file under roots, most
// recent first, and how many such files have failed in all (which can exceed
// limit). Failures a scan of roots never reaches are left out, since they
// could neither be retried nor cleared: those outside every root (a removed
// or paused folder) and those inside a dot-directory below one.
func (s *Store) ListIngestErrors(ctx context.Context, roots []string, limit int) ([]IngestError, int, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	sep := string(filepath.Separator)
	prefixes := make([]string, 0, len(roots))
	for _, r := range roots {
		// With the separator, /music doesn't claim /music-archive.
		p := strings.TrimRight(dbtext.Clean(r), sep)
		prefixes = append(prefixes, p+sep)
	}
	if len(prefixes) == 0 {
		return []IngestError{}, 0, nil
	}
	// A folder whose name starts with a dot, anywhere below the root: scans
	// skip those, so failures inside one are never retried from that root.
	q := regexp.QuoteMeta(sep)
	dotDir := `(^|` + q + `)\.[^` + q + `]*` + q
	rows, err := s.db.Query(ctx, `
		WITH scoped AS (
			SELECT id, file_path, error, created_at FROM ingest_errors
			WHERE EXISTS (
				SELECT 1 FROM unnest($2::text[]) pfx
				WHERE starts_with(file_path, pfx)
				  AND substr(file_path, length(pfx) + 1) !~ $3
			)
		)
		SELECT id, file_path, error, created_at, attempts, total FROM (
			SELECT DISTINCT ON (file_path) id, file_path, error, created_at,
				COUNT(*) OVER (PARTITION BY file_path) AS attempts
			FROM scoped
			ORDER BY file_path, created_at DESC, id DESC
		) latest
		CROSS JOIN (SELECT COUNT(DISTINCT file_path) AS total FROM scoped) counted
		ORDER BY created_at DESC, id DESC LIMIT $1`, limit, prefixes, dotDir)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []IngestError{}
	total := 0
	for rows.Next() {
		var e IngestError
		if err := rows.Scan(&e.ID, &e.FilePath, &e.Error, &e.CreatedAt, &e.Attempts, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}
