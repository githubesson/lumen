package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/users"
)

type countedRequest func(method, path string, body any, status int, budget int64) []byte

// Count the entire request, including authentication and transaction control.
// Fixture setup and assertions use the original pool.
func countedAPI(t *testing.T, pool *pgxpool.Pool, user uuid.UUID) (*library.Store, countedRequest) {
	t.Helper()
	return countedAPIWithTIDAL(t, pool, user, tidal.NewClient(tidal.Config{}))
}

func countedAPIWithTIDAL(t *testing.T, pool *pgxpool.Pool, user uuid.UUID, client *tidal.Client) (*library.Store, countedRequest) {
	t.Helper()
	counter := &readQueryCounter{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	sessions := auth.NewSessionStore(traced, "session", false, time.Hour)
	token, _, err := sessions.Create(t.Context(), user, httptest.NewRequest("GET", "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	lib := library.NewStore(traced)
	router := httpapi.NewRouter(httpapi.Deps{
		DB: traced, Sessions: sessions, Library: lib, Users: users.NewStore(traced),
		Playlists: playlists.NewStore(traced), TIDAL: client, CoverSignKey: []byte("test"),
	})
	return lib, func(method, path string, body any, status int, budget int64) []byte {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, "/api"+path, &buf)
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		rec := httptest.NewRecorder()
		counter.queries.Store(0)
		router.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, status, rec.Body)
		}
		n := counter.queries.Load()
		t.Logf("%s %s: %d queries", method, path, n)
		if budget > 0 && n > budget {
			t.Errorf("%s %s used %d queries, want at most %d", method, path, n, budget)
		}
		return rec.Body.Bytes()
	}
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestPlaylistBatchRequests(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	editor, owner := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	lib, request := countedAPI(t, pool, editor)
	pl := playlists.NewStore(pool)
	p, err := pl.Create(ctx, owner, "mixed", "desc", playlists.VisibilityCollaborative)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pl.Delete(ctx, p.ID) })
	base := "/playlists/" + p.ID.String()
	if err := pl.InviteCollaborator(ctx, p.ID, editor, playlists.RoleEditor); err != nil {
		t.Fatal(err)
	}
	request("GET", base, nil, 404, 2)
	if err := pl.SetCollaboratorStatus(ctx, p.ID, editor, playlists.StatusAccepted); err != nil {
		t.Fatal(err)
	}
	var info struct {
		Role        string `json:"effective_role"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(request("GET", base, nil, 200, 2), &info); err != nil || info.Role != "editor" || info.Description != "desc" {
		t.Fatalf("shared playlist = %+v, %v", info, err)
	}
	request("DELETE", base, nil, 403, 2)
	private := redteamTrack(t, ctx, pool, &owner, nil)
	own := redteamTrack(t, ctx, pool, &editor, nil)
	shown := redteamTrack(t, ctx, pool, nil, nil)
	linked := redteamTrack(t, ctx, pool, nil, nil)
	deleted := redteamTrack(t, ctx, pool, nil, nil)
	mustExec(t, pool, `UPDATE tracks SET deleted_at=now() WHERE id=$1`, deleted)
	mustExec(t, pool, `UPDATE tracks SET linked_to=$2,library_visible=false WHERE id=$1`, linked, shown)
	remote, saved := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, nil, nil)
	tid := uuid.NewString()
	mustExec(t, pool, `UPDATE tracks SET source='tidal',external_id=$2,library_visible=false WHERE id=$1`, remote, tid)
	mustExec(t, pool, `INSERT INTO tidal_downloads(tidal_id,status,local_track_id) VALUES($1,'existing',$2)`, tid, saved)
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tidal_downloads WHERE tidal_id=$1`, tid) })
	if err := pl.AddTracks(ctx, p.ID, []uuid.UUID{deleted, private}, owner); err != nil {
		t.Fatal(err)
	}
	body := func(ids ...string) any { return map[string][]string{"track_ids": ids} }
	// The first error in request order wins. Failed adds must leave no prefix.
	request("POST", base+"/tracks", body(own.String(), private.String(), "bad"), 404, 0)
	request("POST", base+"/tracks", body("bad", private.String()), 400, 0)
	request("POST", base+"/tracks", body(deleted.String()), 404, 0)
	request("PUT", base+"/order", body("tidal:"+uuid.NewString()), 404, 0)

	ids := []string{"LOCAL%3A" + linked.String(), "tidal:" + tid, own.String(), remote.String(), saved.String()}
	order := []string{own.String(), saved.String(), shown.String(), "tidal:" + tid, remote.String()}
	for range 50 {
		ids = append(ids, shown.String())
		order = append(order, shown.String())
	}
	request("POST", base+"/tracks", body(ids...), 204, 8)
	request("PUT", base+"/order", body(order[:len(order)-1]...), 400, 0)
	// Reorder compares the actual IDs, unlike adds which follow links.
	request("PUT", base+"/order", body(ids...), 400, 0)
	request("PUT", base+"/order", body(order...), 204, 12)
	check := func(wantIDs []uuid.UUID, wantOrigins []string) {
		t.Helper()
		var gotIDs []uuid.UUID
		var origins []string
		var positions []int32
		if err := pool.QueryRow(ctx, `SELECT array_agg(track_id ORDER BY position),
			array_agg(COALESCE(tidal_origin,'') ORDER BY position), array_agg(position ORDER BY position)
			FROM playlist_tracks WHERE playlist_id=$1`, p.ID).Scan(&gotIDs, &origins, &positions); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(gotIDs, wantIDs) || !slices.Equal(origins, wantOrigins) {
			t.Fatalf("entries = %v, origins = %v", gotIDs, origins)
		}
		for i, pos := range positions {
			if int(pos) != i {
				t.Fatalf("position %d = %d", i, pos)
			}
		}
	}
	wantIDs := append([]uuid.UUID{deleted, private, own, saved, shown, saved, saved}, slices.Repeat([]uuid.UUID{shown}, 50)...)
	wantOrigins := append([]string{"", "", "", tid, "", tid, ""}, make([]string, 50)...)
	check(wantIDs, wantOrigins)
	// A missing file means both spellings fall back to the remote row.
	lib.PlayableRoots = func(context.Context) []string { return nil }
	request("POST", base+"/tracks", body(remote.String(), "tidal:"+tid), 204, 8)
	check(append(wantIDs, remote, remote), append(wantOrigins, tid, tid))
	mustExec(t, pool, `UPDATE playlists SET visibility='private' WHERE id=$1`, p.ID)
	request("GET", base, nil, 404, 2)
	request("POST", base+"/tracks", body(shown.String()), 404, 2)
}

func privatePlaylist(t *testing.T, pool *pgxpool.Pool, user uuid.UUID) uuid.UUID {
	t.Helper()
	pl := playlists.NewStore(pool)
	p, err := pl.Create(t.Context(), user, t.Name(), "", playlists.VisibilityPrivate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pl.Delete(context.Background(), p.ID) })
	return p.ID
}

func TestPlaylistLookupFailureOrder(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	user := redteamUser(t, ctx, pool)
	pid := privatePlaylist(t, pool, user)

	// Break TIDAL lookups only on the request connections. A later database
	// error must not mask a missing track earlier in the request.
	cfg := pool.Config()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "CREATE TEMP TABLE tidal_downloads (tidal_id text)")
		return err
	}
	broken, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(broken.Close)
	_, request := countedAPI(t, broken, user)
	path := "/playlists/" + pid.String() + "/tracks"
	missing := uuid.NewString()
	request("POST", path, map[string][]string{"track_ids": {"tidal:1", missing}}, 500, 0)
	request("POST", path, map[string][]string{"track_ids": {missing, "tidal:1"}}, 404, 0)
}

func TestPlaylistRefreshAfterTIDALFetch(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	user := redteamUser(t, ctx, pool)
	pid := privatePlaylist(t, pool, user)
	local := redteamTrack(t, ctx, pool, nil, nil)
	remote := redteamTrack(t, ctx, pool, nil, nil)
	saved := redteamTrack(t, ctx, pool, nil, nil)
	tid := uuid.NewString()
	mustExec(t, pool, `UPDATE tracks SET source='tidal', external_id=$2 WHERE id=$1`, remote, tid)
	base := time.Now().UnixMicro()
	first, second := fmt.Sprint(base), fmt.Sprint(base+1)
	t.Cleanup(func() {
		pool.Exec(ctx, `DELETE FROM tidal_downloads WHERE tidal_id=$1`, tid)
		pool.Exec(ctx, `DELETE FROM tracks WHERE source='tidal' AND external_id IN ($1,$2)`, first, second)
	})
	// Change the next reference while the handler is waiting for the proxy.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		var err error
		switch id {
		case second:
			_, err = pool.Exec(ctx, `UPDATE tracks SET deleted_at=now() WHERE id=$1`, local)
		case first:
			_, err = pool.Exec(ctx, `INSERT INTO tidal_downloads(tidal_id,status,local_track_id) VALUES($1,'existing',$2)`, tid, saved)
		default:
			err = fmt.Errorf("unexpected fetch of %q", id)
		}
		if err != nil {
			t.Error(err)
			http.Error(w, "fixture failed", 500)
			return
		}
		fmt.Fprintf(w, `{"data":{"id":%s,"title":"Fetched track"}}`, id)
	}))
	defer proxy.Close()
	_, request := countedAPIWithTIDAL(t, pool, user, tidal.NewClient(tidal.Config{HifiAPIURL: proxy.URL}))
	path := "/playlists/" + pid.String() + "/tracks"
	request("POST", path, map[string][]string{"track_ids": {"tidal:" + first, "tidal:" + first, "tidal:" + tid, remote.String()}}, 204, 14)
	var ids []uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT array_agg(track_id ORDER BY position) FROM playlist_tracks WHERE playlist_id=$1`, pid).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 4 || ids[0] != ids[1] || ids[2] != saved || ids[3] != saved {
		t.Errorf("got %v, want the fetched track twice followed by two copies of %s", ids, saved)
	}
	request("POST", path, map[string][]string{"track_ids": {"tidal:" + second, local.String()}}, 404, 9)
}

func TestLocalSoftDeleteLocksPlaylistForReorder(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	user := redteamUser(t, ctx, pool)
	track := redteamTrack(t, ctx, pool, nil, nil)
	pid := privatePlaylist(t, pool, user)
	if err := playlists.NewStore(pool).AddTracks(ctx, pid, []uuid.UUID{track}, user); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE tracks SET deleted_at=now() WHERE id=$1`, track); err != nil {
		t.Fatal(err)
	}
	// Probe the same playlist lock as ReplaceOrder without a timing race.
	var unlocked bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM playlists WHERE id=$1 FOR UPDATE SKIP LOCKED)`, pid).Scan(&unlocked); err != nil {
		t.Fatal(err)
	}
	if unlocked {
		t.Fatal("local soft delete can commit between reorder pruning and its snapshot")
	}
}

func TestPlaylistLocalRequestCost(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer := redteamUser(t, ctx, pool)
	_, request := countedAPI(t, pool, viewer)
	pl := playlists.NewStore(pool)
	p, err := pl.Create(ctx, viewer, "local", "", playlists.VisibilityPrivate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pl.Delete(ctx, p.ID) })
	base := "/playlists/" + p.ID.String()
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = redteamTrack(t, ctx, pool, nil, nil).String()
	}
	body := map[string][]string{"track_ids": ids}
	request("GET", base, nil, 200, 2)
	request("POST", base+"/tracks", body, 204, 7)
	// Swapping the first two tracks must not rewrite unrelated entries.
	lastVersion := func() string {
		t.Helper()
		var version string
		if err := pool.QueryRow(ctx, `SELECT xmin::text FROM playlist_tracks WHERE playlist_id=$1 AND position=99`, p.ID).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	before := lastVersion()
	ids[0], ids[1] = ids[1], ids[0]
	request("PUT", base+"/order", body, 204, 11)
	if lastVersion() != before {
		t.Error("reorder rewrote an untouched track")
	}
	request("GET", "/playlists?track_id="+ids[0], nil, 200, 3)
	tracks, _, err := pl.TracksWithQueue(ctx, p.ID, viewer)
	if err != nil || len(tracks) != len(ids) {
		t.Fatalf("got %d entries, %v", len(tracks), err)
	}
	for i, row := range tracks {
		if row.TrackID.String() != ids[i] || row.AddedBy == nil || *row.AddedBy != viewer || row.Position != i {
			t.Fatalf("entry %d = %+v", i, row)
		}
	}
}

func TestUserPlaylistHandoverRequests(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	admin, owner := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	viewer, editor := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	mustExec(t, pool, `UPDATE users SET role='admin' WHERE id=$1`, admin)
	_, request := countedAPI(t, pool, admin)
	base := "/admin/users/" + owner.String()
	pl := playlists.NewStore(pool)
	var ids []uuid.UUID
	var dispositions []map[string]string
	for i := range 12 {
		p, err := pl.Create(ctx, owner, fmt.Sprint(i), "", playlists.VisibilityCollaborative)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pl.Delete(ctx, p.ID) })
		ids = append(ids, p.ID)
		mustExec(t, pool, `INSERT INTO playlist_collaborators(playlist_id,user_id,role,status,accepted_at)
			VALUES ($1,$2,'editor','pending',NULL)`, p.ID, admin)
		if i > 0 {
			mustExec(t, pool, `INSERT INTO playlist_collaborators(playlist_id,user_id,role,status,accepted_at)
				VALUES($1,$2,'viewer','accepted',now()-interval '1 day')`, p.ID, viewer)
		}
		if i > 1 {
			mustExec(t, pool, `INSERT INTO playlist_collaborators(playlist_id,user_id,role,status,accepted_at)
				VALUES($1,$2,'editor','accepted',now())`, p.ID, editor)
		}
		d := map[string]string{"playlist_id": p.ID.String(), "action": "delete"}
		if i > 0 {
			d["action"] = "transfer"
			d["new_owner_id"] = editor.String()
			if i%2 == 1 {
				d["new_owner_id"] = viewer.String()
			}
		}
		dispositions = append(dispositions, d)
	}
	var preview struct {
		Owned []struct {
			ID   uuid.UUID `json:"playlist_id"`
			Heir string    `json:"suggested_heir_id"`
			Has  bool      `json:"has_collaborators"`
		} `json:"owned_playlists"`
	}
	if err := json.Unmarshal(request("GET", base+"/departure-preview", nil, 200, 3), &preview); err != nil || len(preview.Owned) != len(ids) {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	for i, p := range preview.Owned {
		want := editor.String()
		if i == 0 {
			want = ""
		} else if i == 1 {
			want = viewer.String()
		}
		if p.ID != ids[i] || p.Has != (i > 0) || p.Heir != want {
			t.Fatalf("suggestion %d: %+v", i, p)
		}
	}
	// A stale disposition must never apply to a playlist the target doesn't own.
	unrelated, err := pl.Create(ctx, viewer, "unrelated", "", playlists.VisibilityPrivate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pl.Delete(ctx, unrelated.ID) })
	dispositions = append(dispositions, map[string]string{"playlist_id": unrelated.ID.String(), "action": "delete"})
	request("DELETE", base, map[string]any{"playlist_dispositions": dispositions}, 204, 12)
	if _, err := pl.Get(ctx, unrelated.ID); err != nil {
		t.Fatalf("unrelated playlist: %v", err)
	}
	for i, id := range ids[1:] {
		p, err := pl.Get(ctx, id)
		if err != nil || p.OwnerID.String() != dispositions[i+1]["new_owner_id"] {
			t.Fatalf("transfer %d: %+v, %v", i, p, err)
		}
		cs, err := pl.ListCollaborators(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			if c.UserID == p.OwnerID {
				t.Fatal("owner still listed as collaborator")
			}
		}
	}
}

func TestPlayAndFavoriteRequests(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	_, request := countedAPI(t, pool, viewer)
	track, linked := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, nil, nil)
	own, private := redteamTrack(t, ctx, pool, &viewer, nil), redteamTrack(t, ctx, pool, &other, nil)
	mustExec(t, pool, `UPDATE tracks SET linked_to=$2,library_visible=false WHERE id=$1`, linked, track)
	for _, action := range []string{"/play", "/favorite"} {
		request("POST", "/tracks/"+private.String()+action, nil, 404, 2)
		request("POST", "/tracks/"+linked.String()+action, nil, 204, 3)
	}
	request("POST", "/tracks/"+own.String()+"/play", nil, 204, 3)
	// A mismatched favorite belonging to a different user must not appear.
	mustExec(t, pool, `INSERT INTO user_track_stats(user_id,track_id,favorited) VALUES($1,$2,true)`, other, own)
	var recent []struct {
		ID  uuid.UUID `json:"db_track_id"`
		Fav bool      `json:"favorited"`
	}
	if err := json.Unmarshal(request("GET", "/recent", nil, 200, 2), &recent); err != nil || len(recent) != 2 ||
		recent[0].ID != own || recent[0].Fav || recent[1].ID != track || !recent[1].Fav {
		t.Fatalf("recent = %+v, %v", recent, err)
	}
}

func TestPlayHistoryAtomicity(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer := redteamUser(t, ctx, pool)
	track := redteamTrack(t, ctx, pool, nil, nil)
	lib := library.NewStore(pool)
	if err := lib.SetFavorite(ctx, viewer, track, true); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if err := lib.RecordPlay(ctx, viewer, track, 0.5); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// A rejected history write must also roll back the count and timestamp.
	mustExec(t, pool, `ALTER TABLE play_history ADD CONSTRAINT test_reject_play CHECK (completion <> 0.125) NOT VALID`)
	t.Cleanup(func() { pool.Exec(ctx, `ALTER TABLE play_history DROP CONSTRAINT test_reject_play`) })
	if err := lib.RecordPlay(ctx, viewer, track, 0.125); err == nil {
		t.Fatal("expected history write to fail")
	}
	var correct bool
	if err := pool.QueryRow(ctx, `SELECT s.favorited AND s.play_count=12 AND count(*)=12 AND sum(h.completion)=6
		AND s.last_played_at=max(h.played_at)
		FROM user_track_stats s JOIN play_history h USING(user_id,track_id)
		WHERE s.user_id=$1 AND s.track_id=$2 GROUP BY s.user_id,s.track_id`, viewer, track).Scan(&correct); err != nil || !correct {
		t.Fatalf("inconsistent stats and history: %v", err)
	}
}

func TestFavoritePagesAndReplayCounts(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	lib := library.NewStore(pool)
	a, b := redteamTrack(t, ctx, pool, &viewer, nil), redteamTrack(t, ctx, pool, nil, nil)
	deleted, private := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, &other, nil)
	last := redteamTrack(t, ctx, pool, nil, nil)
	mustExec(t, pool, `UPDATE tracks SET deleted_at=now() WHERE id=$1`, deleted)
	mustExec(t, pool, `INSERT INTO user_track_stats(user_id,track_id,favorited,favorited_at)
		VALUES($1,$2,true,now()),($1,$3,true,now()),($1,$4,true,now()+interval '1 hour'),
		($1,$5,true,now()+interval '1 hour'),($1,$6,true,NULL)`, viewer, a, b, deleted, private, last)
	mustExec(t, pool, `INSERT INTO play_history(user_id,track_id,played_at) VALUES
		($1,$2,'2020-01-02'),($1,$2,'2020-01-03'),($1,$3,'2020-01-01'),($1,$4,'2020-01-01')`, viewer, a, deleted, private)
	for i := range 15 {
		id := uuid.New()
		mustExec(t, pool, `INSERT INTO artists(id,name) VALUES($1,$2)`, id, id.String())
		t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM artists WHERE id=$1`, id) })
		role := "primary"
		if i == 14 {
			role = "featured"
		}
		mustExec(t, pool, `INSERT INTO track_artists(track_id,artist_id,position,role) VALUES($1,$2,$3,$4)`, a, id, i, role)
	}
	want := []uuid.UUID{a, b, last}
	if a.String() > b.String() {
		want[0], want[1] = b, a
	}
	for i, id := range want {
		page, err := lib.ListFavorites(ctx, viewer, 1, i)
		if err != nil || len(page) != 1 || page[0].ID != id || page[0].CreatedAt.IsZero() != (id == last) || page[0].Owned != (id == a) {
			t.Fatalf("favorites offset %d: %+v, %v", i, page, err)
		}
	}
	stats, err := lib.ReplayStats(ctx, library.ReplayStatsParams{ViewerID: viewer})
	if err != nil || stats.Summary.TotalPlays != 2 || stats.Summary.UniqueArtists != 14 || len(stats.TopArtists) != 12 || stats.TopArtists[0].Plays != 2 {
		t.Fatalf("replay = %+v, %v", stats, err)
	}
	from := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	stats, err = lib.ReplayStats(ctx, library.ReplayStatsParams{ViewerID: viewer, From: &from})
	if err != nil || stats.Summary.UniqueArtists != 0 || len(stats.TopArtists) != 0 || stats.Summary.HeadlineArtist != nil || !slices.Equal(stats.AvailableYears, []int{2020}) {
		t.Fatalf("empty replay = %+v, %v", stats, err)
	}
}

func TestReplayImageAndPlaylistRequests(t *testing.T) {
	t.Setenv("STORY_FONT_DIR", "../../fonts")
	ctx, pool := openRedteamDB(t)
	viewer := redteamUser(t, ctx, pool)
	_, request := countedAPI(t, pool, viewer)
	path := "/stats/replay"
	body := map[string]any{"name": "Top songs", "limit": 2}
	request("GET", path+"/image", nil, 422, 2)
	request("POST", path+"/playlist", body, 422, 2)
	tracks := []uuid.UUID{}
	for i := range 3 {
		id := redteamTrack(t, ctx, pool, nil, nil)
		tracks = append(tracks, id)
		mustExec(t, pool, `INSERT INTO play_history(user_id,track_id) SELECT $1,$2 FROM generate_series(1,$3::int)`, viewer, id, i+1)
	}
	card := request("GET", path+"/image", nil, 200, 3)
	if cfg, err := png.DecodeConfig(bytes.NewReader(card)); err != nil || cfg.Width != 1080 || cfg.Height != 1920 {
		t.Fatalf("replay image = %+v, %v", cfg, err)
	}
	var p struct {
		ID         uuid.UUID `json:"id"`
		Role       string    `json:"effective_role"`
		Name       string
		Visibility string
	}
	if err := json.Unmarshal(request("POST", path+"/playlist", body, 201, 3), &p); err != nil {
		t.Fatal(err)
	}
	pl := playlists.NewStore(pool)
	t.Cleanup(func() { pl.Delete(ctx, p.ID) })
	if p.Role != "owner" || p.Name != "Top songs" || p.Visibility != "private" {
		t.Fatalf("generated playlist = %+v", p)
	}
	rows, _, err := pl.TracksWithQueue(ctx, p.ID, viewer)
	if err != nil || len(rows) != 2 || rows[0].TrackID != tracks[2] || rows[1].TrackID != tracks[1] ||
		rows[0].AddedBy == nil || *rows[0].AddedBy != viewer || rows[0].Position != 0 || rows[1].Position != 1 {
		t.Fatalf("playlist entries = %+v, %v", rows, err)
	}
}

func TestPlaylistCoverCandidates(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	album := redteamAlbum(t, ctx, pool, "", nil)
	first, second := redteamTrack(t, ctx, pool, nil, &album), redteamTrack(t, ctx, pool, nil, &album)
	pl := playlists.NewStore(pool)
	p, err := pl.Create(ctx, viewer, "covers", "", playlists.VisibilityPrivate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pl.Delete(ctx, p.ID) })
	if err := pl.AddTracks(ctx, p.ID, []uuid.UUID{first, second}, viewer); err != nil {
		t.Fatal(err)
	}
	check := func(want uuid.UUID) {
		t.Helper()
		rows, err := pl.ListForUser(ctx, viewer, nil)
		if err != nil || len(rows) != 1 || rows[0].Cover == nil || rows[0].Cover.TrackID != want {
			t.Fatalf("want cover %s, got %+v: %v", want, rows, err)
		}
	}
	check(first)
	mustExec(t, pool, `UPDATE tracks SET owner_id=$1 WHERE id=$2`, other, first)
	check(second)
	mustExec(t, pool, `UPDATE tracks SET owner_id=NULL,album_id=NULL WHERE id=$1`, first)
	check(second)
	mustExec(t, pool, `UPDATE tracks SET album_id=NULL WHERE id=$1`, second)
	check(first)
	mustExec(t, pool, `DELETE FROM playlist_tracks WHERE playlist_id=$1 AND position=0`, p.ID)
	check(second)
}

func TestPlaylistConcurrentAppends(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer := redteamUser(t, ctx, pool)
	pl := playlists.NewStore(pool)
	p, err := pl.Create(ctx, viewer, "concurrent", "", playlists.VisibilityPrivate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pl.Delete(ctx, p.ID) })
	a, b := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, nil, nil)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if err := pl.AddTracks(ctx, p.ID, []uuid.UUID{a, b}, viewer); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	rows, _, err := pl.TracksWithQueue(ctx, p.ID, viewer)
	if err != nil || len(rows) != 20 {
		t.Fatalf("entries = %d, %v", len(rows), err)
	}
	for i, row := range rows {
		if row.Position != i || row.TrackID != []uuid.UUID{a, b}[i%2] {
			t.Fatalf("entry %d: %+v", i, row)
		}
	}
}
