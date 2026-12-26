package integration

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/users"
)

// listServer sends requests to the real router as any user, counting queries.
type listServer struct {
	t       *testing.T
	pool    *pgxpool.Pool
	router  http.Handler
	tokens  map[uuid.UUID]string
	queries readQueryCounter
}

func newListServer(t *testing.T, pool *pgxpool.Pool, accounts ...uuid.UUID) *listServer {
	t.Helper()
	s := &listServer{t: t, pool: pool, tokens: map[uuid.UUID]string{}}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = &s.queries
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	sessions := auth.NewSessionStore(traced, "session", false, time.Hour)
	for _, account := range accounts {
		token, _, err := sessions.Create(t.Context(), account, httptest.NewRequest("GET", "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		s.tokens[account] = token
	}
	s.router = httpapi.NewRouter(httpapi.Deps{
		DB: traced, Sessions: sessions, Library: library.NewStore(traced), Users: users.NewStore(traced),
		Playlists: playlists.NewStore(traced), TIDAL: tidal.NewClient(tidal.Config{}), CoverSignKey: []byte("test"),
	})
	return s
}

func (s *listServer) send(user uuid.UUID, method, path, etag string, body any) *httptest.ResponseRecorder {
	s.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		s.t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/api"+path, strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	if etag != "" {
		// As nginx leaves it after compressing the answer.
		req.Header.Set("If-None-Match", "W/"+etag)
	}
	req.AddCookie(&http.Cookie{Name: "session", Value: s.tokens[user]})
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

func decodeList(t *testing.T, data []byte) (v any) {
	t.Helper()
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("%v in %.200s", err, data)
	}
	return v
}

func TestTrackPageRevalidation(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	s := newListServer(t, pool, viewer, other)
	shared := redteamTrack(t, ctx, pool, nil, nil)
	query := uuid.NewString()
	mustExec(t, pool, `UPDATE tracks SET title = $1 WHERE id = $2`, query+" A", shared)
	path := "/tracks?sort=title&limit=1&q=" + query
	page := func(user uuid.UUID, path, held, total string) *httptest.ResponseRecorder {
		t.Helper()
		rec := s.send(user, http.MethodGet, path, held, nil)
		h := rec.Header()
		if rec.Code != http.StatusOK || h.Get("X-Total-Count") != total || h.Get("Cache-Control") != "private, no-cache" {
			t.Fatalf("GET %s: %d %v %s", path, rec.Code, h, rec.Body)
		}
		if h.Get("Content-Type") != "application/json" || !strings.HasSuffix(rec.Body.String(), "\n") || !json.Valid(rec.Body.Bytes()) {
			t.Fatalf("GET %s: expected a newline-terminated JSON page, got %v %q", path, h, rec.Body)
		}
		if tag := h.Get("ETag"); tag == "" || tag == held {
			t.Fatalf("GET %s: held %q, got %q", path, held, tag)
		}
		return rec
	}

	first := page(viewer, path, "", "1")
	tag := first.Header().Get("ETag")
	same := s.send(viewer, http.MethodGet, path, tag, nil)
	if same.Code != http.StatusNotModified || same.Body.Len() != 0 {
		t.Fatalf("unchanged page: %d %s", same.Code, same.Body)
	}
	for _, name := range []string{"ETag", "Cache-Control", "X-Total-Count", "Vary"} {
		if got := same.Header().Get(name); got == "" || got != first.Header().Get(name) {
			t.Fatalf("304 %s = %q, first response %q", name, got, first.Header().Get(name))
		}
	}
	// Even when both accounts see exactly the same page, don't validate
	// one account's copy for the other.
	page(other, path, tag, "1")
	if rec := s.send(uuid.Nil, http.MethodGet, path, tag, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed out with a validator: %d", rec.Code)
	}

	// Only the total changes on the first page, and only for the owner.
	own := redteamTrack(t, ctx, pool, &viewer, nil)
	mustExec(t, pool, `UPDATE tracks SET title = $1 WHERE id = $2`, query+" B", own)
	more := page(viewer, path, tag, "2")
	if more.Body.String() != first.Body.String() {
		t.Fatal("adding the second track changed the first row")
	}
	tag = more.Header().Get("ETag")
	second := page(viewer, path+"&offset=1", tag, "2")
	hidden := page(other, path+"&offset=1", second.Header().Get("ETag"), "1")
	if !strings.Contains(second.Body.String(), own.String()) || strings.TrimSpace(hidden.Body.String()) != "[]" {
		t.Fatalf("personal upload: owner got %s, other got %s", second.Body, hidden.Body)
	}
	if err := library.NewStore(pool).SetFavorite(ctx, viewer, shared, true); err != nil {
		t.Fatal(err)
	}
	fav := page(viewer, path, tag, "2")
	if !strings.Contains(fav.Body.String(), `"favorited":true`) {
		t.Fatalf("missing favorite: %s", fav.Body)
	}
}

// cachedList is one list as a client keeps it: revalidated, never reloaded.
type cachedList struct {
	path string
	etag string
	data any
}

// revalidate brings the copy up to date. False if the server said it was.
func (c *cachedList) revalidate(s *listServer, user uuid.UUID) (changed bool) {
	s.t.Helper()
	rec := s.send(user, "GET", c.path, c.etag, nil)
	if rec.Header().Get("ETag") == "" {
		s.t.Fatalf("GET %s: %d without an ETag", c.path, rec.Code)
	}
	switch rec.Code {
	case http.StatusNotModified:
		return false
	case http.StatusOK:
		c.etag, c.data = rec.Header().Get("ETag"), decodeList(s.t, rec.Body.Bytes())
		return true
	}
	s.t.Fatalf("GET %s: %d %s", c.path, rec.Code, rec.Body)
	return false
}

func (c *cachedList) rows() []any {
	if object, ok := c.data.(map[string]any); ok {
		return object["tracks"].([]any)
	}
	return c.data.([]any)
}

// listClient is the mobile app's side of it: what it holds, and the edits it
// makes to its own copies when the server confirms them.
type listClient struct {
	s        *listServer
	user     uuid.UUID
	seed     string
	playlist uuid.UUID
	summary  *cachedList
	all      *cachedList
	page     *cachedList
	entries  *cachedList
	// receipts counts edits that needed no read afterwards.
	hearts, removals int
}

func newListClient(s *listServer, user, playlist uuid.UUID, seed string) *listClient {
	return &listClient{
		s: s, user: user, seed: seed, playlist: playlist,
		summary: &cachedList{path: "/favorites/summary?seed=" + seed},
		all:     &cachedList{path: "/favorites?limit=all"},
		page:    &cachedList{path: "/favorites?limit=5&offset=2"},
		entries: &cachedList{path: "/playlists/" + playlist.String() + "/tracks"},
	}
}

func (c *listClient) lists() []*cachedList {
	return []*cachedList{c.summary, c.all, c.page, c.entries}
}

type editReceipt struct {
	ETag   string `json:"etag"`
	Tracks []any  `json:"tracks"`
}

func (c *listClient) receipt(rec *httptest.ResponseRecorder) (r editReceipt, ok bool) {
	c.s.t.Helper()
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || r.ETag == "" {
			c.s.t.Fatalf("receipt %s: %v", rec.Body, err)
		}
	}
	return r, rec.Code == http.StatusOK
}

// toggle hearts a track the way the app does. With lost set, the server's
// answer never arrives and the app takes its edit back.
func (c *listClient) toggle(id string, lost bool) {
	summary := c.summary.data.(map[string]any)
	ids := summary["ids"].([]any)
	at := slices.Index(ids, any(id))
	query := url.Values{"base": {c.summary.etag}, "seed": {c.seed}}
	method, edited := "POST", append([]any{id}, ids...)
	if at >= 0 {
		method, edited = "DELETE", slices.Delete(slices.Clone(ids), at, at+1)
		query.Set("at", strconv.Itoa(at))
	}
	rec := c.s.send(c.user, method, "/tracks/"+url.PathEscape(id)+"/favorite?"+query.Encode(), "", nil)
	if lost {
		return
	}
	if receipt, ok := c.receipt(rec); ok {
		c.hearts++
		c.summary.etag = receipt.ETag
		if receipt.Tracks == nil {
			receipt.Tracks = []any{}
		}
		c.summary.data = map[string]any{"ids": edited, "tracks": receipt.Tracks}
	}
}

// remove takes the entry shown at position out of the playlist, and returns
// the server's answer to that.
func (c *listClient) remove(position int, lost bool) (status int) {
	query := url.Values{"base": {"W/" + c.entries.etag}}
	for _, row := range c.entries.rows() {
		if row := row.(map[string]any); row["position"] == float64(position) {
			query.Set("track", row["db_track_id"].(string))
		}
	}
	rec := c.s.send(c.user, "DELETE", fmt.Sprintf("%s/%d?%s", c.entries.path, position, query.Encode()), "", nil)
	if lost {
		return rec.Code
	}
	if receipt, ok := c.receipt(rec); ok {
		c.removals++
		data := maps.Clone(c.entries.data.(map[string]any))
		kept := []any{}
		for _, row := range data["tracks"].([]any) {
			row := maps.Clone(row.(map[string]any))
			if at := int(row["position"].(float64)); at == position {
				continue
			} else if at > position {
				row["position"] = float64(at - 1)
			}
			kept = append(kept, row)
		}
		data["tracks"] = kept
		c.entries.etag, c.entries.data = receipt.ETag, data
	}
	return rec.Code
}

// listWorld is everything the lists are made of, and random changes to it.
type listWorld struct {
	*listServer
	rng      *rand.Rand
	viewer   uuid.UUID // whose lists are watched
	friend   uuid.UUID // edits the same playlist
	stranger uuid.UUID // has nothing to do with either
	playlist uuid.UUID
	tracks   []uuid.UUID
	albums   []uuid.UUID
	artists  []uuid.UUID
	columns  []listColumn
}

type listColumn struct{ table, name, kind string }

func newListWorld(t *testing.T, seed uint64) *listWorld {
	t.Helper()
	ctx, pool := openRedteamDB(t)
	w := &listWorld{
		rng:    rand.New(rand.NewPCG(seed, 1)),
		viewer: redteamUser(t, ctx, pool), friend: redteamUser(t, ctx, pool), stranger: redteamUser(t, ctx, pool),
	}
	w.listServer = newListServer(t, pool, w.viewer, w.friend)
	store := playlists.NewStore(pool)
	p, err := store.Create(ctx, w.viewer, t.Name(), "", playlists.VisibilityCollaborative)
	if err != nil {
		t.Fatal(err)
	}
	w.playlist = p.ID
	t.Cleanup(func() { store.Delete(ctx, p.ID) })
	if err := store.InviteCollaborator(ctx, p.ID, w.friend, playlists.RoleEditor); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCollaboratorStatus(ctx, p.ID, w.friend, playlists.StatusAccepted); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		w.albums = append(w.albums, redteamAlbum(t, ctx, pool, "", nil))
		artist := uuid.New()
		mustExec(t, pool, `INSERT INTO artists(id, name) VALUES($1, $2)`, artist, "Artist "+artist.String())
		t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM artists WHERE id=$1`, artist) })
		w.artists = append(w.artists, artist)
		// Different albums can have the same title.
		mustExec(t, pool, `UPDATE albums SET title='Hits', album_artist_id=$2 WHERE id=$1`, w.albums[len(w.albums)-1], artist)
	}
	for i := range 24 {
		id := redteamTrack(t, ctx, pool, nil, &w.albums[i%len(w.albums)])
		w.tracks = append(w.tracks, id)
		mustExec(t, pool, `INSERT INTO track_artists(track_id, artist_id, position) VALUES($1,$2,0),($1,$3,1)`,
			id, w.artists[i%5], w.artists[(i+1)%5])
		mustExec(t, pool, `INSERT INTO track_aliases(track_id, file_path, title) VALUES($1,$2,'Other title')`, id, id.String())
		mustExec(t, pool, `INSERT INTO user_track_stats(user_id, track_id, favorited, favorited_at) VALUES($1,$2,$3,NOW())`,
			w.viewer, id, i%2 == 0)
		if i%4 == 0 {
			external := uuid.NewString()
			mustExec(t, pool, `UPDATE tracks SET source='tidal', external_id=$2,
				external_meta='{"cover_url":"https://resources.tidal.com/images/a/b/640x640.jpg","album_id":"1"}' WHERE id=$1`, id, external)
			mustExec(t, pool, `INSERT INTO tidal_downloads(tidal_id, status) VALUES($1,'failed')`, external)
			mustExec(t, pool, `INSERT INTO tidal_quality_checks(playlist_id, tidal_id) VALUES($1,$2)`, w.playlist, external)
			t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tidal_downloads WHERE tidal_id=$1`, external) })
		}
	}
	// Links in a circle would keep tracks from being deleted.
	t.Cleanup(func() { pool.Exec(ctx, `UPDATE tracks SET linked_to=NULL WHERE id=ANY($1)`, w.tracks) })
	if err := store.AddTracks(ctx, p.ID, w.tracks, w.friend); err != nil {
		t.Fatal(err)
	}
	// Every column of every table behind the lists, whether a list shows it
	// or not: one that starts to has to change the ETag from then on.
	rows, err := pool.Query(ctx, `
		SELECT table_name, column_name, data_type FROM information_schema.columns
		WHERE table_schema = 'public' AND is_generated = 'NEVER' AND data_type NOT IN ('uuid', 'bytea')
		  AND table_name IN ('tracks', 'albums', 'artists', 'track_artists', 'track_aliases', 'users',
		                     'user_track_stats', 'playlists', 'playlist_tracks', 'tidal_downloads', 'tidal_quality_checks')
		  AND (table_name, column_name) NOT IN (('track_aliases', 'id'), ('playlist_tracks', 'position'),
		       ('users', 'disabled'), ('users', 'must_reset_password'), ('users', 'role'),
		       ('playlists', 'visibility'), ('playlists', 'is_smart'), ('tracks', 'deleted_at'),
		       ('tidal_downloads', 'tidal_id'), ('tidal_quality_checks', 'tidal_id'))
		ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var c listColumn
		if err := rows.Scan(&c.table, &c.name, &c.kind); err != nil {
			t.Fatal(err)
		}
		w.columns = append(w.columns, c)
	}
	if rows.Err() != nil || len(w.columns) < 60 {
		t.Fatalf("%d columns, %v", len(w.columns), rows.Err())
	}
	// First, while the albums all have the same title.
	w.columns = append([]listColumn{{"tracks", "album_id", "uuid"}, {"tracks", "owner_id", "uuid"}}, w.columns...)
	return w
}

func pick[T any](w *listWorld, from []T) T { return from[w.rng.IntN(len(from))] }

// try runs a change that a constraint may refuse.
func (w *listWorld) try(sql string, args ...any) string {
	tag, err := w.pool.Exec(w.t.Context(), sql, args...)
	if err != nil {
		return "refused: " + err.Error()
	}
	return tag.String()
}

// values are SQL for other values of a column.
func (w *listWorld) values(c listColumn) []string {
	n, column := w.rng.IntN(1000), "x."+c.name
	switch c.table + "." + c.name {
	case "tidal_downloads.status":
		return []string{"'downloaded'", "'existing'", "'failed'"}
	case "tidal_quality_checks.status":
		return []string{"'pending'", "'unchanged'", "'upgraded'", "'failed'"}
	case "track_artists.role":
		return []string{"'featured'", "'primary'"}
	case "track_artists.position":
		// Never the same for two of a track's artists, whose order would
		// then differ from one read to the next.
		return []string{"x.position+1", "-x.position"}
	case "tracks.source":
		return []string{"'local'", "'tidal'"}
	case "tracks.external_id":
		return []string{fmt.Sprintf("'%d'", n)}
	case "tracks.album_id":
		return []string{"'" + w.albums[0].String() + "'", "'" + w.albums[1].String() + "'", "NULL"}
	case "tracks.owner_id":
		return []string{"'" + w.viewer.String() + "'", "NULL"}
	}
	switch c.kind {
	case "boolean":
		return []string{"NOT COALESCE(" + column + ", FALSE)"}
	case "smallint", "integer", "bigint":
		return []string{"0", strconv.Itoa(n%5 + 1)}
	case "real", "double precision":
		return []string{strconv.Itoa(n)}
	case "timestamp with time zone":
		return []string{fmt.Sprintf("NOW() + INTERVAL '%d minutes'", n-500), "NULL"}
	case "jsonb":
		var out []string
		for _, key := range []string{"cover_url", "album_id", "other"} {
			out = append(out, fmt.Sprintf(`COALESCE(%s, '{}') || '{"%s":"/%d"}'`, column, key, n))
		}
		return out
	}
	// The case of a name counts too, also where they compare without it.
	return []string{fmt.Sprintf("'%d %s'", n, c.name), "UPPER(" + column + "::text)", "LOWER(" + column + "::text)"}
}

// setColumn changes a column of the row behind the lists that belongs to track.
func (w *listWorld) setColumn(c listColumn, track uuid.UUID, value string) string {
	where, args := "", []any{track}
	switch c.table {
	case "tracks":
		where = "x.id=$1"
	case "track_artists", "track_aliases":
		where = "x.track_id=$1"
	case "albums":
		where = "x.id=(SELECT album_id FROM tracks WHERE id=$1)"
	case "artists":
		where = "x.id=(SELECT artist_id FROM track_artists WHERE track_id=$1 AND role='primary' LIMIT 1)"
	case "tidal_downloads", "tidal_quality_checks":
		where = "x.tidal_id=(SELECT external_id FROM tracks WHERE id=$1)"
	case "user_track_stats":
		where, args = "x.track_id=$1 AND x.user_id=$2", append(args, w.viewer)
	case "playlist_tracks":
		where, args = "x.track_id=$1 AND x.playlist_id=$2", append(args, w.playlist)
	case "playlists":
		where, args = "x.id=$1", []any{w.playlist}
	case "users":
		where, args = "x.id=ANY($1)", []any{[]uuid.UUID{w.viewer, w.friend}}
	}
	return fmt.Sprintf("%s.%s=%s: %s", c.table, c.name, value,
		w.try(fmt.Sprintf("UPDATE %s x SET %s=%s WHERE %s", c.table, c.name, value, where), args...))
}

// change makes one random change and says which.
func (w *listWorld) change() string {
	store, lib, ctx := playlists.NewStore(w.pool), library.NewStore(w.pool), w.t.Context()
	track, other := pick(w, w.tracks), pick(w, w.tracks)
	ref := func(id uuid.UUID) string { return url.PathEscape("local:" + id.String()) }
	switch w.rng.IntN(28) {
	case 0:
		return "delete: " + w.try(`UPDATE tracks SET deleted_at=NOW() WHERE id=$1`, track)
	case 1, 2:
		return "restore: " + w.try(`UPDATE tracks SET deleted_at=NULL WHERE deleted_at IS NOT NULL AND id=ANY($1)`, w.tracks)
	case 3:
		return "link: " + w.try(`UPDATE tracks SET linked_to=$2, library_visible=FALSE WHERE id=$1 AND source='local'`, track, other)
	case 4:
		return "unlink: " + w.try(`UPDATE tracks SET linked_to=NULL, library_visible=TRUE WHERE id=$1`, track)
	case 23:
		return "retitle linked: " + w.try(`UPDATE tracks SET title=$2 WHERE linked_to IS NOT NULL AND id=ANY($1)`, w.tracks, uuid.NewString())
	case 24:
		return "delete linked: " + w.try(`UPDATE tracks SET deleted_at=NOW() WHERE linked_to IS NOT NULL AND id=ANY($1)`, w.tracks)
	case 25:
		// Only with it on are entries counted as queued.
		on := w.rng.IntN(4) > 0
		return fmt.Sprintf("auto-download %t: ", on) + w.try(`UPDATE playlists SET tidal_auto_download=$2 WHERE id=$1`, w.playlist, on)
	case 5:
		return "alias: " + w.try(`INSERT INTO track_aliases(track_id, file_path, title) VALUES($1,$2,$2)`, track, uuid.NewString())
	case 6:
		return "drop aliases: " + w.try(`DELETE FROM track_aliases WHERE track_id=$1`, track)
	case 7:
		return "credit: " + w.try(`INSERT INTO track_artists(track_id, artist_id, position)
			SELECT $1, $2, COALESCE(MAX(position), 0)+1 FROM track_artists WHERE track_id=$1`, track, pick(w, w.artists))
	case 8:
		return "drop credit: " + w.try(`DELETE FROM track_artists WHERE track_id=$1 AND artist_id=$2`, track, pick(w, w.artists))
	case 9:
		return "swap credits: " + w.try(`UPDATE track_artists SET position=-position WHERE track_id=$1`, track)
	case 10:
		return "album: " + w.try(`UPDATE tracks SET album_id=$2 WHERE id=$1`, track, pick(w, w.albums))
	case 11:
		return "no album: " + w.try(`UPDATE tracks SET album_id=NULL WHERE id=$1`, track)
	case 12:
		return "owner: " + w.try(`UPDATE tracks SET owner_id=$2 WHERE id=$1`, track,
			pick(w, []*uuid.UUID{nil, &w.viewer, &w.friend, &w.stranger}))
	case 13:
		// Auto-download points entries at the copy it saved.
		return "adopt: " + w.try(`UPDATE playlist_tracks SET track_id=$2 WHERE playlist_id=$3 AND track_id=$1`, track, other, w.playlist)
	case 14:
		return fmt.Sprint("play: ", lib.RecordPlay(ctx, w.viewer, track, 1))
	case 15, 16:
		return fmt.Sprint("heart elsewhere: ", w.send(w.viewer, "POST", "/tracks/"+ref(track)+"/favorite", "", nil).Code)
	case 17:
		return fmt.Sprint("unheart elsewhere: ", w.send(w.viewer, "DELETE", "/tracks/"+ref(track)+"/favorite", "", nil).Code)
	case 18, 19:
		return fmt.Sprint("friend adds: ", w.send(w.friend, "POST", "/playlists/"+w.playlist.String()+"/tracks", "",
			map[string]any{"track_ids": []string{track.String()}}).Code)
	case 20:
		return fmt.Sprint("friend removes: ", store.RemoveTrackAt(ctx, w.playlist, w.rng.IntN(20)))
	case 21:
		var ids []uuid.UUID
		if err := w.pool.QueryRow(ctx, `SELECT array_agg(pt.track_id ORDER BY random()) FROM playlist_tracks pt
			JOIN tracks t ON t.id=pt.track_id WHERE pt.playlist_id=$1 AND t.deleted_at IS NULL
			AND (t.owner_id IS NULL OR t.owner_id=$2)`, w.playlist, w.friend).Scan(&ids); err != nil {
			return "friend reorders: " + err.Error()
		}
		return fmt.Sprint("friend reorders: ", store.ReplaceOrder(ctx, w.playlist, w.friend, ids))
	case 22:
		return "strange: " + w.try(`INSERT INTO user_track_stats(user_id, track_id, favorited, play_count) VALUES($1,$2,TRUE,3) ON CONFLICT DO NOTHING`, w.stranger, track)
	}
	c := pick(w, w.columns)
	return w.setColumn(c, track, pick(w, w.values(c)))
}

// act has the client make an edit of its own.
func (w *listWorld) act(c *listClient) string {
	lost := w.rng.IntN(4) == 0
	if rows := c.entries.rows(); len(rows) > 0 && w.rng.IntN(2) == 0 {
		position := int(pick(w, rows).(map[string]any)["position"].(float64))
		c.remove(position, lost)
		return fmt.Sprintf("remove entry %d, lost %t", position, lost)
	}
	id := "local:" + pick(w, w.tracks).String()
	if ids := c.summary.data.(map[string]any)["ids"].([]any); len(ids) > 0 && w.rng.IntN(2) == 0 {
		id = pick(w, ids).(string)
	}
	c.toggle(id, lost)
	return fmt.Sprintf("toggle %s, lost %t", id, lost)
}

// check compares every list the client revalidates with a fresh read of it.
func (w *listWorld) check(c *listClient, after string) {
	w.t.Helper()
	for _, list := range c.lists() {
		changed := list.revalidate(w.listServer, w.viewer)
		fresh := &cachedList{path: list.path}
		fresh.revalidate(w.listServer, w.viewer)
		if !reflect.DeepEqual(list.data, fresh.data) {
			got, _ := json.Marshal(list.data)
			want, _ := json.Marshal(fresh.data)
			w.t.Fatalf("after %s, %s is out of date (new copy: %t)\n got %s\nwant %s", after, list.path, changed, got, want)
		}
		if list.etag != fresh.etag {
			w.t.Fatalf("after %s, %s has two ETags for one state", after, list.path)
		}
	}
}

func listSteps(fallback int) int {
	if n, err := strconv.Atoi(os.Getenv("LUMEN_LIST_STEPS")); err == nil {
		return n
	}
	return fallback
}

// A client told "not modified" keeps what it has, so an ETag that misses a
// change shows it something wrong for good. Whatever happens, revalidated
// lists must be the lists a new client gets. Edits confirmed by a receipt
// must leave the client with the server's own list.
func TestListRevalidation(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	w := newListWorld(t, seed)
	c := newListClient(w.listServer, w.viewer, w.playlist, "today")
	w.check(c, "the first read")
	for _, list := range c.lists() {
		if list.revalidate(w.listServer, w.viewer) {
			t.Fatalf("%s was sent again unchanged", list.path)
		}
	}
	for _, column := range w.columns {
		for _, value := range w.values(column) {
			shown := c.all.rows()
			if len(shown) < 8 {
				mustExec(t, w.pool, `UPDATE user_track_stats SET favorited=TRUE WHERE user_id=$1`, w.viewer)
				w.check(c, "favoriting everything")
				shown = c.all.rows()
			}
			track := uuid.MustParse(pick(w, shown).(map[string]any)["db_track_id"].(string))
			w.check(c, w.setColumn(column, track, value))
		}
	}
	for range listSteps(200) {
		var steps []string
		for range w.rng.IntN(3) {
			steps = append(steps, w.change())
		}
		if w.rng.IntN(2) == 0 {
			hearts, removals := c.hearts, c.removals
			steps = append(steps, w.act(c))
			// A confirmed copy is the server's own by now, all of it: the
			// app shows it until its next read, which may be a while.
			if c.hearts > hearts && c.summary.revalidate(w.listServer, w.viewer) ||
				c.removals > removals && c.entries.revalidate(w.listServer, w.viewer) {
				t.Fatalf("after %s, a confirmed copy was out of date", strings.Join(steps, "; "))
			}
		}
		w.check(c, strings.Join(steps, "; "))
	}
	t.Logf("%d hearts and %d removals confirmed", c.hearts, c.removals)
	if c.hearts == 0 || c.removals == 0 {
		t.Error("no edits of one kind were confirmed")
	}
}

// The same with other devices writing all along: what a read or a receipt
// caught halfway may be old, but never for good.
func TestListRevalidationUnderWrites(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	w := newListWorld(t, seed)
	clients := []*listClient{
		newListClient(w.listServer, w.viewer, w.playlist, "today"),
		newListClient(w.listServer, w.viewer, w.playlist, "today"),
	}
	for round := range listSteps(12) {
		var wg sync.WaitGroup
		var stop atomic.Bool
		writer := *w
		writer.rng = rand.New(rand.NewPCG(seed, uint64(round)+2))
		wg.Go(func() {
			for !stop.Load() {
				writer.change()
			}
		})
		var readers sync.WaitGroup
		for i, c := range clients {
			device := *w
			device.rng = rand.New(rand.NewPCG(seed+uint64(i)+1, uint64(round)+2))
			readers.Go(func() {
				for range 6 {
					for _, list := range c.lists() {
						list.revalidate(w.listServer, w.viewer)
					}
					device.act(c)
				}
			})
		}
		readers.Wait()
		stop.Store(true)
		wg.Wait()
		for _, c := range clients {
			w.check(c, fmt.Sprintf("round %d", round))
		}
	}
	t.Logf("%d, %d hearts and %d, %d removals confirmed", clients[0].hearts, clients[1].hearts, clients[0].removals, clients[1].removals)
}

// The list and the version it's sent as come from separate queries. An edit
// between them must show in both or neither.
func TestAllFavoritesSnapshot(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	viewer := redteamUser(t, ctx, pool)
	lib := library.NewStore(pool)
	kept, removed := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, nil, nil)
	for _, id := range []uuid.UUID{kept, removed} {
		if err := lib.SetFavorite(ctx, viewer, id, true); err != nil {
			t.Fatal(err)
		}
	}
	var before, after string
	tracks, err := lib.AllFavorites(ctx, viewer, func(version string) bool {
		before = version
		if err := lib.ClearFavorite(ctx, viewer, removed); err != nil {
			t.Fatal(err)
		}
		return false
	})
	if err != nil || len(tracks) != 2 {
		t.Fatalf("got %d tracks (%v) for the version with 2", len(tracks), err)
	}
	tracks, err = lib.AllFavorites(ctx, viewer, func(version string) bool { after = version; return false })
	if err != nil || len(tracks) != 1 || after == before {
		t.Fatalf("got %d tracks (%v) after the edit, version changed: %t", len(tracks), err, after != before)
	}
	if tracks, err = lib.AllFavorites(ctx, viewer, func(version string) bool { return version == after }); err != nil || tracks != nil {
		t.Fatalf("a known list was read again: %v, %v", tracks, err)
	}
}

// Removing an entry can change more than the entries: a phone that kept its
// copy without the last one queued would go on saying it's being saved.
func TestRemovalReceiptQueue(t *testing.T) {
	w := newListWorld(t, 1)
	mustExec(t, w.pool, `UPDATE playlists SET tidal_auto_download=TRUE WHERE id=$1`, w.playlist)
	mustExec(t, w.pool, `UPDATE tidal_downloads d SET next_attempt_at=NOW()+INTERVAL '1 day'
		FROM tracks t WHERE t.external_id=d.tidal_id AND t.id=ANY($1) AND t.id<>$2`, w.tracks, w.tracks[4])
	c := newListClient(w.listServer, w.viewer, w.playlist, "today")
	w.check(c, "the first read")
	queued := func() any { return c.entries.data.(map[string]any)["tidal_queued"] }
	if queued() != float64(1) {
		t.Fatalf("%v entries queued, want 1", queued())
	}
	// The entries before it are local, and leave the queue as it is.
	c.remove(1, false)
	if c.removals != 1 || c.entries.revalidate(w.listServer, w.viewer) {
		t.Fatal("removing a saved entry wasn't confirmed")
	}
	c.remove(3, false)
	if c.removals != 1 {
		t.Errorf("a copy with %v entries queued was confirmed after the last one was removed", queued())
	}
	w.check(c, "removing the last queued entry")
	if queued() != float64(0) {
		t.Errorf("%v entries queued, want none", queued())
	}
}

// Someone else's edit can land right after one that's confirmed, and move
// entries the phone still shows where they were. What it removes next must be
// the track it showed, or nothing.
func TestRemovalNamesItsTrack(t *testing.T) {
	w := newListWorld(t, 1)
	store := playlists.NewStore(w.pool)
	tracks := func() (ids []uuid.UUID) {
		t.Helper()
		if err := w.pool.QueryRow(t.Context(), `SELECT array_agg(track_id ORDER BY position)
			FROM playlist_tracks WHERE playlist_id=$1`, w.playlist).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	expect := func(after string, want []uuid.UUID) {
		t.Helper()
		if got := tracks(); !slices.Equal(got, want) {
			t.Fatalf("after %s\n got %v\nwant %v", after, got, want)
		}
	}
	c := newListClient(w.listServer, w.viewer, w.playlist, "today")
	w.check(c, "the first read")
	if c.remove(0, false); c.removals != 1 {
		t.Fatal("the first removal wasn't confirmed")
	}
	if err := store.RemoveTrackAt(t.Context(), w.playlist, 0); err != nil {
		t.Fatal(err)
	}
	if status := c.remove(0, false); status != http.StatusConflict {
		t.Errorf("removing an entry that's gone: %d, want 409", status)
	}
	expect("removing an entry that's gone", w.tracks[2:])
	last := len(w.tracks) - 2
	if status := c.remove(last, false); status != http.StatusConflict {
		t.Errorf("removing the last entry shown, past the end by now: %d, want 409", status)
	}
	w.check(c, "refused removals")
	if status := c.remove(0, false); status != http.StatusOK {
		t.Errorf("removing it from the current list: %d, want 200", status)
	}
	expect("removing it from the current list", w.tracks[3:])

	// The same without a list to compare: for the track, and for old apps,
	// which send only the position.
	path := c.entries.path + "/0"
	for _, step := range []struct {
		query string
		want  int
		left  []uuid.UUID
	}{
		{"?track=" + w.tracks[5].String(), http.StatusConflict, w.tracks[3:]},
		{"?track=nonsense", http.StatusBadRequest, w.tracks[3:]},
		{"?track=" + w.tracks[3].String(), http.StatusNoContent, w.tracks[4:]},
		{"?base=" + url.QueryEscape(c.entries.etag), http.StatusNoContent, w.tracks[5:]},
		{"", http.StatusNoContent, w.tracks[6:]},
	} {
		if rec := w.send(w.viewer, "DELETE", path+step.query, "", nil); rec.Code != step.want {
			t.Errorf("DELETE %s: %d %s, want %d", step.query, rec.Code, rec.Body, step.want)
		}
		expect("DELETE "+step.query, step.left)
	}
}

// The playlist is read up to a limit. Past it, an entry removed lets in the
// next, which a phone that only edits its own copy would never hear of.
func TestRemovalReceiptPastLimit(t *testing.T) {
	w := newListWorld(t, 1)
	mustExec(t, w.pool, `INSERT INTO playlist_tracks(playlist_id, position, track_id)
		SELECT $1, n, $2 FROM generate_series($3::int, 100000) n`, w.playlist, w.tracks[1], len(w.tracks))
	c := newListClient(w.listServer, w.viewer, w.playlist, "today")
	c.entries.revalidate(w.listServer, w.viewer)
	if n := len(c.entries.rows()); n != 100000 {
		t.Fatalf("%d entries sent, want 100000", n)
	}
	if status := c.remove(99999, false); status != http.StatusNoContent {
		t.Errorf("removing the last entry sent of a longer list: %d, want 204", status)
	}
}

// Unchanged lists must cost less than sending them, and a confirmed edit no
// second read of the list.
func TestListRevalidationCost(t *testing.T) {
	w := newListWorld(t, 1)
	c := newListClient(w.listServer, w.viewer, w.playlist, "today")
	w.check(c, "the first read")
	count := func(do func()) int64 {
		w.queries.queries.Store(0)
		do()
		return w.queries.queries.Load()
	}
	full := count(func() { (&cachedList{path: c.all.path}).revalidate(w.listServer, w.viewer) })
	unchanged := count(func() { c.all.revalidate(w.listServer, w.viewer) })
	if unchanged >= full {
		t.Errorf("an unchanged list took %d queries, reading it %d", unchanged, full)
	}
	c.toggle(c.summary.data.(map[string]any)["ids"].([]any)[3].(string), false)
	c.remove(4, false)
	if c.hearts != 1 || c.removals != 1 {
		t.Fatalf("%d hearts and %d removals confirmed, want 1 each", c.hearts, c.removals)
	}
	if c.summary.revalidate(w.listServer, w.viewer) || c.entries.revalidate(w.listServer, w.viewer) {
		t.Error("a confirmed edit was followed by another copy of the list")
	}

	// Older apps say nothing about their list, and get the old answers.
	id := url.PathEscape(c.summary.data.(map[string]any)["ids"].([]any)[0].(string))
	for _, request := range []struct{ method, path string }{
		{"DELETE", "/tracks/" + id + "/favorite"}, {"POST", "/tracks/" + id + "/favorite"},
		{"DELETE", c.entries.path + "/0"},
		// One that names another list isn't told its copy is right.
		{"DELETE", "/tracks/" + id + "/favorite?at=0&base=" + url.QueryEscape(`"old"`)},
		{"POST", "/tracks/" + id + "/favorite?base=" + url.QueryEscape(`"old"`)},
		{"DELETE", c.entries.path + "/0?base=" + url.QueryEscape(`"old"`)},
	} {
		if rec := w.send(w.viewer, request.method, request.path, "", nil); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Errorf("%s %s: %d %s", request.method, request.path, rec.Code, rec.Body)
		}
	}
	if rec := w.send(w.viewer, "DELETE", c.entries.path+"/9999?base=x", "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("removing a missing entry: %d", rec.Code)
	}
	w.check(c, "edits without a receipt")
}
