package playlists

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/dbutil"
	"github.com/githubesson/lumen/internal/trackref"
)

var (
	ErrNotFound     = errors.New("playlist not found")
	ErrForbidden    = errors.New("forbidden")
	ErrInvalidOrder = errors.New("playlist order does not match current entries")
)

type Visibility string

const (
	VisibilityPrivate       Visibility = "private"
	VisibilityCollaborative Visibility = "collaborative"
)

type CollaboratorRole string

const (
	RoleViewer CollaboratorRole = "viewer"
	RoleEditor CollaboratorRole = "editor"
)

type CollaboratorStatus string

const (
	StatusPending  CollaboratorStatus = "pending"
	StatusAccepted CollaboratorStatus = "accepted"
)

type Playlist struct {
	ID          uuid.UUID
	OwnerID     uuid.UUID
	Name        string
	Description string
	Visibility  Visibility
	IsSmart     bool
	// TIDALAutoDownload saves the playlist's TIDAL tracks into the library.
	TIDALAutoDownload bool
	// CoverArtPath is the storage key of a cover the owner uploaded; empty
	// uses the first track's art.
	CoverArtPath string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type Collaborator struct {
	PlaylistID uuid.UUID
	UserID     uuid.UUID
	Username   string
	Role       CollaboratorRole
	Status     CollaboratorStatus
	InvitedAt  time.Time
	AcceptedAt *time.Time
}

type TrackEntry struct {
	Position int
	TrackID  uuid.UUID
	AddedBy  *uuid.UUID
	AddedAt  time.Time
	// TIDALOrigin is the TIDAL id an entry was saved from by auto-download;
	// the entry falls back to that TIDAL track if the saved copy is deleted.
	TIDALOrigin *string
}

type Store struct{ db *pgxpool.Pool }

func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

func (s *Store) Create(ctx context.Context, ownerID uuid.UUID, name, description string, visibility Visibility) (*Playlist, error) {
	return s.create(ctx, ownerID, name, description, visibility, nil, nil)
}

// CreateWithTracks creates a private playlist and its initial entries
// atomically. No separate playlist lock or tail lookup is needed.
func (s *Store) CreateWithTracks(ctx context.Context, ownerID uuid.UUID, name string, ids []uuid.UUID) (*Playlist, error) {
	return s.CreateWithEntries(ctx, ownerID, name, ids, nil)
}

// CreateWithEntries preserves TIDAL origins just like AddEntries.
func (s *Store) CreateWithEntries(ctx context.Context, ownerID uuid.UUID, name string, ids []uuid.UUID, origins []string) (*Playlist, error) {
	if origins != nil && len(origins) != len(ids) {
		return nil, errors.New("origins must match track ids")
	}
	return s.create(ctx, ownerID, name, "", VisibilityPrivate, ids, origins)
}

func (s *Store) create(ctx context.Context, ownerID uuid.UUID, name, description string, visibility Visibility, ids []uuid.UUID, origins []string) (*Playlist, error) {
	if visibility == "" {
		visibility = VisibilityPrivate
	}
	p := &Playlist{}
	const insert = `
		INSERT INTO playlists (owner_id, name, description, visibility)
		VALUES ($1, $2, NULLIF($3, ''), $4)
		RETURNING id, owner_id, name, COALESCE(description, ''), visibility, is_smart, tidal_auto_download, COALESCE(cover_art_path, ''), created_at, updated_at`
	query := insert
	args := []any{ownerID, name, description, visibility}
	if len(ids) > 0 {
		query = `WITH created AS (` + insert + `), entries AS (
			INSERT INTO playlist_tracks (playlist_id, position, track_id, added_by, tidal_origin)
			SELECT c.id, t.ord - 1, t.id, c.owner_id, NULLIF(t.origin, '')
			FROM created c CROSS JOIN unnest($5::uuid[], $6::text[]) WITH ORDINALITY AS t(id, origin, ord)
		) SELECT * FROM created`
		args = append(args, ids, origins)
	}
	err := s.db.QueryRow(ctx, query, args...).Scan(&p.ID, &p.OwnerID, &p.Name, &p.Description, &p.Visibility, &p.IsSmart, &p.TIDALAutoDownload, &p.CoverArtPath, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		// Never hand back a half-scanned row alongside an error, matching
		// library.Store.GetTrack.
		return nil, err
	}
	return p, nil
}

func (s *Store) Get(ctx context.Context, id uuid.UUID) (*Playlist, error) {
	p := &Playlist{}
	err := s.db.QueryRow(ctx, `
		SELECT id, owner_id, name, COALESCE(description, ''), visibility, is_smart, tidal_auto_download, COALESCE(cover_art_path, ''), created_at, updated_at
		FROM playlists WHERE id = $1`, id,
	).Scan(&p.ID, &p.OwnerID, &p.Name, &p.Description, &p.Visibility, &p.IsSmart, &p.TIDALAutoDownload, &p.CoverArtPath, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

type PlaylistForUser struct {
	Playlist
	EffectiveRole string
	// OwnerName is the owner's username, so a shared playlist can say whose
	// it is.
	OwnerName string
	// Cover is the track whose art stands for the playlist, nil when it has
	// no tracks the user can see.
	Cover *PlaylistCover
	// ContainsTrack reports whether the playlist holds the track ListForUser
	// was asked about; false when it was asked about none.
	ContainsTrack bool
}

// PlaylistCover picks the same track as the playlist page's header: the
// first with an album, else the first.
type PlaylistCover struct {
	TrackID  uuid.UUID
	AlbumID  *uuid.UUID
	CoverURL string // remote art for tracks without a local cover
}

const effectiveRole = `CASE WHEN p.owner_id = $1 THEN 'owner' ELSE COALESCE(pc.role, '') END`
const acceptedCollaborator = `
		LEFT JOIN playlist_collaborators pc
		  ON pc.playlist_id = p.id
		 AND pc.user_id = $1
		 AND pc.status = 'accepted'
		 AND p.visibility = 'collaborative'`

// GetForUser checks visibility and reads the playlist in the same snapshot.
func (s *Store) GetForUser(ctx context.Context, id, userID uuid.UUID) (*PlaylistForUser, error) {
	var p PlaylistForUser
	err := s.db.QueryRow(ctx, `
		SELECT p.id, p.owner_id, p.name, COALESCE(p.description, ''), p.visibility,
		       p.is_smart, p.tidal_auto_download, COALESCE(p.cover_art_path, ''),
		       p.created_at, p.updated_at, `+effectiveRole+`
		FROM playlists p `+acceptedCollaborator+`
		WHERE p.id = $2 AND (p.owner_id = $1 OR pc.user_id IS NOT NULL)`, userID, id,
	).Scan(&p.ID, &p.OwnerID, &p.Name, &p.Description, &p.Visibility, &p.IsSmart,
		&p.TIDALAutoDownload, &p.CoverArtPath, &p.CreatedAt, &p.UpdatedAt, &p.EffectiveRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListForUser returns playlists and roles for the user who owns them or is an accepted collaborator on.
// Private playlists are owner-only; collaborator access only applies while the
// playlist is collaborative. With containing set, each row also says whether
// the playlist holds that track row (ContainsTrack), in the same query.
func (s *Store) ListForUser(ctx context.Context, userID uuid.UUID, containing *uuid.UUID) ([]PlaylistForUser, error) {
	// Probe position zero directly. When few tracks have albums, Postgres
	// may otherwise check every tagged track in the library per playlist.
	// Order each fallback by position so the primary key scan can stop early.
	const coverCandidate = `
		SELECT t.id FROM playlist_tracks pt
		JOIN tracks t ON t.id = pt.track_id AND t.deleted_at IS NULL
		WHERE pt.playlist_id = p.id AND (t.owner_id IS NULL OR t.owner_id = $1)`
	rows, err := s.db.Query(ctx, `
		SELECT p.id, p.owner_id, p.name, COALESCE(p.description, ''), p.visibility, p.is_smart, p.tidal_auto_download, COALESCE(p.cover_art_path, ''), p.created_at, p.updated_at,
		       `+effectiveRole+`,
		       COALESCE(owner.username, ''),
		       cover.id, cover.album_id, cover.cover_url,
		       $3::uuid IS NOT NULL AND EXISTS (
		           SELECT 1 FROM playlist_tracks held
		           WHERE held.playlist_id = p.id AND held.track_id = $3::uuid
		       )
		FROM playlists p
		LEFT JOIN users owner ON owner.id = p.owner_id
		`+acceptedCollaborator+`
		LEFT JOIN LATERAL (
			SELECT c.id, c.album_id, COALESCE(c.external_meta->>'cover_url', '') AS cover_url
			FROM tracks c
			WHERE c.id = COALESCE(
				(`+coverCandidate+` AND pt.position = 0 AND t.album_id IS NOT NULL),
				(`+coverCandidate+` AND pt.position <> 0 AND t.album_id IS NOT NULL ORDER BY pt.position LIMIT 1),
				(`+coverCandidate+` ORDER BY pt.position LIMIT 1)
			)
			LIMIT 1
		) cover ON TRUE
		WHERE p.owner_id = $1 OR pc.user_id IS NOT NULL
		ORDER BY p.updated_at DESC
		LIMIT $2`, userID, maxPlaylistRows, containing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlaylistForUser
	for rows.Next() {
		var p PlaylistForUser
		var coverID *uuid.UUID
		var coverAlbumID *uuid.UUID
		var coverURL *string
		if err := rows.Scan(&p.ID, &p.OwnerID, &p.Name, &p.Description, &p.Visibility, &p.IsSmart, &p.TIDALAutoDownload, &p.CoverArtPath, &p.CreatedAt, &p.UpdatedAt, &p.EffectiveRole, &p.OwnerName, &coverID, &coverAlbumID, &coverURL, &p.ContainsTrack); err != nil {
			return nil, err
		}
		if coverID != nil {
			p.Cover = &PlaylistCover{TrackID: *coverID, AlbumID: coverAlbumID}
			if coverURL != nil {
				p.Cover.CoverURL = *coverURL
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Update changes name/description/visibility. Owner-only, enforced by caller.
func (s *Store) Update(ctx context.Context, id uuid.UUID, name, description string, visibility Visibility) error {
	return dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE playlists SET name = $2, description = NULLIF($3, ''), visibility = $4, updated_at = NOW()
			WHERE id = $1`, id, name, description, visibility)
		if err != nil {
			return err
		}
		// Without this a PATCH against a deleted playlist returns 200.
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if visibility == VisibilityPrivate {
			if _, err := tx.Exec(ctx, `DELETE FROM playlist_collaborators WHERE playlist_id = $1`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetTIDALAutoDownload turns TIDAL auto-download on or off. Admin-only,
// enforced by the caller. It leaves updated_at alone: the playlist's contents
// have not changed, and bumping it would reorder everyone's playlist list.
func (s *Store) SetTIDALAutoDownload(ctx context.Context, id uuid.UUID, enabled bool) error {
	return dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE playlists SET tidal_auto_download = $2 WHERE id = $1`, id, enabled)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if !enabled {
			_, err = tx.Exec(ctx, `DELETE FROM tidal_quality_checks WHERE playlist_id = $1`, id)
		}
		return err
	})
}

// SetCover points the playlist at an uploaded cover; an empty key goes back
// to the first track's art. Owner-only, enforced by caller.
func (s *Store) SetCover(ctx context.Context, id uuid.UUID, key string) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE playlists SET cover_art_path = NULLIF($2, ''), updated_at = NOW()
		WHERE id = $1`, id, dbtext.Clean(key))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) Delete(ctx context.Context, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM playlists WHERE id = $1`, id)
	if err != nil {
		return err
	}
	// Without this DELETE /playlists/{missing-id} returns 204.
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Safety backstops on the result sets that take no paging parameters. Set far
// above any real value so they never truncate a genuine response, but a
// pathological row set cannot be materialized into memory unbounded.
const (
	maxPlaylistTrackRows = 100000
	maxPlaylistRows      = 10000
)

// TrackDetail is a playlist entry joined with track + artist + album data so
// the UI can render a full row in one query.
type TrackDetail struct {
	Position        int
	TrackID         uuid.UUID
	TIDALOrigin     string // original TIDAL ID when this entry switched to a local copy
	Title           string
	AlbumID         *uuid.UUID
	AlbumTitle      string
	TrackNo         int
	DurationMS      int
	Artist          string // primary artists joined with ", "
	Source          string
	ExternalID      string
	ExternalAlbumID string
	CoverURL        string
	AddedBy         *uuid.UUID
	AddedByName     string
	AddedAt         time.Time
	PlayCount       int // viewer's all-time plays of this track
}

// TIDALQueue is where a playlist's auto-download stands, for clients that
// poll for saved copies.
type TIDALQueue struct {
	Quality QualityCheck
	// Queued entries are waiting for a download the worker will attempt now:
	// a first attempt, or a failed one whose backoff has run out (the same
	// rule as tidaldl's Pending).
	Queued int
	// RetryAt is when the next failed entry's backoff (up to a day) runs out,
	// or nil when none is waiting.
	RetryAt *time.Time
}

// queryer is what the playlist reads need from a pool or a transaction.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// TracksWithQueue reads a playlist's tracks (as tracksDetailed) and its TIDAL
// queue from one snapshot. Read separately, a row added, restored or adopted
// between the reads could be paired with a count that doesn't account for it,
// such as a TIDAL row with nothing queued, and a client would stop polling
// with that row still showing.
func (s *Store) TracksWithQueue(ctx context.Context, id, viewerID uuid.UUID) ([]TrackDetail, TIDALQueue, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, TIDALQueue{}, err
	}
	defer tx.Rollback(ctx)
	tracks, queue, err := tracksWithQueue(ctx, tx, id, viewerID)
	if err != nil {
		return nil, TIDALQueue{}, err
	}
	return tracks, queue, tx.Commit(ctx)
}

func tracksWithQueue(ctx context.Context, tx pgx.Tx, id, viewerID uuid.UUID) ([]TrackDetail, TIDALQueue, error) {
	tracks, err := tracksDetailed(ctx, tx, id, viewerID, maxPlaylistTrackRows, 0)
	if err != nil {
		return nil, TIDALQueue{}, err
	}
	queue, err := tidalQueue(ctx, tx, id)
	return tracks, queue, err
}

// tidalQueue reports the playlist's TIDAL entries auto-download has yet to
// save. Nothing is queued unless the playlist is opted in.
func tidalQueue(ctx context.Context, db queryer, playlistID uuid.UUID) (TIDALQueue, error) {
	var q TIDALQueue
	err := db.QueryRow(ctx, `
		SELECT downloads.*, checks.*
		FROM (
			SELECT COUNT(*) FILTER (WHERE d.status IS DISTINCT FROM 'failed'
									   OR d.next_attempt_at IS NULL
									   OR d.next_attempt_at <= NOW()),
				   MIN(d.next_attempt_at) FILTER (WHERE d.status = 'failed' AND d.next_attempt_at > NOW())
			FROM playlist_tracks pt
			JOIN playlists p ON p.id = pt.playlist_id AND p.tidal_auto_download
			JOIN tracks t ON t.id = pt.track_id
			 AND t.source = 'tidal' AND t.external_id <> '' AND t.deleted_at IS NULL
			LEFT JOIN tidal_downloads d ON d.tidal_id = t.external_id
			WHERE pt.playlist_id = $1
		) downloads CROSS JOIN (`+qualityCounts+`) checks`, playlistID).Scan(
		&q.Queued, &q.RetryAt, &q.Quality.Total, &q.Quality.Pending, &q.Quality.Upgraded, &q.Quality.Failed)
	return q, err
}

// TrackPage reads only the visible page requested by an already authorized
// viewer. Home also asks for the visible total from the same snapshot. MCP
// needs neither a count nor a transaction.
func (s *Store) TrackPage(ctx context.Context, id, viewerID uuid.UUID, limit, offset int, total *int) ([]TrackDetail, error) {
	if total == nil {
		return tracksDetailed(ctx, s.db, id, viewerID, limit, offset)
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	tracks, err := tracksDetailed(ctx, tx, id, viewerID, limit, offset)
	if err != nil {
		return nil, err
	}
	if offset == 0 && len(tracks) < limit {
		*total = len(tracks)
	} else {
		// Count up to the full read's cap. Look up visibility by track ID:
		// right after an import, stale planner statistics can otherwise
		// cause a scan of all visible tracks for every playlist entry.
		err = tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM (
				SELECT 1 FROM playlist_tracks pt
				WHERE pt.playlist_id = $1 AND (
					SELECT `+visiblePlaylistTrack+` FROM tracks t WHERE t.id = pt.track_id
				)
				LIMIT $3
			) visible`, id, viewerID, maxPlaylistTrackRows).Scan(total)
		if err != nil {
			return nil, err
		}
	}
	return tracks, tx.Commit(ctx)
}

// EntryIDs resolves the visible rows exactly as returned by TrackPage. A
// TIDAL download can exist before its playlist entries switch to the local
// copy. Never substitute the new ID for a still-remote occurrence.
func (s *Store) EntryIDs(ctx context.Context, id, viewerID uuid.UUID, refs []trackref.Ref) ([]uuid.UUID, error) {
	var local []uuid.UUID
	var remote []string
	for _, ref := range refs {
		if ref.Source == trackref.SourceTIDAL {
			remote = append(remote, ref.ID)
		} else {
			local = append(local, ref.LocalID)
		}
	}
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT t.id, t.source, t.external_id
		FROM playlist_tracks pt JOIN tracks t ON t.id = pt.track_id
		WHERE pt.playlist_id = $1 AND t.deleted_at IS NULL
		  AND (t.owner_id IS NULL OR t.owner_id = $2)
		  AND (t.id = ANY($3::uuid[]) OR (t.source = 'tidal' AND t.external_id = ANY($4::text[])))`,
		id, viewerID, local, remote)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[string]uuid.UUID, len(refs))
	for rows.Next() {
		var row uuid.UUID
		var source, external string
		if err := rows.Scan(&row, &source, &external); err != nil {
			return nil, err
		}
		found[trackref.Canonical(source, row, external)] = row
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(refs))
	for i, ref := range refs {
		row, ok := found[trackref.Canonical(ref.Source, ref.LocalID, ref.ID)]
		if !ok {
			return nil, ErrNotFound
		}
		ids[i] = row
	}
	return ids, nil
}

// Before ANALYZE, Postgres can estimate just one visible track and scan
// the whole playlist once per track. COALESCE keeps the two selectivity
// guesses from compounding, while leaving the owner filter indexable.
const visiblePlaylistTrack = `COALESCE(t.deleted_at IS NULL, false) AND (t.owner_id IS NULL OR t.owner_id = $2)`

// tracksDetailed returns tracks in a playlist visible to viewerID (global
// tracks + viewer's own personal tracks). Other users' personal tracks are
// silently omitted.
func tracksDetailed(ctx context.Context, db queryer, id, viewerID uuid.UUID, limit, offset int) ([]TrackDetail, error) {
	rows, err := db.Query(ctx, `
		SELECT
			pt.position, pt.track_id, COALESCE(pt.tidal_origin, ''), t.title, t.album_id, COALESCE(a.title, ''),
			COALESCE(t.track_no, 0), t.duration_ms,
			COALESCE(
				(SELECT STRING_AGG(ar.name, ', ' ORDER BY ta.position)
				 FROM track_artists ta
				 JOIN artists ar ON ar.id = ta.artist_id
				 WHERE ta.track_id = t.id AND ta.role = 'primary'),
				''),
			t.source,
			t.external_id,
			COALESCE(t.external_meta->>'album_id', ''),
			COALESCE(t.external_meta->>'cover_url', ''),
			pt.added_by,
			COALESCE(u.username, ''),
			pt.added_at,
			COALESCE(uts.play_count, 0)
		FROM playlist_tracks pt
		JOIN tracks t ON t.id = pt.track_id
		LEFT JOIN albums a ON a.id = t.album_id
		LEFT JOIN users u ON u.id = pt.added_by
		LEFT JOIN user_track_stats uts ON uts.track_id = t.id AND uts.user_id = $2
		WHERE pt.playlist_id = $1 AND `+visiblePlaylistTrack+`
		ORDER BY pt.position ASC
		LIMIT $3 OFFSET $4`, id, viewerID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrackDetail
	for rows.Next() {
		var td TrackDetail
		if err := rows.Scan(
			&td.Position, &td.TrackID, &td.TIDALOrigin, &td.Title, &td.AlbumID, &td.AlbumTitle,
			&td.TrackNo, &td.DurationMS, &td.Artist,
			&td.Source, &td.ExternalID, &td.ExternalAlbumID, &td.CoverURL,
			&td.AddedBy, &td.AddedByName, &td.AddedAt, &td.PlayCount,
		); err != nil {
			return nil, err
		}
		out = append(out, td)
	}
	return out, rows.Err()
}

// lockPlaylist serializes track-list mutations on a playlist. Locking the
// parent row is preferable to locking the current playlist_tracks rows because
// an empty playlist has no child row to lock, and it also prevents concurrent
// playlist deletion while the mutation is in progress.
func lockPlaylist(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var lockedID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM playlists WHERE id = $1 FOR UPDATE`, id).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// AddTracks appends trackIDs to the end of the playlist, preserving order.
func (s *Store) AddTracks(ctx context.Context, id uuid.UUID, trackIDs []uuid.UUID, addedBy uuid.UUID) error {
	return s.AddEntries(ctx, id, trackIDs, nil, addedBy)
}

// AddEntries is AddTracks with each entry's TIDAL origin ("" for none): the
// TIDAL id a track added as `tidal:<id>` stands for when it resolved to the
// library copy auto-download saved, so the entry can fall back to TIDAL if
// that copy is deleted. origins is nil or parallel to trackIDs.
func (s *Store) AddEntries(ctx context.Context, id uuid.UUID, trackIDs []uuid.UUID, origins []string, addedBy uuid.UUID) error {
	if len(trackIDs) == 0 {
		return nil
	}
	// Parallel unnest pads a missing origins array with NULLs.
	if origins != nil && len(origins) != len(trackIDs) {
		return errors.New("origins must match track ids")
	}
	return dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockPlaylist(ctx, tx, id); err != nil {
			return err
		}
		// Read the tail after acquiring the playlist lock, so a concurrent
		// append that held the lock first is visible in this snapshot.
		_, err := tx.Exec(ctx, `
			WITH tail AS (
				SELECT COALESCE(MAX(position), -1) AS pos FROM playlist_tracks WHERE playlist_id = $1
			), appended AS (
				INSERT INTO playlist_tracks (playlist_id, position, track_id, added_by, tidal_origin)
				SELECT $1, tail.pos + t.ord, t.tid, $3, NULLIF(t.origin, '')
				FROM tail CROSS JOIN unnest($2::uuid[], $4::text[]) WITH ORDINALITY AS t(tid, origin, ord)
			)
			UPDATE playlists SET updated_at = NOW() WHERE id = $1`, id, trackIDs, addedBy, origins)
		return err
	})
}

// RemoveTrackAt deletes one position then compacts remaining positions.
func (s *Store) RemoveTrackAt(ctx context.Context, id uuid.UUID, position int) error {
	return dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		return removeTrackAt(ctx, tx, id, position, nil)
	})
}

// RemoveTrackFrom is RemoveTrackAt, or RemoveMatchingTrack if a track is
// expected, that also returns the list the entry was removed from, as
// TracksWithQueue has it for viewerID, and the queue that's left. The
// playlist's lock keeps other edits from coming between them. There are no
// tracks if the list was cut short: removing one lets in another.
func (s *Store) RemoveTrackFrom(ctx context.Context, id, viewerID uuid.UUID, position int, expected *uuid.UUID) (tracks []TrackDetail, queue, left TIDALQueue, err error) {
	err = dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) (err error) {
		if err = lockPlaylist(ctx, tx, id); err != nil {
			return err
		}
		if tracks, queue, err = tracksWithQueue(ctx, tx, id, viewerID); err != nil {
			return err
		}
		if len(tracks) >= maxPlaylistTrackRows {
			tracks = nil
		}
		if err = removeTrackAt(ctx, tx, id, position, expected); err != nil {
			return err
		}
		left, err = tidalQueue(ctx, tx, id)
		return err
	})
	return tracks, queue, left, err
}

// RemoveMatchingTrack refuses a stale position after an intervening edit.
// The match and the removal happen under the same playlist lock.
func (s *Store) RemoveMatchingTrack(ctx context.Context, id uuid.UUID, position int, expected uuid.UUID) error {
	return dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		return removeTrackAt(ctx, tx, id, position, &expected)
	})
}

func removeTrackAt(ctx context.Context, tx pgx.Tx, id uuid.UUID, position int, expected *uuid.UUID) error {
	if err := lockPlaylist(ctx, tx, id); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM playlist_tracks WHERE playlist_id = $1 AND position = $2
		AND ($3::uuid IS NULL OR track_id = $3)`, id, position, expected)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	// Shift in two steps via negative positions: the PK on
	// (playlist_id, position) is checked per row, so a direct
	// position-1 update collides whenever rows aren't scanned in
	// ascending position order.
	if _, err := tx.Exec(ctx, `
		UPDATE playlist_tracks SET position = -position
		WHERE playlist_id = $1 AND position > $2`, id, position); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE playlist_tracks SET position = -position - 1
		WHERE playlist_id = $1 AND position < 0`, id); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE playlists SET updated_at = NOW() WHERE id = $1`, id)
	return err
}

// orderedEntries returns the current entries in the requested order. For
// duplicate tracks, occurrences are matched in their previous position order,
// which deterministically preserves each occurrence's attribution. A reorder
// must be an exact permutation: silently dropping, adding, or duplicating an
// entry would otherwise turn a stale client request into data loss.
func orderedEntries(existing []TrackEntry, trackIDs []uuid.UUID) ([]TrackEntry, error) {
	if len(existing) != len(trackIDs) {
		return nil, ErrInvalidOrder
	}

	// Index occurrences backwards so the head is the oldest occurrence.
	// One-based indices leave zero for a missing or exhausted track.
	head := make(map[uuid.UUID]int, len(existing))
	next := make([]int, len(existing))
	for i := len(existing) - 1; i >= 0; i-- {
		id := existing[i].TrackID
		next[i] = head[id]
		head[id] = i + 1
	}

	ordered := make([]TrackEntry, len(trackIDs))
	for i, id := range trackIDs {
		n := head[id]
		if n == 0 {
			return nil, ErrInvalidOrder
		}
		ordered[i] = existing[n-1]
		head[id] = next[n-1]
	}
	return ordered, nil
}

type reorderEntry struct {
	TrackEntry
	visible bool
}

func mergeVisibleOrder(allEntries []reorderEntry, orderedVisible []TrackEntry) []reorderEntry {
	visibleIndex := 0
	for i := range allEntries {
		if !allEntries[i].visible {
			continue
		}
		allEntries[i].TrackEntry = orderedVisible[visibleIndex]
		visibleIndex++
	}
	return allEntries
}

// ReplaceOrder rewrites the entries visible to viewerID from an exact
// permutation of their current track IDs. Entries owned by another user, and
// those of soft-deleted tracks, which come back if their file does, are
// retained in their existing relative slots.
func (s *Store) ReplaceOrder(ctx context.Context, id, viewerID uuid.UUID, trackIDs []uuid.UUID) error {
	return dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		// tidal_restore_remote_entries (migration 0020) takes this same lock
		// so a local soft delete cannot commit between the snapshot and the
		// new order.
		if err := lockPlaylist(ctx, tx, id); err != nil {
			return err
		}

		// Snapshot all entries. Only the viewer-visible projection is
		// validated/reordered; hidden ones keep their relative slots.
		allEntries := make([]reorderEntry, 0, len(trackIDs))
		visibleEntries := make([]TrackEntry, 0, len(trackIDs))
		rows, err := tx.Query(ctx, `
			SELECT pt.position, pt.track_id,
			       t.deleted_at IS NULL AND (t.owner_id IS NULL OR t.owner_id = $2) AS visible
			FROM playlist_tracks pt
			JOIN tracks t ON t.id = pt.track_id
			WHERE pt.playlist_id = $1
			ORDER BY pt.position`, id, viewerID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var entry reorderEntry
			if err := rows.Scan(&entry.Position, &entry.TrackID, &entry.visible); err != nil {
				rows.Close()
				return err
			}
			allEntries = append(allEntries, entry)
			if entry.visible {
				visibleEntries = append(visibleEntries, entry.TrackEntry)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		orderedVisible, err := orderedEntries(visibleEntries, trackIDs)
		if err != nil {
			return err
		}
		allEntries = mergeVisibleOrder(allEntries, orderedVisible)

		// Move only displaced occurrences. The other columns stay on their
		// original rows, including nullable attribution and TIDAL origins.
		var from, to []int32
		for i, entry := range allEntries {
			if entry.Position != i {
				from = append(from, int32(entry.Position))
				to = append(to, int32(i))
			}
		}
		if len(from) > 0 {
			// As in RemoveTrackAt, use temporary negative positions to avoid
			// per-row primary key collisions, including swaps with slot zero.
			if _, err := tx.Exec(ctx, `
				UPDATE playlist_tracks pt SET position = -m.dest - 1
				FROM unnest($2::int[], $3::int[]) AS m(src, dest)
				WHERE pt.playlist_id = $1 AND pt.position = m.src`, id, from, to); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE playlist_tracks SET position = -position - 1
				WHERE playlist_id = $1 AND position < 0`, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE playlists SET updated_at = NOW() WHERE id = $1`, id); err != nil {
			return err
		}
		return nil
	})
}

// --- Collaborators ---

// InviteCollaborator creates a pending collaborator row. Only callable on
// collaborative playlists. Re-invites (after decline / removal) replace the
// old row.
func (s *Store) InviteCollaborator(ctx context.Context, playlistID, userID uuid.UUID, role CollaboratorRole) error {
	tag, err := s.db.Exec(ctx, `
		INSERT INTO playlist_collaborators (playlist_id, user_id, role, status)
		SELECT $1, $2, $3, 'pending'
		FROM playlists
		WHERE id = $1 AND visibility = 'collaborative'
		ON CONFLICT (playlist_id, user_id) DO UPDATE
		SET role = EXCLUDED.role,
		    status = 'pending',
		    invited_at = NOW(),
		    accepted_at = NULL`, playlistID, userID, role)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrForbidden
	}
	return err
}

func (s *Store) SetCollaboratorStatus(ctx context.Context, playlistID, userID uuid.UUID, status CollaboratorStatus) error {
	var acceptedAt any
	if status == StatusAccepted {
		acceptedAt = time.Now()
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE playlist_collaborators pc
		SET status = $3, accepted_at = $4
		FROM playlists p
		WHERE pc.playlist_id = $1
		  AND pc.user_id = $2
		  AND pc.status = 'pending'
		  AND p.id = pc.playlist_id
		  AND p.visibility = 'collaborative'`, playlistID, userID, status, acceptedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) RemoveCollaborator(ctx context.Context, playlistID, userID uuid.UUID) error {
	tag, err := s.db.Exec(ctx, `
		DELETE FROM playlist_collaborators WHERE playlist_id = $1 AND user_id = $2`, playlistID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetCollaboratorRole(ctx context.Context, playlistID, userID uuid.UUID, role CollaboratorRole) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE playlist_collaborators SET role = $3
		WHERE playlist_id = $1 AND user_id = $2 AND status = 'accepted'`, playlistID, userID, role)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// scanCollaborators drains rows selecting the standard collaborator column
// set (playlist_id, user_id, username, role, status, invited_at, accepted_at).
func scanCollaborators(rows pgx.Rows) ([]Collaborator, error) {
	defer rows.Close()
	var out []Collaborator
	for rows.Next() {
		var c Collaborator
		if err := rows.Scan(&c.PlaylistID, &c.UserID, &c.Username, &c.Role, &c.Status, &c.InvitedAt, &c.AcceptedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) ListCollaborators(ctx context.Context, playlistID uuid.UUID) ([]Collaborator, error) {
	rows, err := s.db.Query(ctx, `
		SELECT pc.playlist_id, pc.user_id, u.username, pc.role, pc.status, pc.invited_at, pc.accepted_at
		FROM playlist_collaborators pc
		JOIN users u ON u.id = pc.user_id
		WHERE pc.playlist_id = $1
		ORDER BY pc.invited_at ASC`, playlistID)
	if err != nil {
		return nil, err
	}
	return scanCollaborators(rows)
}

type PendingInvite struct {
	PlaylistID   uuid.UUID
	PlaylistName string
	OwnerID      uuid.UUID
	OwnerName    string
	Role         CollaboratorRole
	InvitedAt    time.Time
}

// PendingInvitesDetailed lists pending invites joined with playlist + owner
// info so the UI can present a meaningful accept/decline prompt.
func (s *Store) PendingInvitesDetailed(ctx context.Context, userID uuid.UUID) ([]PendingInvite, error) {
	rows, err := s.db.Query(ctx, `
		SELECT p.id, p.name, p.owner_id, u.username, pc.role, pc.invited_at
		FROM playlist_collaborators pc
		JOIN playlists p ON p.id = pc.playlist_id
		JOIN users u ON u.id = p.owner_id
		WHERE pc.user_id = $1 AND pc.status = 'pending' AND p.visibility = 'collaborative'
		ORDER BY pc.invited_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingInvite
	for rows.Next() {
		var p PendingInvite
		if err := rows.Scan(&p.PlaylistID, &p.PlaylistName, &p.OwnerID, &p.OwnerName, &p.Role, &p.InvitedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// EffectiveRole reports what the user can do with the playlist:
//   - "owner"   — full control
//   - "editor"  — can modify tracks
//   - "viewer"  — can view/play only
//   - ""        — no access
func (s *Store) EffectiveRole(ctx context.Context, playlistID, userID uuid.UUID) (string, error) {
	var role string
	err := s.db.QueryRow(ctx, `
		SELECT `+effectiveRole+` FROM playlists p `+acceptedCollaborator+`
		WHERE p.id = $2`, userID, playlistID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return role, err
}

// OwnedPlaylist includes the oldest accepted editor, falling back to the
// oldest accepted viewer. Pending invitations don't count.
type OwnedPlaylist struct {
	ID            uuid.UUID
	Name          string
	SuggestedHeir *uuid.UUID
}

func (s *Store) OwnedPlaylists(ctx context.Context, userID uuid.UUID) ([]OwnedPlaylist, error) {
	rows, err := s.db.Query(ctx, `
		SELECT p.id, p.name, (
			SELECT pc.user_id FROM playlist_collaborators pc
			WHERE pc.playlist_id = p.id AND pc.status = 'accepted'
			ORDER BY CASE pc.role WHEN 'editor' THEN 0 ELSE 1 END, pc.accepted_at
			LIMIT 1
		)
		FROM playlists p WHERE p.owner_id = $1
		ORDER BY p.created_at ASC LIMIT $2`, userID, maxPlaylistRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OwnedPlaylist
	for rows.Next() {
		var o OwnedPlaylist
		if err := rows.Scan(&o.ID, &o.Name, &o.SuggestedHeir); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// TransferOwnershipTx transfers the locked playlists in the caller's
// transaction and removes each new owner's own collaborator row.
func TransferOwnershipTx(ctx context.Context, tx pgx.Tx, playlistIDs, newOwners []uuid.UUID) error {
	if len(playlistIDs) != len(newOwners) {
		return errors.New("each playlist requires a new owner")
	}
	_, err := tx.Exec(ctx, `
		WITH moved AS (
			UPDATE playlists p SET owner_id = m.owner_id, updated_at = NOW()
			FROM unnest($1::uuid[], $2::uuid[]) AS m(playlist_id, owner_id)
			WHERE p.id = m.playlist_id
			RETURNING p.id, p.owner_id
		)
		DELETE FROM playlist_collaborators pc USING moved
		WHERE pc.playlist_id = moved.id AND pc.user_id = moved.owner_id`, playlistIDs, newOwners)
	return err
}
