package library

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ReplayBucket is the granularity of the listening-activity time series.
type ReplayBucket string

const (
	BucketDay   ReplayBucket = "day"
	BucketWeek  ReplayBucket = "week"
	BucketMonth ReplayBucket = "month"
)

func (b ReplayBucket) valid() bool {
	switch b {
	case BucketDay, BucketWeek, BucketMonth:
		return true
	}
	return false
}

type ReplayHeadlineArtist struct {
	ID    uuid.UUID
	Name  string
	Plays int
}

type ReplaySummary struct {
	TotalPlays     int
	TotalMs        int64
	UniqueTracks   int
	UniqueArtists  int
	HeadlineArtist *ReplayHeadlineArtist
}

type ReplayTrack struct {
	TrackListItem
	Plays int
	// PrimaryArtists are the artists that Artist names, in the same order,
	// with their ids: a name alone can't say which artist it is.
	PrimaryArtists []ReplayTrackArtist
}

// ReplayTrackArtist is one of a top track's primary artists. HasPage is the
// artist-page test GetArtist uses (artistHasPage).
type ReplayTrackArtist struct {
	ID      uuid.UUID
	Name    string
	HasPage bool
}

type ReplayArtist struct {
	ID    uuid.UUID
	Name  string
	Plays int
	// HasPage says whether the artist has an artist page for the viewer:
	// plays count every track, but an artist known only from TIDAL plays
	// (hidden copies, library_visible = FALSE) has none. The same test as
	// GetArtist (artistHasPage), so the two can't disagree.
	HasPage bool
}

type ReplayAlbum struct {
	ID            uuid.UUID
	Title         string
	Artist        string
	Source        string
	SourceAlbumID string
	Plays         int
}

type ReplayGenreSlice struct {
	Genre string
	Plays int
}

type ReplayActivityBucket struct {
	BucketStart time.Time
	Plays       int
}

type ReplayData struct {
	Summary        ReplaySummary
	TopTracks      []ReplayTrack
	TopArtists     []ReplayArtist
	TopAlbums      []ReplayAlbum
	TopGenres      []ReplayGenreSlice
	Activity       []ReplayActivityBucket
	Bucket         ReplayBucket
	AvailableYears []int
}

// ReplayStatsParams scopes the aggregation. From/To are inclusive-exclusive;
// nil means unbounded on that side. Bucket selects the granularity for the
// activity time series; if empty, ReplayStats picks based on window length.
type ReplayStatsParams struct {
	ViewerID uuid.UUID
	From     *time.Time
	To       *time.Time
	Bucket   ReplayBucket
}

// ReplayTrackStats loads the totals and ranked tracks shared by the Replay
// page and its share card. Rendering a card needs no other breakdowns.
func (s *Store) ReplayTrackStats(ctx context.Context, p ReplayStatsParams) (*ReplayData, error) {
	if p.ViewerID == uuid.Nil {
		return nil, errors.New("ReplayStats: ViewerID required")
	}
	data := &ReplayData{}
	var top []replayTopTrack
	if err := s.db.QueryRow(ctx, replayPlays+`
		SELECT `+replayTotals+`
		FROM played`,
		p.ViewerID, p.From, p.To,
	).Scan(&data.Summary.TotalPlays, &data.Summary.UniqueTracks, &data.Summary.TotalMs, &top); err != nil {
		return nil, fmt.Errorf("totals: %w", err)
	}
	if err := s.replayTopTracks(ctx, p.ViewerID, top, data); err != nil {
		return nil, fmt.Errorf("top tracks: %w", err)
	}
	return data, nil
}

// ReplayStats produces the full Replay payload for a user and time window.
func (s *Store) ReplayStats(ctx context.Context, p ReplayStatsParams) (*ReplayData, error) {
	if p.ViewerID == uuid.Nil {
		return nil, errors.New("ReplayStats: ViewerID required")
	}
	data := &ReplayData{Bucket: p.Bucket}
	if !data.Bucket.valid() {
		data.Bucket = chooseBucket(p.From, p.To)
	}
	top, err := s.replayBreakdowns(ctx, p, data)
	if err != nil {
		return nil, fmt.Errorf("breakdowns: %w", err)
	}
	if len(data.TopArtists) > 0 {
		first := data.TopArtists[0]
		data.Summary.HeadlineArtist = &ReplayHeadlineArtist{ID: first.ID, Name: first.Name, Plays: first.Plays}
	}
	if err := s.replayTopTracks(ctx, p.ViewerID, top, data); err != nil {
		return nil, fmt.Errorf("top tracks: %w", err)
	}
	// The year picker spans all history, even for an empty window.
	if err := s.replayAvailableYears(ctx, p.ViewerID, data); err != nil {
		return nil, fmt.Errorf("years: %w", err)
	}
	return data, nil
}

// chooseBucket picks a sensible bucket for a time window. Falls back to month
// for unbounded (= all-time) queries.
func chooseBucket(from, to *time.Time) ReplayBucket {
	if from == nil || to == nil {
		return BucketMonth
	}
	d := to.Sub(*from)
	switch {
	case d <= 31*24*time.Hour:
		return BucketDay
	case d <= 183*24*time.Hour:
		return BucketWeek
	default:
		return BucketMonth
	}
}

// replayWindow selects the viewer's plays between $2 and $3. The bounds sit in
// scalar subqueries so that every plan, custom or generic, uses them as an
// index range and none is priced on the length of the window: an all-time plan
// would otherwise cost enough to be JIT-compiled.
const replayWindow = `ph.user_id = $1
			  AND ph.played_at >= (SELECT COALESCE($2::timestamptz, '-infinity'))
			  AND ph.played_at <  (SELECT COALESCE($3::timestamptz, 'infinity'))`

// replayPlays starts the queries of the page and the card: the window's plays
// counted once per track, so each breakdown adds up tracks instead of reading
// the history again. The lateral lookup (OFFSET 0 keeps it one) costs one
// primary key probe per played track, where a join may scan the whole library.
// Plays of deleted tracks and of other users' uploads stay out of played, and
// are listed in unseen.
const replayPlays = `
		WITH counted AS MATERIALIZED (
			SELECT c.track_id, c.plays, c.listened, t.*
			FROM (
				SELECT ph.track_id, COUNT(*)::int AS plays,
				       SUM(COALESCE(ph.completion, 1.0)::numeric) AS listened
				FROM play_history ph
				WHERE ` + replayWindow + `
				GROUP BY ph.track_id
			) c
			LEFT JOIN LATERAL (
				SELECT t.id, t.album_id, t.genre, t.duration_ms, t.source = 'tidal' AS tidal,
				       CASE WHEN t.source = 'tidal' THEN NULLIF(t.external_meta->>'album_id', '') END AS source_album_id
				FROM tracks t
				WHERE t.id = c.track_id AND t.deleted_at IS NULL
				  AND ` + trackVisibleP1 + `
				OFFSET 0
			) t ON TRUE
		), played AS (
			SELECT * FROM counted WHERE id IS NOT NULL
		), unseen AS (
			SELECT track_id FROM counted WHERE id IS NULL
		)`

// replayTotals are the summary columns and the ranked tracks (scanned as
// []replayTopTrack), selected from played.
const replayTotals = `
			COALESCE(SUM(plays), 0)::int,
			COUNT(*)::int,
			COALESCE(SUM(duration_ms::bigint * listened)::bigint, 0),
			(SELECT JSON_AGG(top_track) FROM (
				SELECT track_id AS "ID", plays AS "Plays"
				FROM played
				ORDER BY plays DESC, track_id ASC
				LIMIT 25
			) top_track)`

type replayTopTrack struct {
	ID    uuid.UUID
	Plays int32
}

// replayBreakdowns fills in everything that is counted from the window's
// plays, and returns the ranked tracks for replayTopTracks to look up. Each
// list is one JSON array whose keys are the field names of its Go type. Ties
// end on an id, so equal plays and names always come in the same order.
func (s *Store) replayBreakdowns(ctx context.Context, p ReplayStatsParams, out *ReplayData) ([]replayTopTrack, error) {
	var top []replayTopTrack
	err := s.db.QueryRow(ctx, replayPlays+`, by_artist AS MATERIALIZED (
			SELECT ta.artist_id, SUM(p.plays)::int AS plays
			FROM played p
			CROSS JOIN LATERAL (
				SELECT ta.artist_id FROM track_artists ta
				WHERE ta.track_id = p.track_id AND ta.role = 'primary'
				OFFSET 0
			) ta
			GROUP BY ta.artist_id
		)
		SELECT `+replayTotals+`,
			(SELECT COUNT(*)::int FROM by_artist),
			(SELECT JSON_AGG(top_artist) FROM (
				SELECT top.*, `+artistHasPage(`top."ID"`, artistPageTrackP1)+` AS "HasPage"
				FROM (
					SELECT ar.id AS "ID", ar.name AS "Name", b.plays AS "Plays"
					FROM by_artist b
					JOIN artists ar ON ar.id = b.artist_id
					ORDER BY b.plays DESC, ar.name ASC, ar.id ASC
					LIMIT 12
				) top
			) top_artist),
			(SELECT JSON_AGG(top_album) FROM (
				SELECT al.id AS "ID", al.title AS "Title", COALESCE(aa.name, '') AS "Artist",
				       CASE WHEN b.tidal THEN 'tidal' ELSE 'local' END AS "Source",
				       CASE WHEN b.tidal THEN COALESCE(b.source_album_id, '') ELSE '' END AS "SourceAlbumID",
				       b.plays AS "Plays"
				FROM (
					SELECT album_id, SUM(plays)::int AS plays, BOOL_AND(tidal) AS tidal,
					       MAX(source_album_id) AS source_album_id
					FROM played
					GROUP BY album_id
				) b
				JOIN albums al ON al.id = b.album_id
				LEFT JOIN artists aa ON aa.id = al.album_artist_id
				ORDER BY b.plays DESC, al.title ASC, al.id ASC
				LIMIT 12
			) top_album),
			(SELECT JSON_AGG(top_genre) FROM (
				SELECT genre AS "Genre", SUM(plays)::int AS "Plays"
				FROM played
				WHERE genre <> ''
				GROUP BY genre
				ORDER BY "Plays" DESC, genre ASC
				LIMIT 8
			) top_genre),
			(SELECT JSON_AGG(bucket) FROM (
				SELECT date_trunc($4, ph.played_at) AS "BucketStart", COUNT(*)::int AS "Plays"
				FROM play_history ph
				WHERE `+replayWindow+`
				  AND ph.track_id NOT IN (SELECT track_id FROM unseen)
				GROUP BY 1
				ORDER BY 1 ASC
				LIMIT $5
			) bucket)
		FROM played`,
		p.ViewerID, p.From, p.To, string(out.Bucket), maxReplayBuckets,
	).Scan(&out.Summary.TotalPlays, &out.Summary.UniqueTracks, &out.Summary.TotalMs, &top,
		&out.Summary.UniqueArtists, &out.TopArtists, &out.TopAlbums, &out.TopGenres, &out.Activity)
	return top, err
}

// replayTopTracks loads the list rows of the ranked tracks.
func (s *Store) replayTopTracks(ctx context.Context, viewerID uuid.UUID, top []replayTopTrack, out *ReplayData) error {
	if len(top) == 0 {
		return nil
	}
	ids, plays := make([]uuid.UUID, len(top)), make([]int32, len(top))
	for i, t := range top {
		ids[i], plays[i] = t.ID, t.Plays
	}
	rows, err := s.db.Query(ctx, `
		SELECT
			t.id, t.title, t.album_id, COALESCE(a.title, ''),
			COALESCE(t.track_no, 0), t.duration_ms,
			COALESCE(STRING_AGG(ar.name, ', ' ORDER BY ta.position, ar.id) FILTER (WHERE ta.role = 'primary'), ''),
			`+akaSubquery+`,
			COALESCE(t.owner_id = $1, FALSE) AS owned,
			t.source,
			t.external_id,
			COALESCE(t.external_meta->>'cover_url', ''),
			t.created_at,
			c.plays,
			-- Each artist goes as one object of id, name and page flag, so
			-- the three stay paired when legacy rows tie on position. The keys
			-- are the field names of ReplayTrackArtist. The order matches the
			-- names above; ar.id is unique among the primary artists of a track.
			COALESCE(JSON_AGG(JSON_BUILD_OBJECT(
				'ID', ar.id,
				'Name', ar.name,
				'HasPage', `+artistHasPage("ar.id", artistPageTrackP1)+`
			) ORDER BY ta.position, ar.id) FILTER (WHERE ta.role = 'primary'), '[]')
		FROM unnest($2::uuid[], $3::int[]) AS c(track_id, plays)
		JOIN tracks t ON t.id = c.track_id
		LEFT JOIN albums a ON a.id = t.album_id
		LEFT JOIN track_artists ta ON ta.track_id = t.id
		LEFT JOIN artists ar ON ar.id = ta.artist_id
		GROUP BY t.id, a.title, c.plays
		ORDER BY c.plays DESC, t.title ASC, t.id ASC`,
		viewerID, ids, plays)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var it ReplayTrack
		if err := rows.Scan(&it.ID, &it.Title, &it.AlbumID, &it.AlbumTitle,
			&it.TrackNo, &it.DurationMS, &it.Artist, &it.Aka, &it.Owned,
			&it.Source, &it.ExternalID, &it.CoverURL, &it.CreatedAt, &it.Plays,
			&it.PrimaryArtists); err != nil {
			return err
		}
		out.TopTracks = append(out.TopTracks, it)
	}
	return rows.Err()
}

// replayAvailableYears steps from the newest play of one year to the newest
// play before it: one index probe per year instead of a read of every play.
func (s *Store) replayAvailableYears(ctx context.Context, viewerID uuid.UUID, out *ReplayData) error {
	rows, err := s.db.Query(ctx, `
		WITH RECURSIVE newest(at) AS (
			SELECT (
				SELECT ph.played_at FROM play_history ph
				WHERE ph.user_id = $1
				ORDER BY ph.played_at DESC
				LIMIT 1
			)
			UNION ALL
			SELECT (
				SELECT ph.played_at FROM play_history ph
				WHERE ph.user_id = $1 AND ph.played_at < date_trunc('year', newest.at)
				ORDER BY ph.played_at DESC
				LIMIT 1
			)
			FROM newest
			WHERE newest.at IS NOT NULL
		)
		SELECT EXTRACT(YEAR FROM at)::int AS y
		FROM newest
		WHERE at IS NOT NULL
		ORDER BY y DESC
		LIMIT $2`, viewerID, maxReplayYearBuckets)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var y int
		if err := rows.Scan(&y); err != nil {
			return err
		}
		out.AvailableYears = append(out.AvailableYears, y)
	}
	return rows.Err()
}

// ReplayTopTrackIDs returns just the top-N track IDs for the window, used by
// the "Generate playlist" endpoint. Ordered the same way as ReplayStats top
// tracks (plays DESC, then track id ASC for stability).
func (s *Store) ReplayTopTrackIDs(ctx context.Context, p ReplayStatsParams, limit int) ([]uuid.UUID, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.db.Query(ctx, `
		SELECT ph.track_id
		FROM play_history ph
		JOIN tracks t ON t.id = ph.track_id AND t.deleted_at IS NULL
		    AND `+trackVisibleP1+`
		WHERE ph.user_id = $1
		  AND ($2::timestamptz IS NULL OR ph.played_at >= $2)
		  AND ($3::timestamptz IS NULL OR ph.played_at <  $3)
		GROUP BY ph.track_id
		ORDER BY COUNT(*) DESC, ph.track_id ASC
		LIMIT $4`,
		p.ViewerID, p.From, p.To, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]uuid.UUID, 0, limit)
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
