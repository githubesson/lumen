package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestArtistReleasePreview(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	artist := pageArtist(t, ctx, pool, "Guest")
	_, get := countedAPI(t, pool, viewer)
	path := "/artists/" + artist.String() + "/tracks"
	preview := path + "?release_preview=1"
	get("GET", "/artists/bad/tracks?release_preview=1", nil, 400, 0)
	if body := get("GET", preview, nil, 200, 2); string(body) != "{\"releases\":[]}\n" {
		t.Fatalf("empty preview: %s", body)
	}

	// Fourteen albums with one title interleave by track number. Pairs
	// tie even on song title, including at the first page's cutoff.
	albums := make([]uuid.UUID, 14)
	for i := range albums {
		albums[i] = redteamAlbum(t, ctx, pool, "", nil)
		mustExec(t, pool, `UPDATE albums SET title='Same', album_artist_id=$2 WHERE id=$1`,
			albums[i], pageArtist(t, ctx, pool, "Host"))
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM tracks WHERE album_id=ANY($1)`, albums) })
	mustExec(t, pool, `
		WITH songs AS (
			INSERT INTO tracks(album_id,title,disc_no,track_no,duration_ms,file_path,file_size,format,audio_sha256,
				owner_id, library_visible, deleted_at, external_meta)
			SELECT ($1::uuid[])[1+(i+14)%14], 'Song', i/14, (i%14)/2, 1, '/synthetic/'||i, 1, 'mp3',
				sha256(uuid_send(gen_random_uuid())), CASE WHEN i=-3 THEN $2::uuid WHEN i=0 THEN $3::uuid END,
				i<>-2, CASE WHEN i=-1 THEN now() END, jsonb_build_object('cover_url', '/cover/'||i)
			FROM generate_series(-3,5001) i RETURNING id, file_path
		)
		INSERT INTO track_artists(track_id,artist_id,role)
		SELECT id,$4::uuid,'composer' FROM songs
		UNION ALL SELECT id,$4::uuid,'featured' FROM songs WHERE file_path='/synthetic/0'`, albums, other, viewer, artist)
	// An untitled album uses one of the 5,000 rows but gets no tile.
	blank := redteamAlbum(t, ctx, pool, "", nil)
	mustExec(t, pool, `UPDATE albums SET title='', album_artist_id=$2 WHERE id=$1`, blank, artist)
	credit(t, ctx, pool, redteamTrack(t, ctx, pool, nil, &blank), artist)

	var tracks []struct {
		AlbumID    uuid.UUID `json:"album_id"`
		AlbumTitle string    `json:"album_title"`
		CoverURL   string    `json:"cover_url"`
		Owned      bool      `json:"owned"`
	}
	if err := json.Unmarshal(get("GET", path, nil, 200, 3), &tracks); err != nil || len(tracks) != 5000 {
		t.Fatalf("full artist list: %d rows, %v", len(tracks), err)
	}
	type release struct {
		ID    uuid.UUID `json:"id"`
		Title string    `json:"title"`
		Count int       `json:"track_count"`
		Cover string    `json:"cover_url"`
	}
	var want []release
	index := make(map[uuid.UUID]int)
	own := false
	for _, track := range tracks {
		if track.AlbumTitle == "" {
			continue
		}
		if track.CoverURL == "" || strings.HasPrefix(track.CoverURL, "/cover/-") {
			t.Fatalf("missing or private cover: %q", track.CoverURL)
		}
		own = own || track.Owned
		if _, ok := index[track.AlbumID]; !ok {
			index[track.AlbumID] = len(want)
			want = append(want, release{track.AlbumID, track.AlbumTitle, 0, track.CoverURL})
		}
		want[index[track.AlbumID]].Count++
	}
	var got struct {
		Releases []release `json:"releases"`
	}
	decoder := json.NewDecoder(bytes.NewReader(get("GET", preview, nil, 200, 2)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !own || len(want) != 14 || !reflect.DeepEqual(got.Releases, want[:13]) {
		t.Fatalf("own=%v, preview=%+v, full grouping=%+v", own, got.Releases, want)
	}
}
