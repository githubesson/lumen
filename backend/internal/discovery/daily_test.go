package discovery

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
)

func TestHomeFreezesOnlyTheDailyOrder(t *testing.T) {
	pool := database(t)
	ctx := t.Context()
	viewer, other := user(t, pool), user(t, pool)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	read := func(at time.Time) ([]Mix, Mix) {
		t.Helper()
		daily, radar, err := Home(ctx, pool, viewer, at)
		if err != nil {
			t.Fatal(err)
		}
		return daily, radar
	}
	// Visiting the empty library must not freeze it for the rest of the day.
	if empty, _ := read(day); len(empty) != 0 {
		t.Fatal("expected an empty library")
	}
	add := func() uuid.UUID {
		artist, id := uuid.New(), uuid.New()
		exec(t, pool, `INSERT INTO artists (id,name) VALUES ($1,$2)`, artist, id.String())
		t.Cleanup(func() { pool.Exec(context.Background(), "DELETE FROM artists WHERE id=$1", artist) })
		exec(t, pool, `INSERT INTO tracks (id,owner_id,title,duration_ms,file_path,file_size,format,audio_sha256,year,created_at)
			VALUES ($1,$2,'Track',200000,'/music/title.mp3',100,'mp3',uuid_send($1),2026,$3)`, id, viewer, day)
		exec(t, pool, `INSERT INTO track_artists (track_id,artist_id) VALUES ($1,$2)`, id, artist)
		return id
	}
	for range 6 {
		add()
	}
	first, radar := read(day)
	if len(first) != 1 || len(first[0].Tracks) != 6 || len(radar.Tracks) != 0 {
		t.Fatalf("unexpected cold start: %v %v", first, radar)
	}
	ids := func(m Mix) []uuid.UUID {
		var out []uuid.UUID
		for _, tr := range m.Tracks {
			out = append(out, tr.ID)
		}
		return out
	}
	initial := ids(first[0])
	// The last song would now rank first. Another client must still get
	// exactly the same order, but with live favorite and artist affinity.
	last := initial[len(initial)-1]
	lib := library.NewStore(pool)
	if err := lib.RecordPlay(ctx, viewer, last, 1); err != nil {
		t.Fatal(err)
	}
	if err := lib.SetFavorite(ctx, viewer, last, true); err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `INSERT INTO audio_analysis (track_id,audio_sha256,energy,brightness,elapsed_ms)
		VALUES ($1,uuid_send($1),0.5,0.2,15)`, last)
	late := day.Add(23 * time.Hour).In(time.FixedZone("east", 3*3600))
	again, radar := read(late)
	if len(again) != 1 || !slices.Equal(ids(again[0]), initial) || again[0].Title != first[0].Title || again[0].Subtitle != first[0].Subtitle ||
		!again[0].Tracks[5].Favorited || len(radar.Tracks) != 1 || radar.Tracks[0].ID != last {
		t.Fatalf("daily order should be frozen, favorites and radar live: %v %v", again, radar)
	}
	// Neither song metadata nor the subtitle may leak an inaccessible track.
	exec(t, pool, `UPDATE tracks SET owner_id=$1 WHERE id=$2`, other, initial[0])
	exec(t, pool, `UPDATE tracks SET library_visible=false WHERE id=$1`, initial[1])
	exec(t, pool, `UPDATE tracks SET deleted_at=NOW() WHERE id=$1`, initial[2])
	exec(t, pool, `UPDATE tracks SET source='tidal',external_id=$1,library_visible=false WHERE id=$2`, uuid.NewString(), initial[3])
	filtered, _ := read(late)
	if len(filtered) != 1 || !slices.Equal(ids(filtered[0]), initial[4:]) || filtered[0].Subtitle != initial[4].String()+", "+last.String() {
		t.Fatalf("stale tracks or credits: %v", filtered)
	}
	next := day.Add(24 * time.Hour).In(time.FixedZone("west", -7*3600))
	tomorrow, _ := read(next)
	if len(tomorrow) != 1 || tomorrow[0].Tracks[0].ID != last {
		t.Fatalf("next UTC day did not rerank: %v", tomorrow)
	}
	// Simulate a response that started yesterday but finished today.
	read(late)
	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM daily_mixes WHERE user_id=$1 AND mix_day='2026-01-02'`, viewer).Scan(&count); err != nil || count != 1 {
		t.Fatalf("late query overwrote new day: %d %v", count, err)
	}
	stale, err := catalog(ctx, pool, viewer, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `UPDATE tracks SET library_visible=false WHERE owner_id=$1`, viewer)
	fresh := add()
	replaced, _ := read(next)
	if len(replaced) != 1 || !slices.Equal(ids(replaced[0]), []uuid.UUID{fresh}) || !strings.Contains(replaced[0].Subtitle, fresh.String()) {
		t.Fatalf("unusable snapshot blocked a replacement library: %v", replaced)
	}
	// A second request read the old catalog but only looks up the
	// same-day snapshot now, after the new catalog won.
	a, g := affinities(stale, next)
	winner, err := dailySnapshot(ctx, pool, viewer, next.UTC(), stale, a, g)
	if err != nil || !reflect.DeepEqual(winner, [][]uuid.UUID{{fresh}}) {
		t.Fatalf("stale catalog displaced newer snapshot: %v, %v", winner, err)
	}
}

func TestDailySnapshotConcurrentFirstVisits(t *testing.T) {
	pool := database(t)
	viewer := user(t, pool)
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	start := make(chan struct{})
	type result struct {
		picks [][]uuid.UUID
		err   error
	}
	const clients = 8
	results := make(chan result, clients)
	for i := range clients {
		go func() {
			// Different incoming play counts would produce different picks.
			songs := sample(100)
			songs[i].plays = 100
			a, g := affinities(songs, day)
			<-start
			picks, err := dailySnapshot(t.Context(), pool, viewer, day, songs, a, g)
			results <- result{picks, err}
		}()
	}
	close(start)
	var first [][]uuid.UUID
	for range clients {
		r := <-results
		if r.err != nil || len(r.picks) != 3 {
			t.Errorf("first visit: %v %v", r.picks, r.err)
			continue
		}
		if first == nil {
			first = r.picks
		}
		if !reflect.DeepEqual(r.picks, first) {
			t.Error("concurrent listeners saw different mixes")
		}
	}
}
