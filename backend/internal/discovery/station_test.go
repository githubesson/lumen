package discovery

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

func trackIDs(m Mix) []uuid.UUID {
	ids := make([]uuid.UUID, len(m.Tracks))
	for i, tr := range m.Tracks {
		ids[i] = tr.ID
	}
	return ids
}

func TestRadioStationContinuation(t *testing.T) {
	db := database(t)
	ctx := t.Context()
	viewer, other := user(t, db), user(t, db)
	exec(t, db, `INSERT INTO tracks (title,duration_ms,file_path,file_size,format,audio_sha256,owner_id)
		SELECT n::text,180000,'/file/'||n,1024,'mp3',uuid_send(gen_random_uuid()),$1
		FROM generate_series(1,105) n`, viewer)
	songs, err := catalog(ctx, db, viewer, uuid.Nil)
	if err != nil || len(songs) != 105 {
		t.Fatalf("catalog: %d, %v", len(songs), err)
	}
	seed := Seed{ID: songs[0].id}
	want := radioOrder(songs, songs[0], key(viewer)^key(seed.ID))
	first, err := Radio(ctx, db, viewer, seed, 0)
	if err != nil || first.NextPage != 1 || !slices.Equal(trackIDs(first), want[:25]) {
		t.Fatalf("first page: %v, %v", first, err)
	}
	station, err := uuid.Parse(first.Station)
	if err != nil {
		t.Fatal(err)
	}
	origin := trackref.Local(seed.ID)
	for _, test := range []struct {
		who uuid.UUID
		key string
	}{{other, origin}, {viewer, trackref.Local(want[1])}, {viewer, "tidal:1"}} {
		if _, err := ContinueRadio(ctx, db, test.who, test.key, station, 1); !errors.Is(err, library.ErrNotFound) {
			t.Fatalf("wrong listener or seed: %v", err)
		}
	}

	// New tracks, new analysis, changed metadata and an unavailable seed
	// mustn't reorder or shift a single track across page boundaries.
	exec(t, db, `INSERT INTO tracks (title,duration_ms,file_path,file_size,format,audio_sha256,owner_id)
		SELECT n::text,180000,'/added/'||n,1024,'mp3',uuid_send(gen_random_uuid()),$1
		FROM generate_series(1,100) n`, viewer)
	exec(t, db, `INSERT INTO audio_analysis (track_id,audio_sha256,energy,brightness,elapsed_ms)
		SELECT id,audio_sha256,random(),random(),100 FROM tracks WHERE owner_id=$1`, viewer)
	exec(t, db, `UPDATE tracks SET deleted_at=NOW() WHERE id=ANY($1)`, []uuid.UUID{seed.ID, want[25]})
	exec(t, db, `UPDATE tracks SET owner_id=$1 WHERE id=$2`, other, want[26])
	exec(t, db, `UPDATE tracks SET source='tidal', external_id=$1,library_visible=false WHERE id=$2`, uuid.NewString(), want[27])
	exec(t, db, `UPDATE tracks SET library_visible=false WHERE id=ANY($1)`, want[50:75])
	exec(t, db, `UPDATE tracks SET title='Updated' WHERE id=$1`, want[28])
	exec(t, db, `INSERT INTO user_track_stats (track_id,user_id,favorited) VALUES($1,$2,true)`, want[28], viewer)
	check := func(page, next int, expected []uuid.UUID) Mix {
		t.Helper()
		m, err := ContinueRadio(ctx, db, viewer, origin, station, page)
		if err != nil || m.NextPage != next || m.Station != first.Station || !slices.Equal(trackIDs(m), expected) {
			t.Fatalf("page %d: got %v, next %d, err=%v, want %v", page, trackIDs(m), m.NextPage, err, expected)
		}
		return m
	}
	m := check(1, 3, want[28:50])
	if !m.Tracks[0].Favorited || m.Tracks[0].Title != "Updated" {
		t.Fatal("expected current favorites and metadata")
	}
	check(2, 4, want[75:100]) // Already queued request for a now-hidden page.
	check(3, 4, want[75:100])
	check(4, 0, want[100:])
	check(5, 0, nil)
	check(1<<30, 0, nil)

	// Concurrent starts must not grow the cache or keep older sessions alive.
	done := make(chan error, stationsPerUser+1)
	for range cap(done) {
		go func() {
			_, err := saveStation(ctx, db, viewer, origin, want[25:])
			done <- err
		}()
	}
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	var count int
	if err := db.QueryRow(ctx, `SELECT COUNT(*) FROM radio_stations WHERE user_id=$1`, viewer).Scan(&count); err != nil || count != stationsPerUser {
		t.Fatalf("station count: %d, %v", count, err)
	}
	if _, err := ContinueRadio(ctx, db, viewer, origin, station, 1); !errors.Is(err, library.ErrNotFound) {
		t.Fatalf("evicted station: %v", err)
	}
}

func TestRadioTIDALMaterialization(t *testing.T) {
	db := database(t)
	ctx := t.Context()
	viewer := user(t, db)
	for _, compilation := range []bool{false, true} {
		title, artistName := uuid.NewString(), uuid.NewString()
		album, artist := uuid.New(), uuid.New()
		var albumArtist *uuid.UUID
		if compilation {
			artistName = "Various Artists"
		} else {
			albumArtist = &artist
			exec(t, db, `INSERT INTO artists (id,name) VALUES($1,$2)`, artist, artistName)
			t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM artists WHERE id=$1", artist) })
		}
		exec(t, db, `INSERT INTO albums (id,title,album_artist_id,release_year,is_compilation,tidal_album_id)
			VALUES ($1,$2,$3,2025,$4,$5)`, album, title, albumArtist, compilation, uuid.NewString())
		t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM albums WHERE id=$1", album) })
		exec(t, db, `INSERT INTO tracks (title,duration_ms,file_path,file_size,format,audio_sha256,owner_id,album_id,year)
			SELECT n::text,180000,'/file/'||n,1024,'mp3',uuid_send(gen_random_uuid()),$1,
				CASE WHEN n%2=0 THEN $2::uuid END, 2000+n%26 FROM generate_series(1,60) n`, viewer, album)
		remote := &tidal.Track{ID: uuid.NewString(), AlbumTitle: title, AlbumArtist: strings.ToUpper(artistName), AlbumID: uuid.NewString(), Title: "Search", DurationMS: 180000}
		first, err := Radio(ctx, db, viewer, Seed{TIDALID: remote.ID, Remote: remote}, 0)
		if err != nil {
			t.Fatal(err)
		}
		lib := library.NewStore(db)
		id, err := lib.UpsertRemoteTrack(ctx, library.RemoteTrackInput{Source: "tidal", ExternalID: remote.ID, Title: remote.Title, AlbumTitle: title, AlbumArtist: remote.AlbumArtist, DurationMS: remote.DurationMS, Metadata: remote.Metadata()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM tracks WHERE id=$1", id) })
		if err := lib.RecordPlay(ctx, viewer, id, 1); err != nil {
			t.Fatal(err)
		}
		again, err := Radio(ctx, db, viewer, Seed{TIDALID: remote.ID, ID: id}, 0)
		if err != nil || !slices.Equal(trackIDs(first)[1:], trackIDs(again)[1:]) {
			t.Fatalf("first play changed TIDAL seed ranking (compilation=%v): %v %v %v", compilation, trackIDs(first), trackIDs(again), err)
		}
		continued, err := ContinueRadio(ctx, db, viewer, trackref.Remote(trackref.SourceTIDAL, remote.ID), uuid.MustParse(first.Station), 1)
		if err != nil || len(continued.Tracks) != pageSize {
			t.Fatalf("TIDAL station continuation: %d %v", len(continued.Tracks), err)
		}
	}
}
