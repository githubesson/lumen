package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/trackref"
)

type TrackDetail struct {
	ID              uuid.UUID
	Title           string
	AlbumID         *uuid.UUID
	AlbumTitle      string
	TrackNo         int
	DiscNo          int
	DurationMS      int
	Genre           string
	Year            int
	Composer        string
	Comments        string
	Format          string
	Bitrate         int
	BitDepth        int
	SampleRate      int
	Channels        int
	FilePath        string
	FileSize        int64
	Source          string
	ExternalID      string
	ExternalAlbumID string
	CoverURL        string
	Artists         []TrackArtist
	CoverArtPath    string
	OwnerID         *uuid.UUID // nil for global tracks
	CreatedAt       time.Time
	// LinkedTo is the track this one is linked to and hidden behind.
	LinkedTo *uuid.UUID
	// Linked: other tracks are linked with this one. FilePath and the audio
	// fields (Format, Bitrate, BitDepth, SampleRate, Channels, DurationMS, FileSize)
	// then describe the group's best file, the one that plays.
	Linked bool
	// RowFilePath is the track's own file, FilePath unless Linked.
	RowFilePath string
}

type TrackArtist struct {
	ID   uuid.UUID
	Name string
	Role string
}

// TrackPlayback contains only the fields needed to open a local file or route
// a materialized remote track to its source.
type TrackPlayback struct {
	ID         uuid.UUID // not the one asked for if another track took its place
	FilePath   string
	Format     string
	Source     string
	ExternalID string
	// Others are a linked group's other files, best first, for when FilePath
	// (the best) can't be opened.
	Others []PlaybackFile
}

// PlaybackFile is a local file a track can play from.
type PlaybackFile struct {
	FilePath string
	Format   string
}

// GetTrackPlayback applies the same access checks as GetTrack without loading
// album or artist metadata. Hidden remote tracks remain playable, as do
// tracks hidden behind a linked track. A linked track plays its group's best
// file.
func (s *Store) GetTrackPlayback(ctx context.Context, id, viewerID uuid.UUID) (*TrackPlayback, error) {
	t := &TrackPlayback{ID: id}
	var linked, replaced bool
	err := s.db.QueryRow(ctx, `
		SELECT t.file_path, t.format, t.source, t.external_id, `+hasLinkedSQL+`, t.deleted_at IS NOT NULL
		FROM tracks t
		WHERE t.id = $1 AND `+liveOrReplaced+`
		  AND `+trackVisibleP2, id, viewerID).
		Scan(&t.FilePath, &t.Format, &t.Source, &t.ExternalID, &linked, &replaced)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if replaced {
		now, err := s.successor(ctx, id)
		if err != nil {
			return nil, err
		}
		return s.GetTrackPlayback(ctx, now, viewerID)
	}
	if linked && t.Source == "local" {
		files, err := s.linkedFiles(ctx, id)
		if err != nil {
			return nil, err
		}
		for i, f := range files {
			if i == 0 {
				t.FilePath, t.Format = f.FilePath, f.Format
			} else {
				t.Others = append(t.Others, PlaybackFile{FilePath: f.FilePath, Format: f.Format})
			}
		}
	}
	return t, nil
}

// TrackAlias is alternate metadata captured from a file that was deduplicated
// into an existing track. Only TrackVersions loads it, for the signed-in track
// detail endpoint, which serializes file names but never server paths.
type TrackAlias struct {
	FilePath    string
	Title       string
	ArtistNames string
	AlbumTitle  string
	// TagsSwapped: AdoptFullerAliases swapped this alias's tags with the
	// track's, so they came from the track's file, and the track's from
	// FilePath.
	TagsSwapped bool
}

// MaxTrackAliases bounds how many versions TrackVersions returns: re-uploading
// the same audio under new names adds an alias each time.
const MaxTrackAliases = 20

// TrackVersionSet is what the versions view shows besides the track itself.
type TrackVersionSet struct {
	Aliases []TrackAlias // up to MaxTrackAliases: a swapped one first, then oldest first
	Total   int          // how many aliases there are in all
	Edited  bool         // the track's metadata was set on purpose, not read from a file
}

// TrackVersions lists a track's other metadata versions. Callers check the
// viewer can see the track.
func (s *Store) TrackVersions(ctx context.Context, trackID uuid.UUID) (TrackVersionSet, error) {
	var vs TrackVersionSet
	if err := s.db.QueryRow(ctx, `SELECT metadata_edited_at IS NOT NULL FROM tracks WHERE id = $1`, trackID).
		Scan(&vs.Edited); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return vs, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT file_path, COALESCE(title, ''), COALESCE(artist_names, ''), COALESCE(album_title, ''),
		       tags_swapped, COUNT(*) OVER ()
		FROM track_aliases WHERE track_id = $1
		ORDER BY tags_swapped DESC, created_at, id
		LIMIT $2`, trackID, MaxTrackAliases)
	if err != nil {
		return vs, err
	}
	defer rows.Close()
	for rows.Next() {
		var a TrackAlias
		if err := rows.Scan(&a.FilePath, &a.Title, &a.ArtistNames, &a.AlbumTitle, &a.TagsSwapped, &vs.Total); err != nil {
			return vs, err
		}
		vs.Aliases = append(vs.Aliases, a)
	}
	return vs, rows.Err()
}

// albumCoverFor is the cover of album "a" as seen by userExpr (a SQL
// expression): shared artwork first, otherwise that user's own personal-upload
// cover. Personal covers never leak to other users.
func albumCoverFor(userExpr string) string {
	return `COALESCE(NULLIF(a.cover_art_path, ''), (
		SELECT pc.cover_art_path FROM album_personal_covers pc
		WHERE pc.album_id = a.id AND pc.user_id = ` + userExpr + `))`
}

// albumHasCoverFor reports whether albumCoverFor(userExpr) is non-empty.
func albumHasCoverFor(userExpr string) string {
	return `(NULLIF(a.cover_art_path, '') IS NOT NULL OR EXISTS (
		SELECT 1 FROM album_personal_covers pc
		WHERE pc.album_id = a.id AND pc.user_id = ` + userExpr + `))`
}

// trackDetailSelect is the shared single-track projection used by GetTrack and
// GetTrackPublic. coverUser is the SQL expression whose personal album cover
// may be used: the viewer for GetTrack, NULL for public reads (so a global
// track never carries anyone's personal art to the public).
func trackDetailSelect(coverUser string) string {
	return `
	SELECT
		t.id, t.title, t.album_id,
		a.title, ` + albumCoverFor(coverUser) + `,
		COALESCE(t.track_no, 0), COALESCE(t.disc_no, 0),
		t.duration_ms,
		COALESCE(t.genre, ''), COALESCE(t.year, 0),
		COALESCE(t.composer, ''), COALESCE(t.comments, ''),
		t.format,
		COALESCE(t.bitrate, 0), COALESCE(t.bit_depth, 0), COALESCE(t.sample_rate, 0), COALESCE(t.channels, 0),
		t.file_path, t.file_size,
		t.source, t.external_id, COALESCE(t.external_meta->>'album_id', ''),
		COALESCE(t.external_meta->>'cover_url', ''),
		t.created_at, t.owner_id, t.linked_to, ` + hasLinkedSQL + `, t.deleted_at IS NOT NULL
	FROM tracks t
	LEFT JOIN albums a ON a.id = t.album_id
	WHERE t.id = $1 AND ` + liveOrReplaced
}

// GetTrack returns the full metadata for a single track by id, including
// joined artists and album info. Returns ErrNotFound if missing, soft-deleted,
// or not visible to viewerID (not global and not owned by viewerID).
func (s *Store) GetTrack(ctx context.Context, id, viewerID uuid.UUID) (*TrackDetail, error) {
	return s.getTrackDetail(ctx, trackDetailSelect("$2")+` AND `+trackVisibleP2, id, viewerID)
}

// GetTrackPublic returns the full metadata for a single shared-library track,
// for callers that gate access some other way (today: the HMAC signature on a
// share URL). Personal uploads report ErrNotFound: they are their owner's
// private files, and a share link must not turn them into a public download.
// Skips the favorite join.
func (s *Store) GetTrackPublic(ctx context.Context, id uuid.UUID) (*TrackDetail, error) {
	return s.getTrackDetail(ctx, trackDetailSelect("NULL")+` AND t.owner_id IS NULL`, id)
}

// TrackIsPublic reports whether GetTrackPublic would find id, without loading
// it. Public media routes call it before serving an already rendered clip, so
// a cached render doesn't outlive its track's deletion, and clips of personal
// uploads rendered while those were still shareable stop being served.
func (s *Store) TrackIsPublic(ctx context.Context, id uuid.UUID) (bool, error) {
	var replaced bool
	err := s.db.QueryRow(ctx, `
		SELECT t.deleted_at IS NOT NULL FROM tracks t
		WHERE t.id = $1 AND t.owner_id IS NULL AND `+liveOrReplaced, id).Scan(&replaced)
	if err == nil && replaced {
		_, err = s.successor(ctx, id)
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// getTrackDetail runs a trackDetailSelect-shaped query (args[0] must be the
// track id) and hydrates the joined artist rows. For a track that was replaced
// it returns the one that took its place.
func (s *Store) getTrackDetail(ctx context.Context, query string, args ...any) (*TrackDetail, error) {
	t := &TrackDetail{}
	var (
		albumID  *uuid.UUID
		albTitle *string
		coverPth *string
		replaced bool
	)
	err := s.db.QueryRow(ctx, query, args...).Scan(
		&t.ID, &t.Title, &albumID,
		&albTitle, &coverPth,
		&t.TrackNo, &t.DiscNo,
		&t.DurationMS,
		&t.Genre, &t.Year,
		&t.Composer, &t.Comments,
		&t.Format,
		&t.Bitrate, &t.BitDepth, &t.SampleRate, &t.Channels,
		&t.FilePath, &t.FileSize,
		&t.Source, &t.ExternalID, &t.ExternalAlbumID, &t.CoverURL,
		&t.CreatedAt, &t.OwnerID, &t.LinkedTo, &t.Linked, &replaced,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if replaced {
		now, err := s.successor(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		return s.getTrackDetail(ctx, query, append([]any{now}, args[1:]...)...)
	}
	t.RowFilePath = t.FilePath
	if t.Linked && t.Source == "local" {
		files, err := s.linkedFiles(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		t.Linked = len(files) > 1
		if len(files) > 0 {
			best := files[0]
			t.FilePath, t.FileSize, t.Format = best.FilePath, best.FileSize, best.Format
			t.Bitrate, t.SampleRate, t.Channels = best.Bitrate, best.SampleRate, best.Channels
			t.BitDepth = best.BitDepth
			t.DurationMS = best.DurationMS
		}
	} else {
		t.Linked = false
	}
	t.AlbumID = albumID
	if albTitle != nil {
		t.AlbumTitle = *albTitle
	}
	if coverPth != nil {
		t.CoverArtPath = *coverPth
	}
	rows, err := s.db.Query(ctx, `
		SELECT ar.id, ar.name, ta.role
		FROM track_artists ta
		JOIN artists ar ON ar.id = ta.artist_id
		WHERE ta.track_id = $1
		ORDER BY ta.position ASC`, args[0])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ta TrackArtist
		if err := rows.Scan(&ta.ID, &ta.Name, &ta.Role); err != nil {
			return nil, err
		}
		t.Artists = append(t.Artists, ta)
	}
	return t, rows.Err()
}

// AlbumCoverPath looks up just the cover art path for an album.
func (s *Store) AlbumCoverPath(ctx context.Context, albumID uuid.UUID) (string, error) {
	var p *string
	err := s.db.QueryRow(ctx, `SELECT cover_art_path FROM albums WHERE id = $1`, albumID).Scan(&p)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if p == nil {
		return "", ErrNotFound
	}
	return *p, nil
}

// AlbumCoverPathForUser returns the album cover as seen by userID (shared
// artwork, else that user's personal-upload cover) without a visibility
// check. Only for signed public URLs, whose signature binds the user.
func (s *Store) AlbumCoverPathForUser(ctx context.Context, albumID, userID uuid.UUID) (string, error) {
	var p *string
	err := s.db.QueryRow(ctx, `SELECT `+albumCoverFor("$2")+` FROM albums a WHERE a.id = $1`, albumID, userID).Scan(&p)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if p == nil || *p == "" {
		return "", ErrNotFound
	}
	return *p, nil
}

// AlbumCoverPathForViewer looks up cover art only when the album has at least
// one track visible to viewerID. Use this for authenticated cover routes.
func (s *Store) AlbumCoverPathForViewer(ctx context.Context, albumID, viewerID uuid.UUID) (string, error) {
	var p *string
	err := s.db.QueryRow(ctx, `
		SELECT `+albumCoverFor("$2")+`
		FROM albums a
		WHERE a.id = $1
		  AND EXISTS (
		    SELECT 1
		    FROM tracks t
		    WHERE t.album_id = a.id
		      AND t.deleted_at IS NULL
		      AND t.library_visible = TRUE
		      AND `+trackVisibleP2+`
		  )`, albumID, viewerID).Scan(&p)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	if p == nil || *p == "" {
		return "", ErrNotFound
	}
	return *p, nil
}

type RemoteCover struct {
	Source   string
	CoverID  string
	CoverURL string
}

// RemoteAlbumCoverForViewer returns remote artwork for a hidden streamed album
// when the viewer has encountered one of its tracks through a playlist,
// favorite, or play history. Local album covers are handled by
// AlbumCoverPathForViewer; this is the passthrough fallback for sources like
// TIDAL that store artwork URLs in track external metadata.
func (s *Store) RemoteAlbumCoverForViewer(ctx context.Context, albumID, viewerID uuid.UUID) (RemoteCover, error) {
	var c RemoteCover
	err := s.db.QueryRow(ctx, `
		SELECT
			t.source,
			COALESCE(t.external_meta->>'cover_id', ''),
			COALESCE(t.external_meta->>'cover_url', '')
		FROM tracks t
		WHERE t.album_id = $1
		  AND t.deleted_at IS NULL
		  AND t.source <> 'local'
		  AND (
		    COALESCE(t.external_meta->>'cover_id', '') <> ''
		    OR COALESCE(t.external_meta->>'cover_url', '') <> ''
		  )
		  AND (
		    EXISTS (
		      SELECT 1
		      FROM playlist_tracks pt
		      JOIN playlists p ON p.id = pt.playlist_id
		      LEFT JOIN playlist_collaborators pc
		        ON pc.playlist_id = p.id
		       AND pc.user_id = $2
		       AND pc.status = 'accepted'
		       AND p.visibility = 'collaborative'
		      WHERE pt.track_id = t.id
		        AND (p.owner_id = $2 OR pc.user_id IS NOT NULL)
		    )
		    OR EXISTS (
		      SELECT 1 FROM user_track_stats uts
		      WHERE uts.track_id = t.id AND uts.user_id = $2
		    )
		    OR EXISTS (
		      SELECT 1 FROM play_history ph
		      WHERE ph.track_id = t.id AND ph.user_id = $2
		    )
		  )
		ORDER BY
			(COALESCE(t.external_meta->>'cover_id', '') <> '') DESC,
			t.created_at DESC
		LIMIT 1`, albumID, viewerID).Scan(&c.Source, &c.CoverID, &c.CoverURL)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RemoteCover{}, ErrNotFound
		}
		return RemoteCover{}, err
	}
	return c, nil
}

// RemoteAlbumCover is the viewer-less variant of RemoteAlbumCoverForViewer,
// for signed public endpoints (share pages) where the HMAC signature on the
// URL is the authorization instead of a session.
func (s *Store) RemoteAlbumCover(ctx context.Context, albumID uuid.UUID) (RemoteCover, error) {
	var c RemoteCover
	err := s.db.QueryRow(ctx, `
		SELECT
			t.source,
			COALESCE(t.external_meta->>'cover_id', ''),
			COALESCE(t.external_meta->>'cover_url', '')
		FROM tracks t
		WHERE t.album_id = $1
		  AND t.deleted_at IS NULL
		  AND t.source <> 'local'
		  AND (
		    COALESCE(t.external_meta->>'cover_id', '') <> ''
		    OR COALESCE(t.external_meta->>'cover_url', '') <> ''
		  )
		ORDER BY
			(COALESCE(t.external_meta->>'cover_id', '') <> '') DESC,
			t.created_at DESC
		LIMIT 1`, albumID).Scan(&c.Source, &c.CoverID, &c.CoverURL)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RemoteCover{}, ErrNotFound
		}
		return RemoteCover{}, err
	}
	return c, nil
}

type TrackListItem struct {
	ID         uuid.UUID
	Title      string
	AlbumID    *uuid.UUID
	AlbumTitle string
	TrackNo    int
	DurationMS int
	Artist     string // primary artist, comma-joined for display
	Aka        string // " • "-joined distinct alternate titles from track_aliases; empty when none
	CreatedAt  time.Time
	Favorited  bool // populated by ListRecent and ListFavorites
	Owned      bool // true when the track is the viewer's own personal upload
	Source     string
	ExternalID string
	CoverURL   string
}

type ListTracksParams struct {
	Sort     string    // recent, title, artist, album, duration
	ViewerID uuid.UUID // filter to global + this user's personal tracks
	Limit    int
	Offset   int
	Query    string // optional fuzzy search (title/album/artist via pg_trgm)
}

type AlbumListItem struct {
	ID            uuid.UUID
	Title         string
	ArtistID      *uuid.UUID
	ArtistName    string
	IsCompilation bool
	ReleaseYear   int
	TrackCount    int
	DurationMS    int64
	HasCover      bool
}

type AlbumDetail struct {
	AlbumListItem
	CoverArtPath string
	// TIDALAlbumID is the TIDAL release this album is a copy of, or "".
	TIDALAlbumID string
	// ArtistHasPage says whether the album artist (ArtistID) has an artist
	// page for the viewer, by the test GetArtist uses (artistHasPage). Only
	// GetAlbum fills it.
	ArtistHasPage bool
}

type ArtistListItem struct {
	ID         uuid.UUID
	Name       string
	TrackCount int
	AlbumCount int
}

// Album scope: a track is visible to a viewer if it is global (owner_id IS NULL)
// or owned by the viewer. An album or artist is visible if at least one such
// track exists.

// albumVisible is whether album `a` has a track visible to the viewer in $1.
const albumVisible = `EXISTS (SELECT 1 FROM tracks t WHERE t.album_id = a.id AND ` + artistPageTrackP1 + `)`

// albumSearch selects the visible albums whose title, or album artist's name,
// contains the text in the placeholder q. An OR across the two tables could
// use neither trigram index. top is appended to both halves: the order and
// limit of the page wanted, or nothing.
func albumSearch(q, top string) string {
	return `
		(SELECT a.id, a.title FROM albums a
		 WHERE a.title ILIKE '%' || ` + q + ` || '%' AND ` + albumVisible + top + `)
		UNION
		(SELECT a.id, a.title FROM albums a
		 WHERE a.album_artist_id IN (SELECT id FROM artists WHERE name ILIKE '%' || ` + q + ` || '%')
		   AND ` + albumVisible + top + `)`
}

// ListAlbums returns albums sorted by title with pagination + optional query.
// Only albums with at least one track visible to viewerID are included.
func (s *Store) ListAlbums(ctx context.Context, viewerID uuid.UUID, limit, offset int, query string) ([]AlbumListItem, error) {
	limit, offset = clampListPage(limit, offset, 60)
	matches := `SELECT a.id, a.title FROM albums a WHERE ` + albumVisible
	args := []any{viewerID, limit, offset}
	if query != "" {
		matches = albumSearch("$4", ` ORDER BY a.title ASC, a.id ASC LIMIT $2::bigint + $3::bigint`)
		args = append(args, query)
	}
	rows, err := s.db.Query(ctx, `
		WITH page AS MATERIALIZED (
			SELECT a.id FROM (`+matches+`) a
			ORDER BY a.title ASC, a.id ASC
			LIMIT $2 OFFSET $3
		)
		SELECT a.id, a.title, a.album_artist_id, COALESCE(aa.name, ''),
		       a.is_compilation, COALESCE(a.release_year, 0),
		       c.track_count, c.duration_ms,
		       `+albumHasCoverFor("$1")+` AS has_cover
		FROM page
		JOIN albums a ON a.id = page.id
		LEFT JOIN artists aa ON aa.id = a.album_artist_id
		CROSS JOIN LATERAL (
			SELECT COUNT(*)::int AS track_count, COALESCE(SUM(t.duration_ms), 0)::bigint AS duration_ms
			FROM tracks t
			WHERE t.album_id = a.id AND `+artistPageTrackP1+`
		) c
		ORDER BY a.title ASC, a.id ASC`, s.planned(args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AlbumListItem, 0, limit)
	for rows.Next() {
		var a AlbumListItem
		if err := rows.Scan(&a.ID, &a.Title, &a.ArtistID, &a.ArtistName,
			&a.IsCompilation, &a.ReleaseYear, &a.TrackCount, &a.DurationMS, &a.HasCover); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountAlbums returns the total number of albums matching the same filter as
// ListAlbums.
func (s *Store) CountAlbums(ctx context.Context, viewerID uuid.UUID, query string) (int64, error) {
	var total int64
	if query != "" {
		err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM (`+albumSearch("$2", "")+`) a`, s.planned(viewerID, query)...).Scan(&total)
		return total, err
	}
	err := s.db.QueryRow(ctx, `
		SELECT COUNT(DISTINCT t.album_id) FROM tracks t
		WHERE `+artistPageTrackP1, viewerID).Scan(&total)
	return total, err
}

// GetAlbum returns a single album with aggregate info if it has any tracks
// visible to viewerID.
func (s *Store) GetAlbum(ctx context.Context, albumID, viewerID uuid.UUID) (*AlbumDetail, error) {
	var a AlbumDetail
	var cover *string
	err := s.db.QueryRow(ctx, `
		SELECT a.id, a.title, a.album_artist_id, COALESCE(aa.name, ''),
		       a.is_compilation, COALESCE(a.release_year, 0),
		       COUNT(t.id)::int, COALESCE(SUM(t.duration_ms), 0)::bigint,
		       `+albumHasCoverFor("$2")+` AS has_cover,
		       `+albumCoverFor("$2")+`,
		       COALESCE(a.tidal_album_id, ''),
		       `+artistHasPage("a.album_artist_id", artistPageTrackP2)+`
		FROM albums a
		LEFT JOIN artists aa ON aa.id = a.album_artist_id
		INNER JOIN tracks t ON t.album_id = a.id
		    AND t.deleted_at IS NULL
		    AND t.library_visible = TRUE
		    AND `+trackVisibleP2+`
		WHERE a.id = $1
		GROUP BY a.id, aa.name`, albumID, viewerID).
		Scan(&a.ID, &a.Title, &a.ArtistID, &a.ArtistName,
			&a.IsCompilation, &a.ReleaseYear, &a.TrackCount, &a.DurationMS, &a.HasCover, &cover,
			&a.TIDALAlbumID, &a.ArtistHasPage)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if cover != nil {
		a.CoverArtPath = *cover
	}
	return &a, nil
}

// Safety backstops on the result sets that take no paging parameters. Set far
// above any real value — a 5000-track album or a 200k-favorite user does not
// exist — so they never truncate a genuine response, but a pathological or
// corrupted row set cannot be materialized into memory unbounded.
const (
	maxUnpagedTrackRows  = 5000
	maxReplayBuckets     = 4000
	maxReplayYearBuckets = 200
)

// ListAlbumTracks returns every track on an album that the viewer can see,
// sorted by disc/track number.
func (s *Store) ListAlbumTracks(ctx context.Context, albumID, viewerID uuid.UUID) ([]TrackListItem, error) {
	rows, err := s.db.Query(ctx, `
		SELECT
			t.id, t.title, t.album_id, COALESCE(a.title, ''),
			COALESCE(t.track_no, 0), t.duration_ms,
			COALESCE(STRING_AGG(ar.name, ', ' ORDER BY ta.position) FILTER (WHERE ta.role = 'primary'), ''),
			`+akaSubquery+`,
			COALESCE(t.owner_id = $2, FALSE) AS owned,
			t.source, t.external_id, COALESCE(t.external_meta->>'cover_url', ''),
			t.created_at
		FROM tracks t
		LEFT JOIN albums a ON a.id = t.album_id
		LEFT JOIN track_artists ta ON ta.track_id = t.id
		LEFT JOIN artists ar ON ar.id = ta.artist_id
		WHERE t.album_id = $1 AND t.deleted_at IS NULL
		  AND t.library_visible = TRUE
		  AND `+trackVisibleP2+`
		GROUP BY t.id, a.title
		ORDER BY COALESCE(t.disc_no, 0) ASC, COALESCE(t.track_no, 0) ASC, t.title ASC
		LIMIT $3`,
		albumID, viewerID, maxUnpagedTrackRows)
	if err != nil {
		return nil, err
	}
	return scanTrackListItems(rows, 0)
}

// trackVisibleP1 and trackVisibleP2 are the viewer-visibility predicate — the
// sole in-DB gate that stops one user from reading another user's private
// uploads. A track row is visible when it is global (owner_id IS NULL) or owned
// by the viewer. The suffix names the positional placeholder the viewer's id is
// bound to ($1 or $2) in the surrounding query.
//
// This invariant was previously copy-pasted inline ~26 times across read.go,
// stats.go and playlists. Keeping it in exactly one place makes it greppable
// and means a schema/rule change (or a forgotten copy) can't silently open a
// cross-user leak. Concatenating these consts back into each query reproduces
// the identical SQL text the literals produced before.
const (
	trackVisibleP1 = "(t.owner_id IS NULL OR t.owner_id = $1)"
	trackVisibleP2 = "(t.owner_id IS NULL OR t.owner_id = $2)"
)

// artistPageTrackP1 and artistPageTrackP2 are what a track `t` needs to give
// the artists it credits, in any role, a page: it is in the library (not a
// hidden copy of a TIDAL play), not deleted, and visible to the viewer.
// GetArtist, the page itself, finds the artist through these tracks, and
// artistHasPage asks whether there are any, so a link the server says has a
// page can't open "not found". The suffix is the viewer's placeholder.
const (
	artistPageTrackP1 = "t.deleted_at IS NULL AND t.library_visible = TRUE AND " + trackVisibleP1
	artistPageTrackP2 = "t.deleted_at IS NULL AND t.library_visible = TRUE AND " + trackVisibleP2
)

// artistHasPage is a boolean SQL expression: whether GetArtist would find the
// artist whose id is in the column `artistID` (false for NULL). `pageTrack`
// is artistPageTrackP1 or artistPageTrackP2. Its own `ta` and `t` hide any
// outer aliases of the same names, which lets it use the shared predicate.
func artistHasPage(artistID, pageTrack string) string {
	return `EXISTS (
		SELECT 1 FROM track_artists ta
		INNER JOIN tracks t ON t.id = ta.track_id AND ` + pageTrack + `
		WHERE ta.artist_id = ` + artistID + `)`
}

// clampListPage applies the standard list-pagination bounds shared by the
// paginated list endpoints: a non-positive limit falls back to def, the limit
// is capped at 500, and a negative offset is floored at 0. An offset past any
// library is capped too, so that limit + offset can't overflow in SQL.
func clampListPage(limit, offset, def int) (int, int) {
	if limit <= 0 {
		limit = def
	}
	if limit > 500 {
		limit = 500
	}
	return limit, min(max(offset, 0), math.MaxInt32)
}

// planned prepares args for a catalog query that Postgres should plan anew for
// them. The best plan depends on how common the searched text is, how deep the
// page lies and how much the viewer can see. For a prepared statement, pgx's
// default, Postgres may settle after five runs on one plan made without any of
// it, and it does here: up to a full scan for every page.
func (s *Store) planned(args ...any) []any {
	cfg := s.db.Config().ConnConfig
	if cfg.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement {
		return args // no other mode prepares statements
	}
	mode := pgx.QueryExecModeCacheDescribe
	if cfg.DescriptionCacheCapacity == 0 {
		mode = pgx.QueryExecModeDescribeExec
	}
	return append([]any{mode}, args...)
}

// akaSubquery aggregates alternate titles from track_aliases, and from the
// tracks linked to it, into a single display string for a track list row.
// Kept as a package-level constant so the SQL stays in one place even though
// it's inlined into several queries.
const akaSubquery = `
	COALESCE(
		(SELECT STRING_AGG(DISTINCT v.title, ' • ')
		 FROM (SELECT al.title FROM track_aliases al WHERE al.track_id = t.id
		       UNION ALL
		       SELECT lt.title FROM tracks lt WHERE lt.linked_to = t.id AND lt.deleted_at IS NULL) v
		 WHERE v.title IS NOT NULL
		   AND v.title <> t.title),
		''
	)`

// trackSearch returns the ways a track `t` can match query, bound to the
// placeholder q: by its title, its album's, an artist in any role, the tags or
// path of a file deduplicated into it, or a track linked to it, whose own row
// is hidden. They are separate because each can then use its column's trigram
// index; one OR over them checks every track.
//
// The indexes look up three letters at a time. For a shorter query every track
// is checked either way, and should be checked once: then short is that OR,
// and else empty. It needs the track's album joined as `a`, which also keeps
// Postgres' cost estimate low. Above 100,000 it would spend longer compiling
// the query (JIT) than running it.
func trackSearch(query, q string) (hits []string, short string) {
	like := ` ILIKE '%' || ` + q + ` || '%'`
	aliased := []string{`title` + like, `artist_names` + like, `album_title` + like, `file_path` + like}
	const aliases = `SELECT track_id FROM track_aliases WHERE `
	aliasedAny := `(` + strings.Join(aliased, ` OR `) + `)`
	isShort := utf8.RuneCountInString(query) < 3
	alias := aliases + aliasedAny
	if !isShort {
		alias = aliases + strings.Join(aliased, ` UNION ALL `+aliases)
	}
	title, album := `t.title`+like, `EXISTS (SELECT 1 FROM albums sa WHERE sa.id = t.album_id AND sa.title`+like+`)`
	others := []string{
		`EXISTS (SELECT 1 FROM track_artists sta
			JOIN artists sar ON sar.id = sta.artist_id
			WHERE sta.track_id = t.id AND sar.name` + like + `)`,
		`EXISTS (SELECT 1 FROM (` + alias + `) al WHERE al.track_id = t.id)`,
		// Few tracks are linked, so OFFSET 0 has Postgres look up the aliases
		// of each. Else it may search all aliases a second time for them.
		`EXISTS (SELECT 1 FROM tracks lt
			WHERE lt.linked_to = t.id AND lt.linked_to IS NOT NULL AND lt.deleted_at IS NULL
			  AND (lt.title` + like + ` OR lt.file_path` + like + `
			    OR EXISTS (` + aliases + `track_id = lt.id AND ` + aliasedAny + ` OFFSET 0)))`,
	}
	if isShort {
		short = `(` + strings.Join(append([]string{title, `a.title` + like}, others...), ` OR `) + `)`
	}
	return append([]string{title, album}, others...), short
}

// trackSearchHits selects columns, t.id among them, of the visible tracks
// matching query, bound to the placeholder q, each track once. With order
// set, a trackOrder over the track's own columns, it leaves out matches that
// can't be in the first $2 + $3 by that order, so a common word doesn't read
// everything it matches.
func trackSearchHits(query, q, columns, order string) string {
	hits, short := trackSearch(query, q)
	if short != "" && order == "" {
		return `SELECT ` + columns + ` FROM tracks t LEFT JOIN albums a ON a.id = t.album_id
			WHERE ` + artistPageTrackP1 + ` AND ` + short
	}
	for i, match := range hits {
		top := ""
		if order != "" {
			top = `$2::bigint + $3::bigint`
			if i == 0 {
				// For a few rows Postgres walks the library in order until it
				// has them, taking matches to be spread evenly. Titles with a
				// word in common were often added together, long ago, and it
				// walks all the way. Asking for more has it walk only for
				// words common enough to turn up soon.
				top = `GREATEST(` + top + `, 500)`
			}
			top = ` ORDER BY ` + order + ` LIMIT ` + top
		}
		hits[i] = `(SELECT ` + columns + ` FROM tracks t WHERE ` + artistPageTrackP1 + ` AND ` + match + top + `)`
	}
	return strings.Join(hits, ` UNION `)
}

// scanTrackListItems drains rows whose projection matches the standard
// TrackListItem column order (id, title, album_id, album_title, track_no,
// duration_ms, artist, aka, owned, source, external_id, cover_url, timestamp)
// shared by the track list
// queries. It closes rows and always returns a non-nil slice on success.
func scanTrackListItems(rows pgx.Rows, capHint int) ([]TrackListItem, error) {
	defer rows.Close()
	out := make([]TrackListItem, 0, capHint)
	for rows.Next() {
		var it TrackListItem
		if err := rows.Scan(&it.ID, &it.Title, &it.AlbumID, &it.AlbumTitle,
			&it.TrackNo, &it.DurationMS, &it.Artist, &it.Aka, &it.Owned,
			&it.Source, &it.ExternalID, &it.CoverURL, &it.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// artistVisible is whether artist `ar` has a track visible to the viewer in $1.
const artistVisible = `EXISTS (
	SELECT 1 FROM track_artists ta
	JOIN tracks t ON t.id = ta.track_id
	WHERE ta.artist_id = ar.id AND ` + artistPageTrackP1 + `)`

// ListArtists returns artists with track/album counts, paginated + optional
// name search. Only artists with at least one visible track are included.
func (s *Store) ListArtists(ctx context.Context, viewerID uuid.UUID, limit, offset int, query string) ([]ArtistListItem, error) {
	limit, offset = clampListPage(limit, offset, 60)
	filter := ""
	args := []any{viewerID, limit, offset}
	if query != "" {
		filter = ` AND ar.name ILIKE '%' || $4 || '%'`
		args = append(args, query)
	}
	rows, err := s.db.Query(ctx, `
		WITH page AS MATERIALIZED (
			SELECT ar.id, ar.name FROM artists ar
			WHERE `+artistVisible+filter+`
			ORDER BY LOWER(ar.name) ASC, ar.id ASC
			LIMIT $2 OFFSET $3
		)
		SELECT page.id, page.name, c.track_count, c.album_count
		FROM page
		CROSS JOIN LATERAL (
			SELECT COUNT(DISTINCT t.id)::int AS track_count, COUNT(DISTINCT t.album_id)::int AS album_count
			FROM track_artists ta
			JOIN tracks t ON t.id = ta.track_id
			WHERE ta.artist_id = page.id AND `+artistPageTrackP1+`
		) c
		ORDER BY LOWER(page.name) ASC, page.id ASC`, s.planned(args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ArtistListItem, 0, limit)
	for rows.Next() {
		var a ArtistListItem
		if err := rows.Scan(&a.ID, &a.Name, &a.TrackCount, &a.AlbumCount); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountArtists matches ListArtists.
func (s *Store) CountArtists(ctx context.Context, viewerID uuid.UUID, query string) (int64, error) {
	var total int64
	if query != "" {
		err := s.db.QueryRow(ctx, `
			SELECT COUNT(*) FROM artists ar
			WHERE ar.name ILIKE '%' || $2 || '%' AND `+artistVisible, s.planned(viewerID, query)...).Scan(&total)
		return total, err
	}
	// Not COUNT(DISTINCT), which Postgres can't split between workers.
	err := s.db.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT DISTINCT ta.artist_id
			FROM track_artists ta
			JOIN tracks t ON t.id = ta.track_id
			WHERE `+artistPageTrackP1+`
		) a`, s.planned(viewerID)...).Scan(&total)
	return total, err
}

// GetArtist returns a single artist if they have at least one visible
// library track (see artistPageTrackP2; artistHasPage is the same test).
func (s *Store) GetArtist(ctx context.Context, artistID, viewerID uuid.UUID) (*ArtistListItem, error) {
	var a ArtistListItem
	err := s.db.QueryRow(ctx, `
		SELECT ar.id, ar.name,
		       COUNT(DISTINCT t.id)::int,
		       COUNT(DISTINCT t.album_id) FILTER (WHERE t.album_id IS NOT NULL)::int
		FROM artists ar
		INNER JOIN track_artists ta ON ta.artist_id = ar.id
		INNER JOIN tracks t ON t.id = ta.track_id AND `+artistPageTrackP2+`
		WHERE ar.id = $1
		GROUP BY ar.id`, artistID, viewerID).
		Scan(&a.ID, &a.Name, &a.TrackCount, &a.AlbumCount)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &a, nil
}

// Break exact ties by track ID so the full listing and its release preview
// agree on the first cover and on which tracks make the cutoff.
const artistTrackOrder = `(a.title IS NULL), a.title, COALESCE(t.disc_no, 0),
	COALESCE(t.track_no, 0), t.title, t.id`

// ListArtistTracks returns every visible track where the artist appears (any
// role), sorted by album then disc/track number.
func (s *Store) ListArtistTracks(ctx context.Context, artistID, viewerID uuid.UUID) ([]TrackListItem, error) {
	rows, err := s.db.Query(ctx, `
		SELECT
			t.id, t.title, t.album_id, COALESCE(a.title, ''),
			COALESCE(t.track_no, 0), t.duration_ms,
			COALESCE(STRING_AGG(ar2.name, ', ' ORDER BY ta2.position) FILTER (WHERE ta2.role = 'primary'), ''),
			`+akaSubquery+`,
			COALESCE(t.owner_id = $2, FALSE) AS owned,
			t.source, t.external_id, COALESCE(t.external_meta->>'cover_url', ''),
			t.created_at
		FROM tracks t
		INNER JOIN track_artists ta_filter
		    ON ta_filter.track_id = t.id AND ta_filter.artist_id = $1
		LEFT JOIN albums a ON a.id = t.album_id
		LEFT JOIN track_artists ta2 ON ta2.track_id = t.id
		LEFT JOIN artists ar2 ON ar2.id = ta2.artist_id
		WHERE `+artistPageTrackP2+`
		GROUP BY t.id, a.title
		ORDER BY `+artistTrackOrder+`
		LIMIT $3`,
		artistID, viewerID, maxUnpagedTrackRows)
	if err != nil {
		return nil, err
	}
	return scanTrackListItems(rows, 0)
}

type ArtistRelease struct {
	ID         uuid.UUID
	Title      string
	TrackCount int
	CoverURL   string
}

// ArtistReleasePreview mirrors libraryArtistReleases on ListArtistTracks.
// Count each credited track once, including noncontiguous appearances of the
// same album. Untitled albums still take up space in the original track limit.
func (s *Store) ArtistReleasePreview(ctx context.Context, artistID, viewerID uuid.UUID) ([]ArtistRelease, error) {
	const previewSize = 13 // twelve "More by" tiles plus the album to exclude
	rows, err := s.db.Query(ctx, `
		WITH page AS (
			SELECT t.id, t.album_id, a.title, row_number() OVER (ORDER BY `+artistTrackOrder+`) AS pos
			FROM tracks t
			LEFT JOIN albums a ON a.id = t.album_id
			WHERE `+artistPageTrackP2+`
			  AND EXISTS (SELECT 1 FROM track_artists ta WHERE ta.track_id = t.id AND ta.artist_id = $1)
			ORDER BY `+artistTrackOrder+`
			LIMIT $3
		), releases AS (
			SELECT min(pos) AS first_pos, count(*)::int AS track_count
			FROM page WHERE title <> ''
			GROUP BY album_id ORDER BY first_pos LIMIT $4
		)
		SELECT p.album_id, p.title, r.track_count, COALESCE(t.external_meta->>'cover_url', '')
		FROM releases r
		JOIN page p ON p.pos = r.first_pos
		JOIN tracks t ON t.id = p.id
		ORDER BY r.first_pos`, artistID, viewerID, maxUnpagedTrackRows, previewSize)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ArtistRelease])
}

// CountTracks returns the total number of tracks visible to ViewerID under
// the same filter rules as ListTracks. Paired with ListTracks so callers can
// paginate and still know the total.
func (s *Store) CountTracks(ctx context.Context, viewerID uuid.UUID, query string) (int64, error) {
	var total int64
	if query != "" {
		err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM (`+trackSearchHits(query, "$2", "t.id", "")+`) hits`, s.planned(viewerID, query)...).Scan(&total)
		return total, err
	}
	err := s.db.QueryRow(ctx, `
		SELECT COUNT(*) FROM tracks t
		WHERE `+artistPageTrackP1, viewerID).Scan(&total)
	return total, err
}

// ListTracks returns a paginated list of tracks visible to ViewerID, most
// recently added first. When Query is non-empty, filters by substring match
// against title, album title, any artist name, or the versions and linked
// tracks behind a track (see trackSearch).
func (s *Store) ListTracks(ctx context.Context, p ListTracksParams) ([]TrackListItem, error) {
	limit, offset := clampListPage(p.Limit, p.Offset, 100)
	order := trackOrder(p.Sort)
	args := []any{p.ViewerID, limit, offset}
	if p.Query != "" {
		args = s.planned(append(args, p.Query)...)
	}
	fields := `
			t.id, t.title, t.album_id, COALESCE(a.title, ''),
			COALESCE(t.track_no, 0), t.duration_ms,
			COALESCE(STRING_AGG(ar.name, ', ' ORDER BY ta.position) FILTER (WHERE ta.role = 'primary'), ''),
			` + akaSubquery + `,
			COALESCE(t.owner_id = $1, FALSE) AS owned,
			t.source, t.external_id, COALESCE(t.external_meta->>'cover_url', ''),
			t.created_at`
	const joins = `
		LEFT JOIN albums a ON a.id = t.album_id
		LEFT JOIN track_artists ta ON ta.track_id = t.id
		LEFT JOIN artists ar ON ar.id = ta.artist_id`
	var sql string
	if p.Sort == "artist" {
		filter := artistPageTrackP1
		if p.Query != "" {
			filter = `t.id IN (` + trackSearchHits(p.Query, "$4", "t.id", "") + `)`
			// This checks every track, so not twice: first for the IN, then here.
			if _, short := trackSearch(p.Query, "$4"); short != "" {
				filter = artistPageTrackP1 + ` AND ` + short
			}
		}
		sql = `
		SELECT ` + fields + `
		FROM tracks t` + joins + `
		WHERE ` + filter + `
		GROUP BY t.id, a.title
		ORDER BY ` + order + `
		LIMIT $2 OFFSET $3`
	} else {
		// These sorts use track/album columns, so select the page before
		// joining and aggregating artists. Artist sorting still needs the
		// aggregate over the complete visible result set.
		const columns = `t.id, t.title, t.created_at, t.duration_ms, t.album_id, t.disc_no, t.track_no`
		matches := `SELECT ` + columns + ` FROM tracks t WHERE ` + artistPageTrackP1
		if p.Query != "" {
			// The first matches by an order are only worth picking while they
			// are few. And for the album order, the title is the album's.
			ownOrder := order
			if p.Sort == "album" || offset > 10000 {
				ownOrder = ""
			}
			matches = trackSearchHits(p.Query, "$4", columns, ownOrder)
		}
		sql = `
		WITH page AS MATERIALIZED (
			SELECT t.id
			FROM (` + matches + `) t
			LEFT JOIN albums a ON a.id = t.album_id
			ORDER BY ` + order + `
			LIMIT $2 OFFSET $3
		)
		SELECT ` + fields + `
		FROM page
		JOIN tracks t ON t.id = page.id` + joins + `
		GROUP BY t.id, a.title
		ORDER BY ` + order
	}
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return scanTrackListItems(rows, limit)
}

// SetFavorite toggles the favorite flag on a user_track_stats row, upserting
// the row if it doesn't exist yet.
func (s *Store) SetFavorite(ctx context.Context, userID, trackID uuid.UUID, fav bool) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO user_track_stats (user_id, track_id, favorited, favorited_at)
		VALUES ($1, $2, $3, CASE WHEN $3 THEN NOW() ELSE NULL END)
		ON CONFLICT (user_id, track_id) DO UPDATE
		SET favorited = $3,
		    favorited_at = CASE WHEN $3 THEN NOW() ELSE NULL END`,
		userID, trackID, fav)
	return err
}

// ClearFavorite unfavorites trackID for userID if a stats row exists. Unlike
// SetFavorite(false) it never inserts, so it is safe on a track id the caller
// can't see: it touches only the caller's existing row and behaves the same
// for any id, including one that doesn't exist.
func (s *Store) ClearFavorite(ctx context.Context, userID, trackID uuid.UUID) error {
	_, err := s.db.Exec(ctx, `
		UPDATE user_track_stats
		SET favorited = FALSE, favorited_at = NULL
		WHERE user_id = $1 AND track_id = $2 AND favorited`,
		userID, trackID)
	return err
}

// Rank by track instead of list position so a single toggle displaces at
// most one cover. Keeping the twelve best ranks takes constant space.
type shelfEntry struct {
	id   uuid.UUID
	rank [32]byte
}

func addToShelf(shelf []shelfEntry, seed [32]byte, id uuid.UUID) []shelfEntry {
	var input [sha256.Size + len(id)]byte
	copy(input[:], seed[:])
	copy(input[sha256.Size:], id[:])
	rank := sha256.Sum256(input[:])
	index := len(shelf)
	for index > 0 && bytes.Compare(shelf[index-1].rank[:], rank[:]) > 0 {
		index--
	}
	if index >= 12 {
		return shelf
	}
	if len(shelf) < 12 {
		shelf = append(shelf, shelfEntry{})
	}
	copy(shelf[index+1:], shelf[index:])
	shelf[index] = shelfEntry{id, rank}
	return shelf
}

// FavoriteSummary reads membership and the twelve full tracks from one
// snapshot, so a concurrent edit cannot change the shelf between reads.
func (s *Store) FavoriteSummary(ctx context.Context, userID uuid.UUID, seed string) ([]string, []TrackListItem, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `
		SELECT t.id, t.source, t.external_id
		FROM user_track_stats uts
		JOIN tracks t ON t.id = uts.track_id AND t.deleted_at IS NULL
		WHERE uts.user_id = $1 AND uts.favorited AND `+trackVisibleP1+`
		ORDER BY uts.favorited_at DESC NULLS LAST, t.id`, userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ids := make([]string, 0)
	shelf := make([]shelfEntry, 0, 12)
	salt := sha256.Sum256([]byte(seed))
	var id uuid.UUID
	var source, external string
	dest := []any{&id, &source, &external}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		ids = append(ids, trackref.Canonical(source, id, external))
		shelf = addToShelf(shelf, salt, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		return ids, []TrackListItem{}, tx.Commit(ctx)
	}
	sample := make([]uuid.UUID, len(shelf))
	for i, entry := range shelf {
		sample[i] = entry.id
	}
	tracks, err := favoriteTracks(ctx, tx, userID, len(sample), 0, sample)
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(tracks, func(a, b TrackListItem) int { return slices.Index(sample, a.ID) - slices.Index(sample, b.ID) })
	return ids, tracks, tx.Commit(ctx)
}

// ListFavorites returns the user's favorited tracks that are still visible
// to them (global or their own personal), most-recently-favorited first.
func (s *Store) ListFavorites(ctx context.Context, userID uuid.UUID, limit, offset int) ([]TrackListItem, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	return favoriteTracks(ctx, s.db, userID, limit, max(offset, 0), nil)
}

// favoritesVersion condenses everything ListFavorites reads for $1 into one
// row, for a fraction of the cost of reading it: any change to the list, its
// order or a value it shows gives another version. The parts are sums, which
// need no sorting, so each hash holds the track it's about. A column added to
// listStatsTracks belongs here too (TestListRevalidation).
const favoritesVersion = `
	WITH page AS MATERIALIZED (
		SELECT t.id, t.album_id, hashtextextended(ROW(
			t.id, uts.favorited_at, t.title, t.album_id, t.track_no, t.duration_ms,
			t.owner_id, t.source, t.external_id, t.external_meta->>'cover_url')::text, 0) AS hash
		FROM user_track_stats uts
		JOIN tracks t ON t.id = uts.track_id
		WHERE uts.user_id = $1 AND uts.favorited
		  AND t.deleted_at IS NULL AND ` + trackVisibleP1 + `
	)
	SELECT (SELECT COUNT(*) FROM page), ROW(
		(SELECT COUNT(*) FROM page),
		(SELECT SUM(hash) FROM page),
		(SELECT SUM(hashtextextended(ROW(p.id, a.title)::text, 0))
		 FROM page p JOIN albums a ON a.id = p.album_id),
		(SELECT SUM(hashtextextended(ROW(p.id, ta.position, ar.name)::text, 0))
		 FROM page p JOIN track_artists ta ON ta.track_id = p.id AND ta.role = 'primary'
		 JOIN artists ar ON ar.id = ta.artist_id),
		(SELECT SUM(hashtextextended(ROW(p.id, al.title)::text, 0))
		 FROM page p JOIN track_aliases al ON al.track_id = p.id),
		(SELECT SUM(hashtextextended(ROW(p.id, lt.title)::text, 0))
		 FROM page p JOIN tracks lt ON lt.linked_to = p.id AND lt.deleted_at IS NULL)
	)::text`

// AllFavorites is ListFavorites without pages. It first asks known about the
// list's version, and returns a nil list if the caller has that one already.
// Both are read from one snapshot, so a version never names another's list.
func (s *Store) AllFavorites(ctx context.Context, userID uuid.UUID, known func(version string) bool) ([]TrackListItem, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// A long list is costly enough for Postgres to compile the queries, which
	// takes longer than running them.
	if _, err := tx.Exec(ctx, `SET LOCAL jit = off`); err != nil {
		return nil, err
	}
	var count int
	var version string
	if err := tx.QueryRow(ctx, favoritesVersion, userID).Scan(&count, &version); err != nil {
		return nil, err
	}
	if known(version) {
		return nil, tx.Commit(ctx)
	}
	tracks, err := favoriteTracks(ctx, tx, userID, count, 0, nil)
	if err != nil {
		return nil, err
	}
	return tracks, tx.Commit(ctx)
}

type statsQueryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func favoriteTracks(ctx context.Context, q statsQueryer, userID uuid.UUID, limit, offset int, sample []uuid.UUID) ([]TrackListItem, error) {
	filter := ""
	var extra []any
	if sample != nil {
		filter = " AND uts.track_id = ANY($4::uuid[])"
		extra = append(extra, sample)
	}
	return listStatsTracks(ctx, q, userID, limit, offset, `
		SELECT uts.track_id, uts.favorited_at AS at, uts.favorited
		FROM user_track_stats uts
		JOIN tracks t ON t.id = uts.track_id
		WHERE uts.user_id = $1 AND uts.favorited
		  AND t.deleted_at IS NULL AND `+trackVisibleP1+filter+`
		ORDER BY uts.favorited_at DESC NULLS LAST, uts.track_id
		LIMIT $2 OFFSET $3`, extra...)
}

// ListRecent reads favorite state alongside the last play timestamp.
func (s *Store) ListRecent(ctx context.Context, userID uuid.UUID, limit int) ([]TrackListItem, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	return listStatsTracks(ctx, s.db, userID, limit, 0, `
		SELECT uts.track_id, uts.last_played_at AS at, uts.favorited
		FROM user_track_stats uts
		JOIN tracks t ON t.id = uts.track_id
		WHERE uts.user_id = $1 AND uts.last_played_at IS NOT NULL
		  AND t.deleted_at IS NULL AND `+trackVisibleP1+`
		ORDER BY uts.last_played_at DESC, uts.track_id
		LIMIT $2 OFFSET $3`)
}

// Select the visible page before joining artists and aliases. The track ID
// breaks ties, including legacy favorites without a timestamp.
func listStatsTracks(ctx context.Context, q statsQueryer, userID uuid.UUID, limit, offset int, pageSQL string, extra ...any) ([]TrackListItem, error) {
	args := append([]any{userID, limit, offset}, extra...)
	rows, err := q.Query(ctx, `
		WITH page AS MATERIALIZED (`+pageSQL+`)
		SELECT
			t.id, t.title, t.album_id, COALESCE(a.title, ''),
			COALESCE(t.track_no, 0), t.duration_ms,
			COALESCE(STRING_AGG(ar.name, ', ' ORDER BY ta.position) FILTER (WHERE ta.role = 'primary'), ''),
			`+akaSubquery+`,
			COALESCE(t.owner_id = $1, FALSE) AS owned,
			t.source, t.external_id, COALESCE(t.external_meta->>'cover_url', ''),
			p.at, p.favorited
		FROM page p
		JOIN tracks t ON t.id = p.track_id
		LEFT JOIN albums a ON a.id = t.album_id
		LEFT JOIN track_artists ta ON ta.track_id = t.id
		LEFT JOIN artists ar ON ar.id = ta.artist_id
		GROUP BY t.id, a.title, p.at, p.favorited
		ORDER BY p.at DESC NULLS LAST, t.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TrackListItem, 0, limit)
	for rows.Next() {
		var it TrackListItem
		var at *time.Time
		if err := rows.Scan(&it.ID, &it.Title, &it.AlbumID, &it.AlbumTitle,
			&it.TrackNo, &it.DurationMS, &it.Artist, &it.Aka, &it.Owned,
			&it.Source, &it.ExternalID, &it.CoverURL, &at, &it.Favorited); err != nil {
			return nil, err
		}
		if at != nil {
			it.CreatedAt = *at
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// FavoriteIDs returns the user's favorites among the supplied track IDs.
// Callers supply only tracks visible in their response. Empty input skips the DB.
func (s *Store) FavoriteIDs(ctx context.Context, userID uuid.UUID, trackIDs []uuid.UUID) (map[uuid.UUID]struct{}, error) {
	if len(trackIDs) == 0 {
		return map[uuid.UUID]struct{}{}, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT track_id FROM user_track_stats
		WHERE user_id = $1 AND favorited = TRUE
		  AND track_id = ANY($2::uuid[])`, userID, trackIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]struct{}{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// RecordPlay bumps the user's play count for a track and appends a play_history
// row. Caller is expected to gate this on a meaningful playback threshold
// (e.g. 30s or 50% of track duration).
func (s *Store) RecordPlay(ctx context.Context, userID, trackID uuid.UUID, completion float32) error {
	// Feeding the upsert's result to the insert keeps the stats-before-
	// history lock order and rolls back both writes on either failure.
	_, err := s.db.Exec(ctx, `
		WITH played AS (
			INSERT INTO user_track_stats (user_id, track_id, play_count, last_played_at)
			VALUES ($1, $2, 1, NOW())
			ON CONFLICT (user_id, track_id) DO UPDATE
			SET play_count = user_track_stats.play_count + 1,
			    last_played_at = GREATEST(user_track_stats.last_played_at, EXCLUDED.last_played_at)
			RETURNING user_id, track_id
		)
		INSERT INTO play_history (user_id, track_id, completion)
		SELECT user_id, track_id, $3 FROM played`, userID, trackID, completion)
	return err
}

// Only fixed SQL fragments reach ORDER BY; request text is never interpolated.
func ValidTrackSort(sort string) bool {
	switch sort {
	case "", "recent", "title", "artist", "album", "duration":
		return true
	}
	return false
}
func trackOrder(sort string) string {
	switch sort {
	case "title":
		return "LOWER(t.title) ASC, t.id ASC"
	case "artist":
		return "LOWER(COALESCE(STRING_AGG(ar.name, ', ' ORDER BY ta.position) FILTER (WHERE ta.role = 'primary'), '')) ASC, LOWER(t.title) ASC, t.id ASC"
	case "album":
		return "LOWER(COALESCE(a.title, '')) ASC, t.disc_no ASC NULLS LAST, t.track_no ASC NULLS LAST, t.id ASC"
	case "duration":
		return "t.duration_ms ASC, t.id ASC"
	default:
		return "t.created_at DESC, t.id ASC"
	}
}

// TrackTags is the library's metadata for a local track, as written into a
// downloaded copy of its file.
type TrackTags struct {
	Title       string
	Performers  []string // primary first, then featured; composers aren't
	Album       string
	AlbumArtist string
	Year        int // the track's, else its album's release year
	TrackNo     int
	DiscNo      int
	Genre       string
	Composer    string
	Comment     string
	ISRC        string
	// CoverPath is the storage key of the album cover viewer sees: shared
	// art first, else their own personal-upload cover.
	CoverPath string
}

// TrackTags loads a track's TrackTags for viewer, applying the same access
// checks as GetTrack. Returns ErrNotFound if missing, soft-deleted, or not
// visible to viewer.
func (s *Store) TrackTags(ctx context.Context, id, viewerID uuid.UUID) (*TrackTags, error) {
	tt := &TrackTags{}
	var cover *string
	err := s.db.QueryRow(ctx, `
		SELECT t.title,
		       ARRAY(SELECT ar.name FROM track_artists ta JOIN artists ar ON ar.id = ta.artist_id
		             WHERE ta.track_id = t.id AND ta.role <> 'composer'
		             ORDER BY ta.position, ar.name),
		       COALESCE(a.title, ''), COALESCE(aa.name, ''),
		       COALESCE(NULLIF(t.year, 0), NULLIF(a.release_year, 0), 0),
		       COALESCE(t.track_no, 0), COALESCE(t.disc_no, 0),
		       COALESCE(t.genre, ''), COALESCE(t.composer, ''), COALESCE(t.comments, ''),
		       COALESCE(t.isrc, ''),
		       `+albumCoverFor("$2")+`
		FROM tracks t
		LEFT JOIN albums a ON a.id = t.album_id
		LEFT JOIN artists aa ON aa.id = a.album_artist_id
		WHERE t.id = $1 AND t.deleted_at IS NULL AND `+trackVisibleP2, id, viewerID).
		Scan(&tt.Title, &tt.Performers, &tt.Album, &tt.AlbumArtist, &tt.Year, &tt.TrackNo, &tt.DiscNo,
			&tt.Genre, &tt.Composer, &tt.Comment, &tt.ISRC, &cover)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if cover != nil {
		tt.CoverPath = *cover
	}
	return tt, nil
}
