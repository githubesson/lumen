package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlistimport"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

type labTransport func(*http.Request) (*http.Response, error)

func (f labTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPlaylistImport(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	owner, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	local := redteamTrack(t, ctx, pool, nil, nil)
	hidden := redteamTrack(t, ctx, pool, &other, nil)
	if _, err := pool.Exec(ctx, `UPDATE tracks SET isrc=CASE WHEN id=$1 THEN 'USABC2200001' ELSE 'USABC2200002' END WHERE id=$1 OR id=$2`, local, hidden); err != nil {
		t.Fatal(err)
	}
	lab := labTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "music.lab86.io" || r.Header.Get("Cookie") != "" {
			t.Fatal("unexpected provider request")
		}
		var body string
		switch r.Method + " " + r.URL.Path {
		case "POST /api/share/from-url":
			raw, _ := io.ReadAll(r.Body)
			if string(raw) != `{"url":"https://music.apple.com/us/playlist/pl.example"}` {
				t.Fatal(string(raw))
			}
			body = `{"success":true,"data":{"shareId":"example_1","trackCount":4}}`
		case "GET /api/share/example_1":
			body = `{"success":true,"data":{"playlistName":"Drive","trackCount":4,"tracks":[{"name":"Local","isrc":"us-abc-22-00001"},{"name":"Remote","artist":"Band","duration_ms":90000,"isrc":"USABC2200002"},{"name":"Remote","artist":"Band","duration_ms":90000,"isrc":"USABC2200002"},{"name":"Unknown"}]}}`
		default:
			t.Fatalf("unexpected request %v", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	var calls atomic.Int32
	remoteID := fmt.Sprintf("%d", time.Now().UnixNano())
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/search/" {
			t.Errorf("unexpected TIDAL fetch: %v", r.URL)
		}
		if r.URL.Query().Get("s") == "Unknown" {
			fmt.Fprint(w, `{"data":{"items":[]}}`)
			return
		}
		fmt.Fprintf(w, `{"version":"2.10","data":{"items":[{"id":%s,"title":"Remote","artists":[{"name":"Band"}],"duration":90}]}}`, remoteID)
	}))
	defer proxy.Close()
	sessions := auth.NewSessionStore(pool, "session", false, time.Hour)
	store := playlists.NewStore(pool)
	router := httpapi.NewRouter(httpapi.Deps{DB: pool, Sessions: sessions, Playlists: store, Library: library.NewStore(pool), TIDAL: tidal.NewClient(tidal.Config{HifiAPIURL: proxy.URL}), PlaylistTransport: lab, StartJob: func(f func()) { f() }})
	signIn := func(id uuid.UUID) string {
		token, _, err := sessions.Create(ctx, id, httptest.NewRequest("GET", "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	me, them := signIn(owner), signIn(other)
	call := func(token, method, suffix, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/playlist-imports"+suffix, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s => %d %s", method, suffix, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	call(me, "POST", "", `{"url":"http://example.org"}`, 400)
	start := func() string {
		var started struct{ ID string }
		raw := call(me, "POST", "", `{"url":"https://music.apple.com/us/playlist/name/pl.example?share=secret","tidal":true}`, 202)
		if err := json.Unmarshal([]byte(raw), &started); err != nil {
			t.Fatal(err)
		}
		return "/" + started.ID
	}
	path := start()
	call(them, "GET", path, "", 404)
	call(them, "POST", path+"/keep-alive", "", 404)
	call(me, "POST", path+"/keep-alive", "", 204)
	call(them, "DELETE", path, "", 404)
	raw := call(me, "GET", path, "", 200)
	var result struct{ Preview playlistimport.Preview }
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	rows := result.Preview.Rows
	if len(rows) != 4 || rows[0].Match == nil || rows[0].Match.ID != trackref.Local(local) || rows[1].Match == nil || rows[1].Match.ID != "tidal:"+remoteID || rows[1].Review || rows[2].Match == nil || rows[3].Match != nil || calls.Load() != 2 {
		t.Fatalf("bad preview: %s (%d calls)", raw, calls.Load())
	}
	if msg := call(me, "POST", path, fmt.Sprintf(`{"name":"Bad","track_ids":["%s"]}`, hidden), 404); !strings.Contains(msg, "Selected track 1") {
		t.Fatal(msg)
	}
	call(me, "POST", path, fmt.Sprintf(`{"name":"Bad","track_ids":["%s"],"positions":[5]}`, hidden), 400)
	if msg := call(me, "POST", path, fmt.Sprintf(`{"name":"Bad","track_ids":["%s"],"positions":[4]}`, hidden), 404); !strings.Contains(msg, "Track 4 (Unknown)") {
		t.Fatal(msg)
	}
	payload := fmt.Sprintf(`{"name":" My mix ","track_ids":["%s","tidal:%s","tidal:%s"]}`, local, remoteID, remoteID)
	call(them, "POST", path, payload, 404)
	var saved struct {
		ID               uuid.UUID
		Name, Visibility string
	}
	raw = call(me, "POST", path, payload, 201)
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), "DELETE FROM playlists WHERE id=$1", saved.ID)
		pool.Exec(context.Background(), "DELETE FROM tracks WHERE source='tidal' AND external_id=$1", remoteID)
	})
	if saved.Name != "My mix" || saved.Visibility != "private" || !strings.Contains(call(me, "POST", path, payload, 200), saved.ID.String()) || calls.Load() != 2 {
		t.Fatal(raw)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM playlist_tracks WHERE playlist_id=$1 AND ((position=0 AND track_id=$2) OR (position IN (1,2) AND tidal_origin=$3))`, saved.ID, local, remoteID).Scan(&count); err != nil || count != 3 {
		t.Fatalf("entries: %d %v", count, err)
	}
	// A second preview can return less metadata than an existing track.
	// Neither saving nor a concurrent insert may erase its full details.
	path = start()
	if _, err := pool.Exec(ctx, `UPDATE tracks SET year=2022, isrc='USABC2200002' WHERE source='tidal' AND external_id=$1`, remoteID); err != nil {
		t.Fatal(err)
	}
	var second struct{ ID uuid.UUID }
	if err := json.Unmarshal([]byte(call(me, "POST", path, payload, 201)), &second); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), "DELETE FROM playlists WHERE id=$1", second.ID) })
	if _, err := library.NewStore(pool).InsertRemoteTracks(ctx, []library.RemoteTrackInput{{Source: "tidal", ExternalID: remoteID, Title: "Partial"}}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tracks WHERE source='tidal' AND external_id=$1 AND title='Remote' AND year=2022 AND isrc='USABC2200002'`, remoteID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("existing track was overwritten: %d %v", count, err)
	}
	path = start()
	call(me, "DELETE", path, "", 204)
	call(me, "GET", path, "", 404)
}
