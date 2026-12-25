package discovery

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

// Track carries the remote album id as well as the library row's album id.
type Track struct {
	library.TrackListItem
	SourceAlbumID string
}

type Mix struct {
	ID, Title, Subtitle string
	Tracks              []Track
	NextPage            int
	Station             string
}

// Catalog candidates are visible library tracks plus TIDAL rows the listener
// has personally played or favorited. A TIDAL playlist belonging to a different
// listener must never influence recommendations. The seed can be a TIDAL track
// the viewer hasn't played yet. Stale and failed analysis stays out of scoring.
const (
	accessible = `t.deleted_at IS NULL AND (t.owner_id IS NULL OR t.owner_id=$1)`
	visible    = accessible + `
		   AND (t.library_visible OR (t.source='tidal' AND (s.favorited OR s.play_count>0 OR t.id=$2)))`
)

// primaryArtist joins the first primary credit of each song.
func catalogQuery(primaryArtist, filter string) string {
	return `
		SELECT t.id, COALESCE(t.album_id,'00000000-0000-0000-0000-000000000000'),
		       COALESCE(ar.name,''), LOWER(TRIM(COALESCE(t.genre,''))),
		       CASE WHEN t.source='tidal' AND t.id=$2 THEN COALESCE(t.year,0)
		            ELSE COALESCE(NULLIF(t.year,0), a.release_year, 0) END,
		       CASE WHEN t.source='local' THEN t.created_at ELSE 'epoch' END,
		       CASE WHEN t.source='tidal' AND t.id=$2 THEN COALESCE(t.external_meta->>'album_id','')
		            ELSE COALESCE(NULLIF(t.external_meta->>'album_id',''), a.tidal_album_id, '') END,
		       COALESCE(rel.title,''),
		       COALESCE(rel.release_date, ''), COALESCE(s.play_count,0),
		       COALESCE(s.favorited,FALSE), COALESCE(s.last_played_at,'epoch'),
		       COALESCE(aa.bpm,t.bpm,0), COALESCE(aa.energy,-1), COALESCE(aa.brightness,-1)
		  FROM tracks t
		  LEFT JOIN user_track_stats s ON s.track_id=t.id AND s.user_id=$1
		  LEFT JOIN albums a ON a.id=t.album_id
		  LEFT JOIN tidal_albums rel ON rel.tidal_id=COALESCE(NULLIF(t.external_meta->>'album_id',''), a.tidal_album_id)
		  LEFT JOIN ` + primaryArtist + `
		  LEFT JOIN artists ar ON ar.id=COALESCE(primary_artist.artist_id,a.album_artist_id)
		  LEFT JOIN audio_analysis aa ON aa.track_id=t.id AND aa.audio_sha256=t.audio_sha256 AND aa.error IS NULL
		 WHERE ` + visible + filter
}

func catalog(ctx context.Context, db *pgxpool.Pool, viewer, seed uuid.UUID) ([]*song, error) {
	return catalogWhere(ctx, db, viewer, seed, "")
}

// catalogWhere passes over the whole library too, but returns fewer songs.
func catalogWhere(ctx context.Context, db *pgxpool.Pool, viewer, seed uuid.UUID, filter string, args ...any) ([]*song, error) {
	rows, err := db.Query(ctx, catalogQuery(`(
		    SELECT DISTINCT ON (track_id) track_id, artist_id
		      FROM track_artists WHERE role='primary'
		      ORDER BY track_id, position, artist_id
		  ) primary_artist ON primary_artist.track_id=t.id`, filter), append([]any{viewer, seed}, args...)...)
	if err != nil {
		return nil, err
	}
	return scanSongs(rows)
}

// catalogSongs reads only the given songs, by the same rules as catalog. The
// ids sit in a scalar subquery, which hides their number from the planner: it
// always looks songs up by index, at a price that never starts JIT compilation.
func catalogSongs(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, ids [][16]byte) ([]*song, error) {
	rows, err := db.Query(ctx, catalogQuery(`LATERAL (
		    SELECT artist_id FROM track_artists WHERE track_id=t.id AND role='primary'
		     ORDER BY position, artist_id LIMIT 1
		  ) primary_artist ON TRUE`, " AND t.id=ANY((SELECT $3::uuid[])::uuid[])"), viewer, uuid.Nil, ids)
	if err != nil {
		return nil, err
	}
	return scanSongs(rows)
}

func scanSongs(rows pgx.Rows) ([]*song, error) {
	defer rows.Close()
	var songs []*song
	// Read UUIDs directly in their binary form. Reuse the scan destinations
	// since a larger library will run this loop tens of thousands of times.
	var s song
	fields := []any{(*[16]byte)(&s.id), (*[16]byte)(&s.album), &s.artist, &s.genre,
		&s.year, &s.added, &s.tidalAlbum, &s.releaseTitle, &s.released, &s.plays, &s.favorite, &s.played, &s.bpm, &s.energy, &s.brightness}
	for rows.Next() {
		if err := rows.Scan(fields...); err != nil {
			return nil, err
		}
		row := s
		songs = append(songs, &row)
	}
	return songs, rows.Err()
}

// Fetch display metadata for the chosen songs in one bounded query. Recheck
// visibility in case the library changed between selection and playback.
func tracks(ctx context.Context, db *pgxpool.Pool, viewer, seed uuid.UUID, lists ...selection) (map[uuid.UUID]Track, error) {
	var ids []uuid.UUID
	for _, list := range lists {
		ids = append(ids, list.ids...)
	}
	out := make(map[uuid.UUID]Track, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.Query(ctx, `
		SELECT t.id,t.title,t.album_id,COALESCE(a.title,''),COALESCE(t.track_no,0),t.duration_ms,
		       COALESCE((SELECT STRING_AGG(ar.name, ', ' ORDER BY ta.position, ar.id)
		         FROM track_artists ta JOIN artists ar ON ar.id=ta.artist_id
		         WHERE ta.track_id=t.id AND ta.role='primary'), ''),
		       COALESCE(t.owner_id=$1,FALSE), t.source, t.external_id, COALESCE(t.external_meta->>'cover_url',''),
		       COALESCE(NULLIF(t.external_meta->>'album_id',''), a.tidal_album_id, ''),COALESCE(s.favorited,FALSE)
		  FROM tracks t
		  LEFT JOIN albums a ON a.id=t.album_id
		  LEFT JOIN user_track_stats s ON s.user_id=$1 AND s.track_id=t.id
		 WHERE t.id=ANY($2::uuid[]) AND t.deleted_at IS NULL AND (t.owner_id IS NULL OR t.owner_id=$1)
		   AND (t.library_visible OR (t.source='tidal' AND (s.favorited OR s.play_count>0 OR t.id=$3)))`, viewer, ids, seed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t Track
		if err := rows.Scan(&t.ID, &t.Title, &t.AlbumID, &t.AlbumTitle, &t.TrackNo, &t.DurationMS, &t.Artist, &t.Owned, &t.Source, &t.ExternalID, &t.CoverURL, &t.SourceAlbumID, &t.Favorited); err != nil {
			return nil, err
		}
		out[t.ID] = t
	}
	return out, rows.Err()
}

func (s selection) mix(byID map[uuid.UUID]Track) Mix {
	m := Mix{ID: s.id, Title: s.title, Subtitle: s.subtitle, NextPage: s.next, Tracks: make([]Track, 0, len(s.ids))}
	for _, id := range s.ids {
		if t, ok := byID[id]; ok {
			m.Tracks = append(m.Tracks, t)
		}
	}
	return m
}

// Ranking holds the listener's whole catalog, tens of megabytes in a large
// library, and midnight UTC makes everyone's mixes due at once. Rank for a few
// listeners at a time, enough to keep the server busy. The others wait without
// holding a database connection, and give up their turn when the client goes
// away.
var ranking = make(chan struct{}, 8)

func startRanking(ctx context.Context) (done func(), err error) {
	select {
	case ranking <- struct{}{}:
		return func() { <-ranking }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func Home(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, now time.Time) ([]Mix, Mix, error) {
	today := now.UTC().Truncate(24 * time.Hour)
	if daily, radar, err := savedHome(ctx, db, viewer, today); err != nil || len(daily) > 0 {
		return daily, radar, err
	}
	done, err := startRanking(ctx)
	if err != nil {
		return nil, Mix{}, err
	}
	defer done()
	songs, err := catalog(ctx, db, viewer, uuid.Nil)
	if err != nil {
		return nil, Mix{}, err
	}
	artists, genres := affinities(songs, today)
	radar := releaseRadar(songs, artists, today)
	picks, err := dailySnapshot(ctx, db, viewer, today, songs, artists, genres)
	if err != nil {
		return nil, Mix{}, err
	}
	return homeMixes(ctx, db, viewer, picks, radar)
}

// savedHome serves today's saved mixes, if any of their songs are left. Only
// Release Radar follows the library during the day, and it needs no more than
// the recent songs and the artists the listener knows.
func savedHome(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, today time.Time) ([]Mix, Mix, error) {
	picks, err := savedPicks(ctx, db, viewer, today)
	if err != nil || len(picks) == 0 {
		return nil, Mix{}, err
	}
	songs, artists, err := recentSongs(ctx, db, viewer, today)
	if err != nil {
		return nil, Mix{}, err
	}
	return homeMixes(ctx, db, viewer, picks, releaseRadar(songs, artists, today))
}

func homeMixes(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, picks [][]uuid.UUID, radar selection) ([]Mix, Mix, error) {
	daily := dailySelections(picks)
	byID, err := tracks(ctx, db, viewer, uuid.Nil, append(daily, radar)...)
	if err != nil {
		return nil, Mix{}, err
	}
	out := make([]Mix, 0, len(daily))
	for _, list := range daily {
		if mix := list.mix(byID); len(mix.Tracks) > 0 {
			mix.Subtitle = dailySubtitle(mix.Tracks)
			out = append(out, mix)
		}
	}
	return out, radar.mix(byID), nil
}

// recentSongs reads every catalog song that releaseRadar could pick, and some
// that it won't: this year's songs added in its window, and songs of TIDAL
// releases dated in it. Only TIDAL rows name a release in external_meta. It
// also says which of their artists the listener knows.
func recentSongs(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, today time.Time) ([]*song, map[string]float64, error) {
	// Looking songs up one by one only pays off for a small part of the library.
	var few int
	err := db.QueryRow(ctx, `SELECT GREATEST(50, reltuples::int/32) FROM pg_class WHERE oid='tracks'::regclass`).Scan(&few)
	if err != nil {
		return nil, nil, err
	}
	start := today.AddDate(0, 0, -27)
	window := []any{start, today.AddDate(0, 0, 1), today.Year(), start.Format(time.DateOnly), today.Format(time.DateOnly)}
	const (
		added    = `t.source='local' AND t.created_at>=$3 AND t.created_at<$4 AND COALESCE(NULLIF(t.year,0), a.release_year, 0)=$5`
		released = `rel.release_date BETWEEN $6 AND $7`
		stats    = ` LEFT JOIN user_track_stats s ON s.track_id=t.id AND s.user_id=$1`
	)
	rows, err := db.Query(ctx, `
		SELECT t.id
		  FROM tracks t LEFT JOIN albums a ON a.id=t.album_id
		 WHERE t.library_visible = TRUE AND `+accessible+` AND `+added+`
		UNION ALL
		SELECT t.id
		  FROM tidal_albums rel JOIN albums a ON a.tidal_album_id=rel.tidal_id JOIN tracks t ON t.album_id=a.id`+stats+`
		 WHERE `+visible+` AND `+released+`
		UNION ALL
		SELECT t.id
		  FROM tidal_albums rel JOIN tracks t ON t.source='tidal' AND t.external_meta->>'album_id'=rel.tidal_id`+stats+`
		 WHERE `+visible+` AND `+released+`
		 LIMIT $8`, append([]any{viewer, uuid.Nil}, append(window, few+1)...)...)
	if err != nil {
		return nil, nil, err
	}
	// Plain bytes, since pgx would read a uuid.UUID through a string.
	ids, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
	if err != nil || len(ids) == 0 {
		return nil, nil, err
	}
	if len(ids) <= few {
		songs, err := catalogSongs(ctx, db, viewer, ids)
		if err != nil {
			return nil, nil, err
		}
		artists, ok, err := familiarArtists(ctx, db, viewer, songs, few*8)
		if err != nil || ok {
			return songs, artists, err
		}
	}
	// After a big import, or for an artist with a large part of the library,
	// one pass over everything is faster.
	done, err := startRanking(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer done()
	songs, err := catalogWhere(ctx, db, viewer, uuid.Nil, ` AND (s.favorited OR s.play_count>0 OR `+added+` OR `+released+`)`, window...)
	artists, _ := affinities(songs, today)
	return songs, artists, err
}

// familiarArtists says which artists of the songs also have a catalog song the
// listener has played or favorited, crediting songs as catalog does. It reports
// false if that means checking more than limit songs.
func familiarArtists(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, songs []*song, limit int) (map[string]float64, bool, error) {
	familiar := make(map[string]float64)
	for _, s := range songs {
		if s.familiar() && s.artist != "" {
			familiar[s.artist] = 1
		}
	}
	var unknown []string
	for _, s := range songs {
		if familiar[s.artist] == 0 && s.artist != "" {
			unknown = append(unknown, s.artist)
		}
	}
	if len(unknown) == 0 {
		return familiar, true, nil
	}
	slices.Sort(unknown)
	unknown = slices.Compact(unknown)
	const (
		named    = ` FROM unnest((SELECT $1::text[])) AS n(name) JOIN artists ar ON LOWER(ar.name)=LOWER(n.name) AND ar.name=n.name`
		credited = ` (
		        SELECT track_id FROM track_artists WHERE artist_id=ar.id AND role='primary'
		        UNION ALL
		        SELECT t.id FROM albums a JOIN tracks t ON t.album_id=a.id WHERE a.album_artist_id=ar.id
		      ) credited`
	)
	var checks int
	err := db.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1`+named+`, LATERAL`+credited+` LIMIT $2) checks`, unknown, limit+1).Scan(&checks)
	if err != nil || checks > limit {
		return nil, false, err
	}
	rows, err := db.Query(ctx, `
		SELECT ar.name`+named+`
		 WHERE EXISTS (
		    SELECT 1
		      FROM`+credited+`
		      JOIN user_track_stats s ON s.track_id=credited.track_id AND s.user_id=$2 AND (s.favorited OR s.play_count>0)
		      JOIN tracks t ON t.id=s.track_id
		      LEFT JOIN albums a ON a.id=t.album_id
		     WHERE t.deleted_at IS NULL AND (t.owner_id IS NULL OR t.owner_id=$2)
		       AND (t.library_visible OR t.source='tidal')
		       AND ar.id=COALESCE((
		         SELECT artist_id FROM track_artists WHERE track_id=t.id AND role='primary'
		          ORDER BY position, artist_id LIMIT 1), a.album_artist_id))`, unknown, viewer)
	if err != nil {
		return nil, false, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, name := range names {
		familiar[name] = 1
	}
	return familiar, err == nil, err
}

// Seed carries the original reference as well as today's resolved row.
// Playing or downloading a TIDAL track can change which row it resolves to.
type Seed struct {
	ID         uuid.UUID
	OriginalID uuid.UUID
	TIDALID    string
	Remote     *tidal.Track
}

func (s Seed) origin() string {
	if s.TIDALID != "" {
		return trackref.Remote(trackref.SourceTIDAL, s.TIDALID)
	}
	if s.OriginalID != uuid.Nil {
		return trackref.Local(s.OriginalID)
	}
	return trackref.Local(s.ID)
}

func Radio(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, input Seed, page int) (Mix, error) {
	id, remote := input.ID, input.Remote
	done, err := startRanking(ctx)
	if err != nil {
		return Mix{}, err
	}
	defer done()
	songs, err := catalog(ctx, db, viewer, id)
	if err != nil {
		return Mix{}, err
	}
	var seed *song
	if remote != nil {
		seed = &song{year: remote.Year, energy: -1, tidalAlbum: remote.AlbumID}
		if len(remote.Artists) > 0 {
			seed.artist = remote.Artists[0]
		}
		// Match UpsertRemoteTrack's fallback for a missing primary credit.
		if seed.artist == "" && remote.AlbumTitle != "" && !strings.EqualFold(remote.AlbumArtist, "Various Artists") {
			seed.artist = remote.AlbumArtist
		}
		if seed.artist != "" {
			for i := range songs {
				if strings.EqualFold(songs[i].artist, seed.artist) {
					seed.artist = songs[i].artist
					break
				}
			}
		}
	} else {
		for i := range songs {
			if songs[i].id == id {
				seed = songs[i]
				break
			}
		}
	}
	if seed == nil {
		return Mix{}, library.ErrNotFound
	}
	salt := key(id)
	if input.TIDALID != "" {
		salt = key(uuid.NewSHA1(uuid.NameSpaceURL, []byte(input.origin())))
		// An unsaved seed had no library album ID. Don't start matching
		// other versions of a compilation after its first play.
		seed.album = uuid.Nil
	}
	order := radioOrder(songs, seed, key(viewer)^salt)
	list := radioPage(order, page)
	byID, err := tracks(ctx, db, viewer, id, list, selection{ids: []uuid.UUID{id}})
	if err != nil {
		return Mix{}, err
	}
	if remote != nil {
		byID[uuid.Nil] = Track{SourceAlbumID: remote.AlbumID, TrackListItem: library.TrackListItem{
			Source: "tidal", ExternalID: remote.ID, Title: remote.Title, Artist: strings.Join(remote.Artists, ", "),
			TrackNo: remote.TrackNo, DurationMS: remote.DurationMS, AlbumTitle: remote.AlbumTitle, CoverURL: remote.CoverURL,
		}}
	}
	if _, ok := byID[id]; !ok {
		return Mix{}, library.ErrNotFound
	}
	list.title = byID[id].Title + " Radio"
	list.subtitle = byID[id].Artist
	mix := list.mix(byID)
	if page == 0 && list.next != 0 {
		mix.Station, err = saveStation(ctx, db, viewer, input.origin(), order[pageSize:])
	}
	return mix, err
}
