package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
)

// tidalCatalog is a fake hifi-api with one album of n tracks. Its track ids
// start at base; refuse holds the id of one it won't look up.
type tidalCatalog struct {
	*tidal.Client
	ids     []string
	lookups atomic.Int64
	refuse  atomic.Value
}

func newTIDALCatalog(t *testing.T, pool *pgxpool.Pool, n int) *tidalCatalog {
	t.Helper()
	base := time.Now().UnixMicro()
	c := &tidalCatalog{ids: make([]string, n)}
	c.refuse.Store("")
	for i := range c.ids {
		c.ids[i] = strconv.FormatInt(base+int64(i), 10)
	}
	track := func(id string) string {
		return fmt.Sprintf(`{"id":%s,"title":"Song %s","duration":200,"trackNumber":1,"volumeNumber":1,"isrc":"USABC%s","artists":[{"name":"Bulk artist"}],"album":{"id":7,"title":"Bulk album","cover":"a-b"}}`, id, id, id)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		switch {
		case r.URL.Path == "/album/":
			items := make([]string, len(c.ids))
			for i, id := range c.ids {
				items[i] = `{"type":"track","item":` + track(id) + `}`
			}
			fmt.Fprintf(w, `{"data":{"id":7,"title":"Bulk album","cover":"a-b","numberOfTracks":%d,"items":[%s]}}`, len(items), strings.Join(items, ","))
		case r.URL.Path != "/info/":
			t.Errorf("unexpected request %s", r.URL)
		case id == c.refuse.Load():
			http.Error(w, `{"detail":"Not here"}`, http.StatusForbidden)
		default:
			c.lookups.Add(1)
			fmt.Fprintf(w, `{"data":%s}`, track(id))
		}
	}))
	t.Cleanup(proxy.Close)
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM tracks WHERE source='tidal' AND external_id=ANY($1)`, c.ids)
	})
	c.Client = tidal.NewClient(tidal.Config{HifiAPIURL: proxy.URL})
	return c
}

func tidalRefs(ids []string) []string {
	refs := make([]string, len(ids))
	for i, id := range ids {
		refs[i] = "tidal:" + id
	}
	return refs
}

func TestAddingListedTIDALTracksNeedsNoLookups(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	user := redteamUser(t, ctx, pool)
	pid := privatePlaylist(t, pool, user)
	local := redteamTrack(t, ctx, pool, nil, nil)
	catalog := newTIDALCatalog(t, pool, 120)
	_, request := countedAPIWithTIDAL(t, pool, user, catalog.Client)

	request("GET", "/tidal/albums/7", nil, 200, 0)
	// Out of album order, with repeats around a library track.
	want := slices.Clone(catalog.ids)
	slices.Reverse(want)
	want = append(want, "", want[0], want[60], want[0])
	refs := tidalRefs(want)
	refs[120] = local.String()
	request("POST", "/playlists/"+pid.String()+"/tracks", map[string][]string{"track_ids": refs}, 204, 0)

	if n := catalog.lookups.Load(); n != 0 {
		t.Errorf("%d lookups for tracks TIDAL had just listed, want none", n)
	}
	var origins []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(COALESCE(tidal_origin,'') ORDER BY position) FROM playlist_tracks WHERE playlist_id=$1`, pid).Scan(&origins); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(origins, want) {
		t.Errorf("playlist = %v, want %v", origins, want)
	}
	// Rows of one transaction share its xmin.
	var rows, commits int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT xmin::text) FROM tracks WHERE source='tidal' AND external_id=ANY($1)`, catalog.ids).Scan(&rows, &commits); err != nil {
		t.Fatal(err)
	}
	if rows != 120 || commits > 3 {
		t.Errorf("%d rows in %d commits, want 120 in at most 3", rows, commits)
	}
}

func TestFailedTIDALAddKeepsItsProgress(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	user := redteamUser(t, ctx, pool)
	pid := privatePlaylist(t, pool, user)
	catalog := newTIDALCatalog(t, pool, 64)
	_, request := countedAPIWithTIDAL(t, pool, user, catalog.Client)
	path := "/playlists/" + pid.String() + "/tracks"
	add := func(refs []string, status int) string {
		return string(request("POST", path, map[string][]string{"track_ids": refs}, status, 0))
	}
	saved := func() (ids []string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(external_id ORDER BY external_id), '{}') FROM tracks WHERE source='tidal' AND external_id=ANY($1)`, catalog.ids).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	entries := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM playlist_tracks WHERE playlist_id=$1`, pid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A local track the user can't add fails the request before TIDAL is
	// asked about anything after it.
	refs := tidalRefs(catalog.ids)
	add([]string{refs[0], uuid.NewString(), refs[1]}, 404)
	if got := saved(); !slices.Equal(got, catalog.ids[:1]) || catalog.lookups.Load() != 1 {
		t.Fatalf("saved %v after %d lookups, want only the first track", got, catalog.lookups.Load())
	}

	// All or nothing for the playlist, but the tracks up to the refused one
	// stay, each looked up once.
	catalog.refuse.Store(catalog.ids[57])
	if msg := add(refs, 502); !strings.Contains(msg, "Not here") {
		t.Errorf("error = %q, want TIDAL's reason", msg)
	}
	if got := saved(); !slices.Equal(got, catalog.ids[:57]) || entries() != 0 {
		t.Fatalf("saved %d tracks and %d playlist entries, want 57 and 0", len(got), entries())
	}
	catalog.refuse.Store("")
	catalog.lookups.Store(0)
	add(refs, 204)
	if n := catalog.lookups.Load(); n != 7 || entries() != 64 {
		t.Errorf("the retry took %d lookups for %d entries, want 7 for 64", n, entries())
	}
}

func TestInsertRemoteTracksCostsOnlyTheItemAtFault(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	lib := library.NewStore(pool)
	tag := uuid.NewString()
	item := func(n int) library.RemoteTrackInput {
		return library.RemoteTrackInput{Source: "tidal", ExternalID: fmt.Sprintf("%s-%d", tag, n), Title: "Listed", AlbumTitle: fmt.Sprintf("%s album %d", tag, n), ArtistNames: []string{"Bulk artist"}}
	}
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tracks WHERE external_id LIKE $1`, tag+"-%") })
	existing, err := lib.UpsertRemoteTrack(ctx, library.RemoteTrackInput{Source: "tidal", ExternalID: tag + "-1", Title: "Looked up", Year: 2020})
	if err != nil {
		t.Fatal(err)
	}
	items := []library.RemoteTrackInput{item(0), item(1), item(2), item(3), item(4)}
	items[3].ArtistNames = make([]string, library.MaxTrackArtists+1)
	ids, err := lib.InsertRemoteTracks(ctx, items)
	if !errors.Is(err, library.ErrInvalidInput) || len(ids) != 3 || ids[1] != existing {
		t.Fatalf("got %v, %v, want 3 ids with %s second", ids, err, existing)
	}
	var titles, albums []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(title ORDER BY external_id) FROM tracks WHERE external_id LIKE $1`, tag+"-%").Scan(&titles); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT array_agg(right(title, 1) ORDER BY title) FROM albums WHERE title LIKE $1`, tag+"%").Scan(&albums); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(titles, []string{"Listed", "Looked up", "Listed"}) || !slices.Equal(albums, []string{"0", "2"}) {
		t.Errorf("tracks %v on albums %v", titles, albums)
	}
}

// Two people adding the same new tracks in opposite orders lock the same
// artists in opposite orders. Both must still get the one row of each track.
func TestInsertRemoteTracksSurvivesADeadlock(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	lib := library.NewStore(pool)
	tag := uuid.NewString()
	t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tracks WHERE external_id LIKE $1`, tag+"-%") })
	forward := make([]library.RemoteTrackInput, 40)
	for i := range forward {
		forward[i] = library.RemoteTrackInput{Source: "tidal", ExternalID: fmt.Sprintf("%s-%d", tag, i), Title: "Listed", ArtistNames: []string{fmt.Sprintf("%s artist %d", tag, i)}}
	}
	backward := slices.Clone(forward)
	slices.Reverse(backward)
	var got [2][]uuid.UUID
	var errs [2]error
	var wg sync.WaitGroup
	for i, items := range [][]library.RemoteTrackInput{forward, backward} {
		wg.Go(func() { got[i], errs[i] = lib.InsertRemoteTracks(ctx, items) })
	}
	wg.Wait()
	slices.Reverse(got[1])
	if errs[0] != nil || errs[1] != nil || !slices.Equal(got[0], got[1]) {
		t.Errorf("got %v and %v, errors %v", got[0], got[1], errs)
	}
}

// insertTracer calls hook before each insert into tracks, with how many there
// were before it.
type insertTracer struct {
	hook func(n int)
	n    int
}

func (q *insertTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "INSERT INTO tracks") {
		q.hook(q.n)
		q.n++
	}
	return ctx
}

func (*insertTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A request that ends while tracks are being saved must not cost those that
// were as good as saved, and no new batch is started for it.
func TestInsertRemoteTracksOutlastsItsRequest(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	tag := uuid.NewString()
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM tracks WHERE external_id LIKE $1`, tag+"-%") })
	items := make([]library.RemoteTrackInput, 60)
	for i := range items {
		items[i] = library.RemoteTrackInput{Source: "tidal", ExternalID: fmt.Sprintf("%s-%02d", tag, i), Title: "Listed", ArtistNames: []string{fmt.Sprintf("%s artist %02d", tag, i)}}
	}
	saved := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM tracks WHERE external_id LIKE $1`, tag+"-%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	traced := func(hook func(n int)) *library.Store {
		cfg := pool.Config().Copy()
		cfg.ConnConfig.Tracer = &insertTracer{hook: hook}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return library.NewStore(pool)
	}

	request, end := context.WithCancel(ctx)
	defer end()
	ids, err := traced(func(n int) {
		if n == 3 {
			end()
		}
	}).InsertRemoteTracks(request, items)
	if len(ids) != 50 || !errors.Is(err, context.Canceled) || saved() != 50 {
		t.Fatalf("%d ids and %d rows, %v, want the batch of 50 and no more", len(ids), saved(), err)
	}

	// The same while another transaction holds up the second of three tracks:
	// the first is saved without waiting for it.
	items = items[50:53]
	if _, err := library.NewStore(pool).UpsertRemoteTrack(ctx, library.RemoteTrackInput{Source: "tidal", ExternalID: tag + "-x", Title: "x", ArtistNames: items[1].ArtistNames}); err != nil {
		t.Fatal(err)
	}
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background())
	if _, err := lock.Exec(ctx, `SELECT 1 FROM artists WHERE name=$1 FOR UPDATE`, items[1].ArtistNames[0]); err != nil {
		t.Fatal(err)
	}
	request, end = context.WithTimeout(ctx, 200*time.Millisecond)
	defer end()
	done := make(chan error, 1)
	go func() {
		ids, err := library.NewStore(pool).InsertRemoteTracks(request, items)
		if err == nil && len(ids) != 3 {
			err = fmt.Errorf("got %d ids, want 3", len(ids))
		}
		done <- err
	}()
	for start := time.Now(); saved() != 52; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 4*time.Second {
			t.Fatal("the track before the held up one wasn't saved")
		}
	}
	lock.Rollback(ctx)
	if err := <-done; err != nil || saved() != 54 {
		t.Errorf("%v with %d rows, want the rest once the lock was gone", err, saved())
	}
}
