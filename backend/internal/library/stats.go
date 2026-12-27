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
	if err := s.db.QueryRow(ctx, replayPlays("t.duration_ms")+`
		SELECT `+replayTotals+`
		FROM played`,
		p.ViewerID, p.From, p.To,
	).Scan(&data.Summary.TotalPlays, &data.Summary.UniqueTracks, &data.Summary.TotalMs, &data.TopTracks); err != nil {
		return nil, fmt.Errorf("totals: %w", err)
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
	if err := s.replayBreakdowns(ctx, p, data); err != nil {
		return nil, fmt.Errorf("breakdowns: %w", err)
	}
	if len(data.TopArtists) > 0 {
		first := data.TopArtists[0]
		data.Summary.HeadlineArtist = &ReplayHeadlineArtist{ID: first.ID, Name: first.Name, Plays: first.Plays}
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

const replayTrack = "t.deleted_at IS NULL AND " + trackVisibleP1

// replayPlays starts the queries of the page and the card: the window's plays
// counted once per track, so each breakdown adds up tracks instead of reading
// the history again. Plays of deleted tracks and of other users' uploads stay
// out of played, and are listed in unseen.
//
// How much of a track was heard counts to six digits, which from a tenth up are
// whole millionths. Adding those as integers takes a fraction of the time of a
// numeric sum per track. The few shorter plays are added up exactly in rest.
func replayPlays(columns string) string {
	return `
		WITH counted AS MATERIALIZED (
			SELECT ph.track_id, COUNT(*)::int AS plays,
			       SUM(CASE WHEN heard BETWEEN 0.1 AND 1 THEN (heard::float8 * 1000000)::int ELSE 0 END) AS millionths,
			       SUM(heard::numeric) FILTER (WHERE heard <> 0 AND heard NOT BETWEEN 0.1 AND 1) AS rest
			FROM play_history ph CROSS JOIN LATERAL (SELECT COALESCE(ph.completion, 1.0) AS heard) c
			WHERE ` + replayWindow + `
			GROUP BY ph.track_id
		), diverse AS MATERIALIZED (
			SELECT COUNT(*) > (SELECT reltuples / 8 FROM pg_class WHERE oid = 'tracks'::regclass) AS yes
			FROM counted
		), found AS MATERIALIZED (
			` + replayJoin("counted", "t.id, "+columns, "tracks t", "t.id", replayTrack) + `
		), played AS NOT MATERIALIZED (
			SELECT * FROM found WHERE id IS NOT NULL
		), unseen AS (
			SELECT track_id FROM found WHERE id IS NULL
		)`
}

// replayJoin looks up the rows of a table for each track in from. One index
// probe per track is fast for a few of them. A listener who played a good part
// of the library is better off with one pass over the table. Postgres can't
// tell which it will be, since it plans before the plays are counted, so both
// are in the query and only one runs. OFFSET 0 keeps each the way it is written.
func replayJoin(from, columns, table, trackID, where string) string {
	return `SELECT f.*, r.* FROM ` + from + ` f
			LEFT JOIN LATERAL (
				SELECT ` + columns + ` FROM ` + table + ` WHERE ` + trackID + ` = f.track_id AND ` + where + ` OFFSET 0
			) r ON TRUE
			WHERE NOT (SELECT yes FROM diverse)
			UNION ALL
			SELECT f.*, r.* FROM ` + from + ` f
			LEFT JOIN (
				SELECT ` + columns + ` FROM ` + table + ` WHERE ` + where + ` OFFSET 0
			) r ON r.id = f.track_id
			WHERE (SELECT yes FROM diverse)`
}

// replayTotals are the summary columns and the top tracks, selected from
// played. A list is one JSON array whose keys are the field names of its Go
// type. Loading it here, not in a query of its own, keeps it in step with the
// totals when a track is deleted and hands its plays to a linked copy.
var replayTotals = `
			COALESCE(SUM(plays), 0)::int,
			COUNT(*)::int,
			(COALESCE(SUM(duration_ms * millionths) * 0.000001, 0) + COALESCE(SUM(duration_ms * rest), 0))::bigint,
			(SELECT JSON_AGG(top_track) FROM (
				SELECT
					t.id AS "ID", t.title AS "Title", t.album_id AS "AlbumID", COALESCE(a.title, '') AS "AlbumTitle",
					COALESCE(t.track_no, 0) AS "TrackNo", t.duration_ms AS "DurationMS",
					COALESCE(STRING_AGG(ar.name, ', ' ORDER BY ta.position, ar.id) FILTER (WHERE ta.role = 'primary'), '') AS "Artist",
					` + akaSubquery + ` AS "Aka",
					COALESCE(t.owner_id = $1, FALSE) AS "Owned",
					t.source AS "Source",
					t.external_id AS "ExternalID",
					COALESCE(t.external_meta->>'cover_url', '') AS "CoverURL",
					t.created_at AS "CreatedAt",
					c.plays AS "Plays",
					-- Each artist goes as one object of id, name and page flag, so
					-- the three stay paired when legacy rows tie on position. The keys
					-- are the field names of ReplayTrackArtist. The order matches the
					-- names above; ar.id is unique among the primary artists of a track.
					COALESCE(JSON_AGG(JSON_BUILD_OBJECT(
						'ID', ar.id,
						'Name', ar.name,
						'HasPage', ` + artistHasPage("ar.id", artistPageTrackP1) + `
					) ORDER BY ta.position, ar.id) FILTER (WHERE ta.role = 'primary'), '[]') AS "PrimaryArtists"
				FROM (
					SELECT track_id, plays FROM played ORDER BY plays DESC, track_id ASC LIMIT 25
				) c
				JOIN tracks t ON t.id = c.track_id
				LEFT JOIN albums a ON a.id = t.album_id
				LEFT JOIN track_artists ta ON ta.track_id = t.id
				LEFT JOIN artists ar ON ar.id = ta.artist_id
				GROUP BY t.id, a.title, c.plays
				ORDER BY c.plays DESC, t.id ASC
			) top_track)`

// replayBreakdowns fills in everything that is counted from the window's
// plays. Ties end on an id, so equal plays and names always come in the same
// order.
func (s *Store) replayBreakdowns(ctx context.Context, p ReplayStatsParams, out *ReplayData) error {
	return s.db.QueryRow(ctx, replayPlays(`t.album_id, t.genre, t.duration_ms, t.source = 'tidal' AS tidal,
				       CASE WHEN t.source = 'tidal' THEN NULLIF(t.external_meta->>'album_id', '') END AS source_album_id`)+`, by_artist AS MATERIALIZED (
			SELECT artist_id, SUM(plays)::int AS plays
			FROM (
			`+replayJoin("(SELECT track_id, plays FROM played)", "ta.track_id AS id, ta.artist_id", "track_artists ta", "ta.track_id", "ta.role = 'primary'")+`
			) credits
			WHERE artist_id IS NOT NULL
			GROUP BY artist_id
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
	).Scan(&out.Summary.TotalPlays, &out.Summary.UniqueTracks, &out.Summary.TotalMs, &out.TopTracks,
		&out.Summary.UniqueArtists, &out.TopArtists, &out.TopAlbums, &out.TopGenres, &out.Activity)
}

// replayAvailableYears steps from the newest reportable play of one year to
// the newest one before it. The scalar check keeps the history index scan
// under LIMIT, skipping deleted and private tracks until it finds a match.
func (s *Store) replayAvailableYears(ctx context.Context, viewerID uuid.UUID, out *ReplayData) error {
	const reportable = `(SELECT ` + replayTrack + ` FROM tracks t WHERE t.id = ph.track_id)`
	rows, err := s.db.Query(ctx, `
		WITH RECURSIVE newest(at) AS (
			SELECT (
				SELECT ph.played_at FROM play_history ph
				WHERE ph.user_id = $1
				  AND `+reportable+`
				ORDER BY ph.played_at DESC
				LIMIT 1
			)
			UNION ALL
			SELECT (
				SELECT ph.played_at FROM play_history ph
				WHERE ph.user_id = $1 AND ph.played_at < date_trunc('year', newest.at)
				  AND `+reportable+`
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
		JOIN tracks t ON t.id = ph.track_id AND `+replayTrack+`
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
