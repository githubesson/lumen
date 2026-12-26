package discovery

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// rowCounter adds up the rows that queries return.
type rowCounter struct{ rows atomic.Int64 }

func (*rowCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (c *rowCounter) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	c.rows.Add(data.CommandTag.RowsAffected())
}

// Once the day's mixes are saved, Home works out Release Radar from the recent
// songs alone. It must find what the whole catalog would give, by the same
// rules for credits, ownership and dates. Other listeners' songs and big imports
// must not make it read much more.
func TestSavedHomeNeedsOnlyRecentSongs(t *testing.T) {
	db := database(t)
	ctx := t.Context()
	viewer, other := user(t, db), user(t, db)
	day := time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)
	artist := func() uuid.UUID {
		id := uuid.New()
		exec(t, db, `INSERT INTO artists (id,name) VALUES ($1,$2)`, id, "Artist "+id.String())
		t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM artists WHERE id=$1", id) })
		return id
	}
	album := func(by *uuid.UUID, year int, released string) uuid.UUID {
		id := uuid.New()
		var tidalID *string
		if released != "" {
			name := "album-" + id.String()
			tidalID = &name
			exec(t, db, `INSERT INTO tidal_albums (tidal_id,title,release_date) VALUES ($1,$1,$2)`, name, released)
			t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM tidal_albums WHERE tidal_id=$1", name) })
		}
		exec(t, db, `INSERT INTO albums (id,title,album_artist_id,release_year,tidal_album_id) VALUES ($1,$2,$3,NULLIF($4,0),$5)`, id, id.String(), by, year, tidalID)
		t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM albums WHERE id=$1", id) })
		return id
	}
	add := func(owner uuid.UUID, album *uuid.UUID, year int, added time.Time, credits ...uuid.UUID) uuid.UUID {
		id := uuid.New()
		exec(t, db, `INSERT INTO tracks (id,owner_id,album_id,title,duration_ms,file_path,file_size,format,audio_sha256,year,created_at)
			VALUES ($1,$2,$3,'Track',200000,'/music/title.mp3',100,'mp3',uuid_send($1),NULLIF($4,0),$5)`, id, owner, album, year, added)
		t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM tracks WHERE id=$1", id) })
		for i, artist := range credits {
			exec(t, db, `INSERT INTO track_artists (track_id,artist_id,position) VALUES ($1,$2,$3)`, id, artist, i)
		}
		return id
	}
	remote := func(id uuid.UUID, release string) {
		exec(t, db, `UPDATE tracks SET source='tidal',external_id=$2,library_visible=FALSE,external_meta=JSONB_BUILD_OBJECT('album_id',$3::text) WHERE id=$1`, id, uuid.NewString(), release)
	}
	// addCopies clones a song with its credits. Each copy is a second older.
	addCopies := func(id uuid.UUID, n int) (copies []uuid.UUID) {
		rows, err := db.Query(ctx, `
			WITH copy AS (
			  INSERT INTO tracks (title,duration_ms,file_path,file_size,format,owner_id,year,source,library_visible,external_meta,external_id,audio_sha256,created_at)
			  SELECT title,duration_ms,file_path,file_size,format,owner_id,year,source,library_visible,external_meta,
			         CASE WHEN source='tidal' THEN gen_random_uuid()::text ELSE '' END, uuid_send(gen_random_uuid()), created_at-n*INTERVAL '1 second'
			    FROM tracks, generate_series(1,$2) n WHERE id=$1
			  RETURNING id,created_at),
			credits AS (
			  INSERT INTO track_artists (track_id,artist_id,position)
			  SELECT copy.id,ta.artist_id,ta.position FROM copy, track_artists ta WHERE ta.track_id=$1)
			SELECT id FROM copy ORDER BY created_at DESC`, id, n)
		if err == nil {
			copies, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM tracks WHERE id=ANY($1)", copies) })
		return copies
	}
	like := func(user, id uuid.UUID) {
		exec(t, db, `INSERT INTO user_track_stats (user_id,track_id,favorited) VALUES ($1,$2,TRUE)`, user, id)
	}
	old, recent := day.AddDate(-1, 0, 0), day.AddDate(0, 0, -3)

	// Artists the viewer knows, from a first credit or an uncredited album.
	known, uncredited := artist(), artist()
	like(viewer, add(viewer, nil, 2001, old, known, artist()))
	knownAlbum := album(&uncredited, 2002, "")
	like(viewer, add(viewer, &knownAlbum, 0, old))
	// Artists they don't know: a guest credit, someone else's taste, a play of
	// a song that is gone, and an upload that stays private to another user.
	guest, theirs, gone, private := artist(), artist(), artist(), artist()
	like(viewer, add(viewer, nil, 2001, old, known, guest))
	like(other, add(viewer, nil, 2001, old, theirs))
	deleted := add(viewer, nil, 2001, old, gone)
	like(viewer, deleted)
	exec(t, db, `UPDATE tracks SET deleted_at=NOW() WHERE id=$1`, deleted)
	like(viewer, add(other, nil, 2001, old, private))
	addCopies(add(viewer, nil, 2001, old), 300)

	thisYear := album(&uncredited, 2026, "")
	additions := []uuid.UUID{
		add(viewer, nil, 2026, recent, known),
		add(viewer, &thisYear, 0, recent.Add(time.Hour)),
		add(viewer, nil, 2026, day.AddDate(0, 0, -27), known),
	}
	for _, stranger := range []uuid.UUID{guest, theirs, gone, private} {
		add(viewer, nil, 2026, recent, stranger)
	}
	add(viewer, nil, 2025, recent, known)
	add(viewer, nil, 2026, day.AddDate(0, 0, -27).Add(-time.Second), known)
	add(viewer, nil, 2026, day.AddDate(0, 0, 1), known)
	addCopies(add(other, nil, 2026, recent, known), 300)

	counter := &rowCounter{}
	cfg := db.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	check := func(what string, limit int64, want ...uuid.UUID) {
		t.Helper()
		songs, err := catalog(ctx, db, viewer, uuid.Nil)
		if err != nil {
			t.Fatal(err)
		}
		artists, _ := affinities(songs, day)
		full := releaseRadar(songs, artists, day)
		if _, _, err := Home(ctx, db, viewer, day); err != nil {
			t.Fatal(err)
		}
		counter.rows.Store(0)
		daily, radar, err := Home(ctx, traced, viewer, day)
		if err != nil || len(daily) != 3 {
			t.Fatalf("%s: saved mixes: %v, %v", what, daily, err)
		}
		var ids []uuid.UUID
		for _, tr := range radar.Tracks {
			ids = append(ids, tr.ID)
		}
		if !slices.Equal(ids, full.ids) || radar.Subtitle != full.subtitle {
			t.Errorf("%s: radar %v (%s), whole catalog %v (%s)", what, ids, radar.Subtitle, full.ids, full.subtitle)
		}
		byID := func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) }
		slices.SortFunc(ids, byID)
		slices.SortFunc(want, byID)
		if !slices.Equal(ids, want) {
			t.Errorf("%s: radar %v, want %v", what, ids, want)
		}
		if n := counter.rows.Load(); n > limit {
			t.Errorf("%s: read %d rows from a catalog of %d songs", what, n, len(songs))
		}
	}
	check("additions", 150, additions...)

	// Dated releases replace the additions.
	out, edge := album(&known, 0, "2026-03-20"), album(&known, 0, "2026-02-21")
	releases := []uuid.UUID{add(viewer, &out, 0, old, known), add(viewer, &edge, 0, old, known)}
	for _, date := range []string{"2026-02-20", "2026-03-21", "2026", "2026-03-99"} {
		missed := album(&known, 0, date)
		add(viewer, &missed, 2026, recent, known)
	}
	exec(t, db, `INSERT INTO tidal_albums (tidal_id,title,release_date) VALUES ('streamed','Streamed','2026-03-10')`)
	t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM tidal_albums WHERE tidal_id='streamed'") })
	played, unplayed := add(viewer, nil, 0, recent, guest), add(viewer, nil, 0, recent, known)
	remote(played, "streamed")
	remote(unplayed, "streamed")
	like(viewer, played)
	theirStream := add(viewer, nil, 0, recent, known)
	remote(theirStream, "streamed")
	exec(t, db, `INSERT INTO user_track_stats (user_id,track_id,play_count) SELECT $1,UNNEST($2::uuid[]),1`, other, addCopies(theirStream, 300))
	check("releases", 150, append(releases, played)...)

	// Without a release, additions are back. One is by an artist with more
	// songs than are worth checking one by one for a play.
	exec(t, db, `UPDATE tidal_albums SET release_date='2026-01-01' WHERE release_date IN ('2026-03-20','2026-02-21','2026-03-10')`)
	exec(t, db, `DELETE FROM user_track_stats WHERE track_id=$1`, played)
	prolific := artist()
	addCopies(add(viewer, nil, 2001, old, prolific), 500)
	like(viewer, add(viewer, nil, 2001, old, prolific))
	check("prolific artist", 150, append(additions, add(viewer, nil, 2026, recent, prolific))...)
	// It took a pass over the library, which needs a turn.
	for range cap(ranking) {
		ranking <- struct{}{}
	}
	brief, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, _, err := Home(brief, db, viewer, day); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("prolific artist: checked every song one by one: %v", err)
	}
	for range cap(ranking) {
		<-ranking
	}

	// More recent songs than are worth looking up one by one. All of them
	// count, and they are read once: a second read would take 800 rows.
	newest := add(viewer, nil, 2026, day, known, guest)
	byAge := append([]uuid.UUID{newest}, addCopies(newest, 399)...)
	check("big import", 700, byAge[:pageSize]...)
}

// Everyone's mixes expire at midnight. Listeners beyond the first few wait
// before they load a catalog, and saved mixes never wait.
func TestRankingWaitsForATurn(t *testing.T) {
	db := database(t)
	ctx := t.Context()
	viewer, second := user(t, db), user(t, db)
	id := uuid.New()
	exec(t, db, `INSERT INTO tracks (id,title,duration_ms,file_path,file_size,format,audio_sha256)
		VALUES ($1,'Track',200000,'/music/title.mp3',100,'mp3',uuid_send($1))`, id)
	t.Cleanup(func() { db.Exec(context.Background(), "DELETE FROM tracks WHERE id=$1", id) })
	day := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	saved, _, err := Home(ctx, db, viewer, day)
	if err != nil || len(saved) == 0 {
		t.Fatalf("first visit: %v, %v", saved, err)
	}
	if len(ranking) != 0 {
		t.Fatal("a finished visit kept its turn")
	}

	for range cap(ranking) {
		ranking <- struct{}{}
	}
	if again, _, err := Home(ctx, db, viewer, day); err != nil || !reflect.DeepEqual(again, saved) {
		t.Errorf("saved mixes waited for a turn: %v", err)
	}
	brief, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, _, err := Home(brief, db, second, day); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("first visit did not wait: %v", err)
	}
	brief, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := Radio(brief, db, second, Seed{ID: id}, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("radio did not wait: %v", err)
	}
	<-ranking
	if mixes, _, err := Home(ctx, db, second, day); err != nil || len(mixes) == 0 {
		t.Errorf("first visit after waiting: %v, %v", mixes, err)
	}
	for range cap(ranking) - 1 {
		<-ranking
	}
}
