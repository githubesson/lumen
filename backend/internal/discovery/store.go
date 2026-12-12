package discovery

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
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
func catalog(ctx context.Context, db *pgxpool.Pool, viewer, seed uuid.UUID) ([]*song, error) {
	rows, err := db.Query(ctx, `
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
		  LEFT JOIN (
		    SELECT DISTINCT ON (track_id) track_id, artist_id
		      FROM track_artists WHERE role='primary'
		      ORDER BY track_id, position, artist_id
		  ) primary_artist ON primary_artist.track_id=t.id
		  LEFT JOIN artists ar ON ar.id=COALESCE(primary_artist.artist_id,a.album_artist_id)
		  LEFT JOIN audio_analysis aa ON aa.track_id=t.id AND aa.audio_sha256=t.audio_sha256 AND aa.error IS NULL
		 WHERE t.deleted_at IS NULL AND (t.owner_id IS NULL OR t.owner_id=$1)
		   AND (t.library_visible OR (t.source='tidal' AND (s.favorited OR s.play_count>0 OR t.id=$2)))`, viewer, seed)
	if err != nil {
		return nil, err
	}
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

func Home(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, now time.Time) ([]Mix, Mix, error) {
	songs, err := catalog(ctx, db, viewer, uuid.Nil)
	if err != nil {
		return nil, Mix{}, err
	}
	today := now.UTC().Truncate(24 * time.Hour)
	artists, genres := affinities(songs, today)
	radar := releaseRadar(songs, artists, today)
	picks, err := dailySnapshot(ctx, db, viewer, today, songs, artists, genres)
	if err != nil {
		return nil, Mix{}, err
	}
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
