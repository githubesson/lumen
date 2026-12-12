package discovery

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/testdb"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

func database(t testing.TB) *pgxpool.Pool {
	t.Helper()
	base := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL for PostgreSQL tests")
	}
	ctx := t.Context()
	url, err := testdb.Sibling(ctx, base, "_discovery")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func exec(t testing.TB, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func user(t testing.TB, db *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	exec(t, db, `INSERT INTO users (id,username,password_hash,role) VALUES($1,$2,'test','user')`, id, id.String())
	t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM users WHERE id=$1", id) })
	return id
}

func TestCatalog(t *testing.T) {
	db := database(t)
	ctx := t.Context()
	viewer, other := user(t, db), user(t, db)
	artist, album := uuid.New(), uuid.New()
	exec(t, db, `INSERT INTO artists (id,name) VALUES($1,$2)`, artist, artist.String())
	t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM artists WHERE id=$1", artist) })
	exec(t, db, `INSERT INTO tidal_albums (tidal_id,title,release_date) VALUES ($1,'Record','2026-01-30')`, album.String())
	t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM tidal_albums WHERE tidal_id=$1", album.String()) })
	exec(t, db, `INSERT INTO albums (id,title,album_artist_id,tidal_album_id) VALUES ($1,'Record',$2,$3)`, album, artist, album.String())
	t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM albums WHERE id=$1", album) })
	add := func(owner *uuid.UUID) uuid.UUID {
		id := uuid.New()
		exec(t, db, `INSERT INTO tracks (id,album_id,title,duration_ms,file_path,file_size,format,audio_sha256,owner_id)
			VALUES ($1,$2,'Track',200000,'/music/title.mp3',100,'mp3',uuid_send($1),$3)`, id, album, owner)
		t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM tracks WHERE id=$1", id) })
		exec(t, db, `INSERT INTO track_artists (track_id,artist_id) VALUES ($1,$2)`, id, artist)
		return id
	}
	owned, shared, foreign := add(&viewer), add(nil), add(&other)
	removed, hidden, unplayedRemote := add(nil), add(nil), add(nil)
	exec(t, db, "UPDATE tracks SET deleted_at=NOW() WHERE id=$1", removed)
	exec(t, db, "UPDATE tracks SET library_visible=false WHERE id=$1", hidden)
	exec(t, db, `UPDATE tracks SET source='tidal',external_id='100000',library_visible=false WHERE id=$1`, unplayedRemote)
	exec(t, db, `INSERT INTO user_track_stats (track_id,user_id,favorited) VALUES ($1,$2,TRUE),($3,$4,TRUE),($5,$4,TRUE)`, owned, viewer, shared, other, unplayedRemote)
	exec(t, db, `INSERT INTO audio_analysis (track_id,audio_sha256,energy,brightness,elapsed_ms)
		VALUES ($1,uuid_send($1),0.5,0.2,15), ($2,uuid_send($1),0.8,0.7,30)`, owned, shared)
	names, err := topArtists(ctx, db, viewer)
	if err != nil || len(names) != 1 || names[0] != artist.String() {
		t.Fatalf("favorite artist not found: %v, %v", names, err)
	}
	stranger := user(t, db)
	none, warnings, err := Releases(ctx, db, tidal.NewClient(tidal.Config{}), stranger, time.Now())
	if err != nil || len(none) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "Play or favorite") {
		t.Fatalf("empty listening profile should skip external calls: %v %v %v", none, warnings, err)
	}
	songs, err := catalog(ctx, db, viewer, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(songs) != 2 {
		t.Fatalf("expected 2 visible tracks, got %v", songs)
	}
	for _, s := range songs {
		if s.id == owned && s.energy != .5 || s.id == shared && s.energy != -1 {
			t.Errorf("stale or missing analysis: %+v", s)
		}
	}
	mixes, radar, err := Home(ctx, db, viewer, time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(mixes) != 1 || len(mixes[0].Tracks) != 2 || len(radar.Tracks) != 1 || !strings.HasPrefix(radar.Subtitle, "New releases") {
		t.Fatalf("bad daily/radar result: %v %v", mixes, radar)
	}
	a, b := mixes[0].Tracks[0], mixes[0].Tracks[1]
	if a.SourceAlbumID != album.String() || a.ID != owned || !a.Owned || !a.Favorited || a.Artist != artist.String() || b.ID != shared || b.Owned || b.Favorited {
		t.Fatalf("ownership, favorite or artist mismatch: %v, %v", a, b)
	}
	for _, id := range []uuid.UUID{foreign, removed, hidden} {
		if _, err := Radio(ctx, db, viewer, Seed{ID: id}, 0); !errors.Is(err, library.ErrNotFound) {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	m, err := Radio(ctx, db, viewer, Seed{TIDALID: "10", Remote: &tidal.Track{ID: "10", Artists: []string{artist.String()}, Title: "Search"}}, 0)
	if err != nil || len(m.Tracks) != 3 || m.Tracks[0].ExternalID != "10" {
		t.Fatalf("remote seed: %v %v", m, err)
	}
}

func BenchmarkLibrary22000(b *testing.B) {
	db := database(b)
	ctx := b.Context()
	viewer := user(b, db)
	// 22k tracks, 220 artists, 2k albums, 10 genres and ~20% played.
	prefix := uuid.NewString()
	exec(b, db, `INSERT INTO artists (name) SELECT $1::text||n FROM generate_series(1,220) n`, prefix)
	b.Cleanup(func() { db.Exec(context.Background(), `DELETE FROM artists WHERE name LIKE $1`, prefix+"%") })
	exec(b, db, `INSERT INTO albums (title,album_artist_id) SELECT $1::text||n,a.id FROM generate_series(1,2000) n JOIN artists a ON a.name=$1::text||(1+n%220)`, prefix)
	b.Cleanup(func() { db.Exec(context.Background(), `DELETE FROM albums WHERE title LIKE $1`, prefix+"%") })
	exec(b, db, `INSERT INTO tracks (title,album_id,duration_ms,file_path,file_size,format,genre,year,audio_sha256,owner_id)
		SELECT $1::text||n,a.id,180000,'/file/'||n,1024,'mp3','Genre '||(n%10),2000+n%25,uuid_send(gen_random_uuid()),$2
		  FROM generate_series(1,22000) n JOIN albums a ON a.title=$1::text||(1+n%2000)`, prefix, viewer)
	b.Cleanup(func() { db.Exec(context.Background(), `DELETE FROM tracks WHERE owner_id=$1`, viewer) })
	exec(b, db, `INSERT INTO track_artists (track_id,artist_id) SELECT t.id,a.album_artist_id FROM tracks t JOIN albums a ON t.album_id=a.id WHERE t.owner_id=$1`, viewer)
	exec(b, db, `INSERT INTO user_track_stats (track_id,user_id,play_count,last_played_at)
		SELECT id,owner_id,2,NOW() FROM tracks WHERE owner_id=$1 AND (title LIKE '%0' OR title LIKE '%5')`, viewer)
	// Refresh planning statistics after bulk loading a previously empty
	// database, before measuring reads against a populated library.
	exec(b, db, `ANALYZE tracks, track_artists, albums, artists, user_track_stats`)
	var seed uuid.UUID
	if err := db.QueryRow(ctx, `SELECT id FROM tracks WHERE owner_id=$1 LIMIT 1`, viewer).Scan(&seed); err != nil {
		b.Fatal(err)
	}
	b.Run("Home", func(b *testing.B) {
		for b.Loop() {
			m, _, err := Home(ctx, db, viewer, time.Now())
			if err != nil || len(m) != 3 || len(m[0].Tracks) != pageSize {
				b.Fatalf("mixes=%d err=%v", len(m), err)
			}
		}
	})
	b.Run("Radio", func(b *testing.B) {
		for b.Loop() {
			m, err := Radio(ctx, db, viewer, Seed{ID: seed}, 0)
			if err != nil || len(m.Tracks) != pageSize {
				b.Fatalf("tracks=%d err=%v", len(m.Tracks), err)
			}
		}
	})
	b.Run("Continuation", func(b *testing.B) {
		first, err := Radio(ctx, db, viewer, Seed{ID: seed}, 0)
		if err != nil {
			b.Fatal(err)
		}
		station := uuid.MustParse(first.Station)
		for b.Loop() {
			m, err := ContinueRadio(ctx, db, viewer, trackref.Local(seed), station, 1)
			if err != nil || len(m.Tracks) != pageSize {
				b.Fatalf("tracks=%d err=%v", len(m.Tracks), err)
			}
		}
	})
}
