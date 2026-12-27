package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
)

// Every Replay number comes from one count of the window's plays per track.
// The breakdowns must agree with each other on what they count, and rows that
// tie on everything shown must keep one order.
func TestReplayBreakdownsShareOneCount(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	// Activity is counted by the day of the database's time zone.
	cfg := pool.Config().Copy()
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	lib := library.NewStore(pool)
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	first, second := pageArtist(t, ctx, pool, "First"), pageArtist(t, ctx, pool, "Second")
	twins := []uuid.UUID{redteamAlbum(t, ctx, pool, "", nil), redteamAlbum(t, ctx, pool, "", nil)}
	title := "Twin " + uuid.NewString()
	mustExec(t, pool, `UPDATE albums SET title=$3, album_artist_id=CASE id WHEN $1 THEN $4::uuid ELSE $5::uuid END WHERE id IN ($1,$2)`,
		twins[0], twins[1], title, first, second)
	mixed, remoteOnly := redteamAlbum(t, ctx, pool, "", nil), redteamAlbum(t, ctx, pool, "", nil)

	song := func(album *uuid.UUID, artists ...uuid.UUID) uuid.UUID {
		id := redteamTrack(t, ctx, pool, nil, album)
		credit(t, ctx, pool, id, artists...)
		return id
	}
	remote := func(album uuid.UUID, tidalAlbum string) uuid.UUID {
		id := song(&album, second)
		mustExec(t, pool, `UPDATE tracks SET source='tidal', external_id=$2, library_visible=FALSE,
			external_meta=JSONB_BUILD_OBJECT('album_id', $3::text) WHERE id=$1`, id, uuid.NewString(), tidalAlbum)
		return id
	}
	a, b := song(&twins[0], first), song(&twins[1], second)
	mustExec(t, pool, `UPDATE tracks SET title='Same title', genre='Rock' WHERE id IN ($1,$2)`, a, b)
	mustExec(t, pool, `UPDATE tracks SET genre='' WHERE id=$1`, b)
	local, remoteMixed := song(&mixed, first), remote(mixed, "111")
	mustExec(t, pool, `UPDATE tracks SET genre='Jazz' WHERE id IN ($1,$2)`, local, remoteMixed)
	// Deliberately reverse title and id order for a pair tied on plays.
	mustExec(t, pool, `UPDATE tracks SET title=CASE WHEN id=LEAST($1::uuid,$2::uuid) THEN 'Z' ELSE 'A' END
		WHERE id IN ($1,$2)`, local, remoteMixed)
	remotes := []uuid.UUID{remote(remoteOnly, ""), remote(remoteOnly, "222")}
	linked := song(nil, first)
	mustExec(t, pool, `UPDATE tracks SET linked_to=$2, library_visible=FALSE WHERE id=$1`, linked, a)
	deleted, private := song(nil, first), redteamTrack(t, ctx, pool, &other, nil)
	credit(t, ctx, pool, private, second)
	mustExec(t, pool, `UPDATE tracks SET deleted_at=NOW() WHERE id=$1`, deleted)

	play := func(track uuid.UUID, at string, completion any) {
		mustExec(t, pool, `INSERT INTO play_history(user_id,track_id,played_at,completion) VALUES($1,$2,$3::timestamptz,$4)`, viewer, track, at, completion)
	}
	for _, id := range []uuid.UUID{a, b} {
		for _, at := range []string{"2024-02-29 23:59:59+00", "2024-03-01 00:00:00+00", "2024-03-02 12:00:00+00"} {
			play(id, at, 0.25)
		}
	}
	play(local, "2024-03-02 13:00:00+00", nil)
	play(remoteMixed, "2024-03-02 13:00:00+00", 0.0005)
	play(remotes[0], "2024-03-04 00:00:00+00", 0.0005)
	play(remotes[1], "2024-03-04 00:00:00+00", 1)
	play(linked, "2024-03-04 01:00:00+00", 0.5)
	// Neither the newest nor an older year qualifies on these plays alone.
	for _, id := range []uuid.UUID{deleted, private} {
		play(id, "2025-01-02 12:00:00+00", 1)
		play(id, "2024-03-03 00:00:00+00", 1)
		play(id, "2021-12-31 23:59:59+00", 1)
	}
	play(a, "2019-01-01 00:00:00+00", 1)

	from := time.Date(2024, 3, 1, 1, 0, 0, 0, time.FixedZone("", 3600)) // midnight UTC
	to := time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC)
	data, err := lib.ReplayStats(ctx, library.ReplayStatsParams{ViewerID: viewer, From: &from, To: &to})
	if err != nil {
		t.Fatal(err)
	}
	// 4 quarters + 1 whole + 2 half-milliseconds + 1 whole + 1 half.
	if s := data.Summary; s.TotalPlays != 9 || s.UniqueTracks != 7 || s.UniqueArtists != 2 || s.TotalMs != 3501 {
		t.Fatalf("summary = %+v", s)
	}
	if data.Summary.HeadlineArtist == nil || data.Summary.HeadlineArtist.ID != second || data.Summary.HeadlineArtist.Plays != 5 ||
		len(data.TopArtists) != 2 || data.TopArtists[1].ID != first || data.TopArtists[1].Plays != 4 {
		t.Fatalf("artists = %+v, headline %+v", data.TopArtists, data.Summary.HeadlineArtist)
	}
	byID := func(ids ...uuid.UUID) []uuid.UUID {
		slices.SortFunc(ids, func(x, y uuid.UUID) int { return strings.Compare(x.String(), y.String()) })
		return ids
	}
	if got := data.TopTracks; len(got) != 7 || !slices.Equal([]uuid.UUID{got[0].ID, got[1].ID}, byID(a, b)) || got[0].Plays != 2 || got[2].Plays != 1 {
		t.Fatalf("tracks = %+v", got)
	}
	albums := data.TopAlbums
	if len(albums) != 4 || albums[0].Plays != 2 || albums[3].Plays != 2 {
		t.Fatalf("albums = %+v", albums)
	}
	var tied []uuid.UUID
	for _, al := range albums {
		want := library.ReplayAlbum{ID: al.ID, Title: al.Title, Source: "local", Plays: 2}
		switch al.ID {
		case remoteOnly:
			want.Source, want.SourceAlbumID = "tidal", "222"
		case twins[0]:
			want.Artist = artistName(t, ctx, pool, first)
			tied = append(tied, al.ID)
		case twins[1]:
			want.Artist = artistName(t, ctx, pool, second)
			tied = append(tied, al.ID)
		}
		if al != want {
			t.Fatalf("album = %+v, want %+v", al, want)
		}
	}
	if !slices.Equal(tied, byID(twins...)) {
		t.Fatalf("tied albums = %v", tied)
	}
	if want := []library.ReplayGenreSlice{{Genre: "Jazz", Plays: 2}, {Genre: "Rock", Plays: 2}}; !reflect.DeepEqual(data.TopGenres, want) {
		t.Fatalf("genres = %+v", data.TopGenres)
	}
	days := map[string]int{}
	for _, bucket := range data.Activity {
		days[bucket.BucketStart.UTC().Format(time.DateOnly)] = bucket.Plays
	}
	if want := map[string]int{"2024-03-01": 2, "2024-03-02": 4, "2024-03-04": 3}; data.Bucket != library.BucketDay || !reflect.DeepEqual(days, want) {
		t.Fatalf("activity by %s = %v", data.Bucket, days)
	}
	if !slices.Equal(data.AvailableYears, []int{2024, 2019}) {
		t.Fatalf("years = %v", data.AvailableYears)
	}

	// The share card and the generated playlist rank the same plays.
	card, err := lib.ReplayTrackStats(ctx, library.ReplayStatsParams{ViewerID: viewer, From: &from, To: &to})
	if err != nil || card.Summary.TotalPlays != 9 || card.Summary.TotalMs != 3501 || !reflect.DeepEqual(card.TopTracks, data.TopTracks) {
		t.Fatalf("card = %+v, %v", card, err)
	}
	ids, err := lib.ReplayTopTrackIDs(ctx, library.ReplayStatsParams{ViewerID: viewer, From: &from, To: &to}, 0)
	want := append(byID(a, b), byID(local, remoteMixed, remotes[0], remotes[1], linked)...)
	if err != nil || !slices.Equal(ids, want) {
		t.Fatalf("ranked ids = %v, %v, want %v", ids, err, want)
	}
	for i, track := range data.TopTracks {
		if track.ID != ids[i] {
			t.Errorf("Replay track %d = %s, playlist has %s", i, track.ID, ids[i])
		}
	}
	all, err := lib.ReplayStats(ctx, library.ReplayStatsParams{ViewerID: viewer})
	if err != nil || all.Summary.TotalPlays != 12 || all.Bucket != library.BucketMonth || len(all.Activity) != 3 {
		t.Fatalf("all time = %+v, %v", all, err)
	}
}

// The listening time is added up in millionths where it can be. It must equal
// the plain sum over the plays, whatever their completion.
func TestReplayListeningTimeIsExact(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer := redteamUser(t, ctx, pool)
	for range 2 {
		track := redteamTrack(t, ctx, pool, nil, nil)
		mustExec(t, pool, `UPDATE tracks SET duration_ms=2147483647 WHERE id=$1`, track)
		mustExec(t, pool, `INSERT INTO play_history(user_id,track_id,completion)
			SELECT $1::uuid, $2::uuid, c FROM UNNEST('{NULL,0,0.0000001234567,0.01234567,0.09999999,0.1,0.1234565,0.33333334,0.7654321,0.99999997,1,1.5}'::real[]) c
			UNION ALL
			SELECT $1, $2, random() FROM generate_series(1, 500)`, viewer, track)
	}
	var want int64
	if err := pool.QueryRow(ctx, `SELECT SUM(t.duration_ms::bigint * COALESCE(ph.completion, 1.0)::numeric)::bigint
		FROM play_history ph JOIN tracks t ON t.id = ph.track_id WHERE ph.user_id = $1`, viewer).Scan(&want); err != nil {
		t.Fatal(err)
	}
	card, err := library.NewStore(pool).ReplayTrackStats(ctx, library.ReplayStatsParams{ViewerID: viewer})
	if err != nil || card.Summary.TotalMs != want {
		t.Fatalf("listening time = %d, %v, want %d", card.Summary.TotalMs, err, want)
	}
}

type sqlRecorder struct{ queries []pgx.TraceQueryStartData }

func (r *sqlRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.queries = append(r.queries, data)
	return ctx
}

func (*sqlRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A deleted track hands its plays to a linked copy. When that happens between
// two queries of one Replay, the top tracks must still match the totals.
func TestReplayDuringDeletion(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	loads := map[string]func(*library.Store, context.Context, library.ReplayStatsParams) (*library.ReplayData, error){
		"page": (*library.Store).ReplayStats, "card": (*library.Store).ReplayTrackStats,
	}
	for name, load := range loads {
		for _, how := range []string{`DELETE FROM tracks WHERE id=$1`, `UPDATE tracks SET deleted_at=NOW() WHERE id=$1`} {
			viewer, shown, copied := redteamUser(t, ctx, pool), redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, nil, nil)
			mustExec(t, pool, `UPDATE tracks SET linked_to=$2, library_visible=FALSE WHERE id=$1`, copied, shown)
			mustExec(t, pool, `INSERT INTO play_history(user_id,track_id) VALUES($1,$2)`, viewer, shown)
			cfg := pool.Config().Copy()
			cfg.ConnConfig.Tracer = &afterFirstQuery{do: func() { mustExec(t, pool, how, shown) }}
			traced, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			data, err := load(library.NewStore(traced), ctx, library.ReplayStatsParams{ViewerID: viewer})
			traced.Close()
			if err != nil || data.Summary.TotalPlays != 1 || len(data.TopTracks) != 1 || data.TopTracks[0].ID != shown {
				t.Errorf("%s during %q = %+v, %v", name, how, data, err)
			}
			var plays int
			if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM play_history WHERE track_id=$1`, copied).Scan(&plays); err != nil || plays != 1 {
				t.Fatalf("the copy got %d plays, %v", plays, err)
			}
		}
	}
}

type afterFirstQuery struct {
	do   func()
	once sync.Once
}

func (*afterFirstQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (a *afterFirstQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	a.once.Do(a.do)
}

// Postgres may swap a prepared statement's plan for a generic one after five
// runs. Replay must read the history the same way under both: twice (per
// track, per bucket), as a range of the (user_id, played_at) index. It must
// look up a few played tracks one by one, and read the library once for many.
func TestReplayReadsHistoryTwiceUnderEveryPlan(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	track := redteamTrack(t, ctx, pool, nil, nil)
	mustExec(t, pool, `INSERT INTO play_history(user_id,track_id) VALUES($1,$2)`, viewer, track)
	recorder := &sqlRecorder{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = recorder
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	from := time.Now().Add(-time.Hour)
	if _, err := library.NewStore(traced).ReplayStats(ctx, library.ReplayStatsParams{ViewerID: viewer, From: &from}); err != nil {
		t.Fatal(err)
	}

	const songs = 400
	for i, plan := range []string{"force_custom_plan", "force_generic_plan", "force_custom_plan", "force_generic_plan"} {
		played := 5
		if i >= 2 {
			played = songs / 2
		}
		mode := fmt.Sprintf("%d tracks, %s", played, plan)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		// In a table with a few rows every plan costs the same. Give it enough
		// plays, and up-to-date statistics, for the right index to matter.
		if _, err := tx.Exec(ctx, `INSERT INTO play_history(user_id,track_id,played_at)
			SELECT $1,$2,NOW()-n*INTERVAL '1 hour' FROM generate_series(1,5000) n`, other, track); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			WITH song AS (
			  INSERT INTO tracks(title,duration_ms,file_path,file_size,format,audio_sha256)
			  SELECT 'Song',1000,'/music/'||n||'.mp3',1,'mp3',uuid_send(gen_random_uuid()) FROM generate_series(1,$2) n RETURNING id)
			INSERT INTO play_history(user_id,track_id) SELECT $1,id FROM song LIMIT $3`, viewer, songs, played); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `ANALYZE play_history, tracks`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('plan_cache_mode',$1,TRUE), set_config('enable_seqscan','off',TRUE)`, plan); err != nil {
			t.Fatal(err)
		}
		windowReads, yearProbes := 0, 0
		for _, q := range recorder.queries {
			if !strings.Contains(q.SQL, "play_history") {
				continue
			}
			// EXECUTE, to get the plan that mode picks. ANALYZE, because a plan
			// that has not run leaves out the subquery of the year recursion.
			if _, err := tx.Exec(ctx, "PREPARE replay AS "+q.SQL); err != nil {
				t.Fatal(err)
			}
			params := make([]string, len(q.Args))
			for j := range params {
				params[j] = fmt.Sprintf("$%d", j+1)
			}
			var plan []map[string]any
			if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE replay("+strings.Join(params, ",")+")",
				append([]any{pgx.QueryExecModeSimpleProtocol}, q.Args...)...).Scan(&plan); err != nil {
				t.Fatalf("%s: %v\n%s", mode, err, q.SQL)
			}
			if _, err := tx.Exec(ctx, "DEALLOCATE replay"); err != nil {
				t.Fatal(err)
			}
			var walk func(node map[string]any, parent any)
			walk = func(node map[string]any, parent any) {
				cond, _ := node["Index Cond"].(string)
				if strings.Contains(cond, "user_id") && node["Index Name"] == "play_history_user_time_idx" {
					switch {
					case strings.Contains(cond, "played_at >=") && strings.Contains(cond, "played_at <"):
						windowReads++
					case parent == "Limit":
						yearProbes++
					default:
						t.Errorf("%s reads all of the viewer's history: %v", mode, node)
					}
				} else if node["Relation Name"] == "play_history" && node["Node Type"] != "Bitmap Heap Scan" {
					out, _ := json.Marshal(node)
					t.Errorf("%s reads play_history without the window: %s", mode, out)
				}
				if table := node["Relation Name"]; table == "tracks" || table == "track_artists" {
					loops, rows := node["Actual Loops"].(float64), node["Actual Rows"].(float64)
					if played < 50 && loops*rows > 50 || played >= 50 && loops > 50 {
						t.Errorf("%s: %s read %v times for %v rows", mode, table, loops, rows)
					}
				}
				children, _ := node["Plans"].([]any)
				for _, child := range children {
					walk(child.(map[string]any), node["Node Type"])
				}
			}
			walk(plan[0]["Plan"].(map[string]any), nil)
		}
		if windowReads != 2 || yearProbes != 2 {
			t.Errorf("%s: %d window reads and %d year probes, want 2 and 2", mode, windowReads, yearProbes)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}
