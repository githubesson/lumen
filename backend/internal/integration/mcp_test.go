package integration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/githubesson/lumen/internal/tidal"
)

type mcpBearer string

func (key mcpBearer) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+string(key))
	return http.DefaultTransport.RoundTrip(r)
}

// Exercise discovery and tools over real Streamable HTTP, including between
// calls by different keys on the same server.
func TestMCP(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	owner, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	root := t.TempDir()
	lib := library.NewStore(pool)
	pls := playlists.NewStore(pool)
	sessions := auth.NewSessionStore(pool, "session", false, time.Hour)
	keys := auth.NewAPIKeyStore(pool)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/search" || r.URL.Query().Get("track_name") != "Song" || r.URL.Query().Get("artist_name") != "Singer" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"trackName":"Song","artistName":"Singer","syncedLyrics":"[00:02.00]Test line"}]`)
	}))
	defer provider.Close()
	t.Setenv("LRCLIB_BASE", provider.URL)
	t.Setenv("GENIUS_BASE", provider.URL)
	router := httpapi.NewRouter(httpapi.Deps{
		DB: pool, Sessions: sessions, APIKeys: keys, Library: lib, Playlists: pls, CoverSignKey: []byte("test"),
		Ingest:           &ingest.Service{DB: pool, Library: lib, Storage: storage.NewLocal(root), MusicRoot: root},
		TIDAL:            tidal.NewClient(tidal.Config{HifiAPIURL: provider.URL}),
		UploadQuotaBytes: 600000, PublicHosts: []string{"music.example.com"},
	})
	server := httptest.NewServer(router)
	defer server.Close()
	client := func(id uuid.UUID) (*mcp.ClientSession, string, auth.APIKey, string) {
		t.Helper()
		cookie, _, err := sessions.Create(ctx, id, httptest.NewRequest("GET", "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		key, listed, err := keys.Create(ctx, id, auth.HashToken(cookie), "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		cl := mcp.NewClient(&mcp.Implementation{Name: "integration", Version: "1"}, nil)
		s, err := cl.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/api/mcp", HTTPClient: &http.Client{Transport: mcpBearer(key), Timeout: 10 * time.Second}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s, key, listed, cookie
	}
	a, key, listed, cookie := client(owner)
	b, _, _, _ := client(other)
	t.Run("protocol and authentication", func(t *testing.T) {
		for _, token := range []string{"", "lumen_invalid"} {
			req := httptest.NewRequest("POST", "/api/mcp", nil)
			req.AddCookie(&http.Cookie{Name: "session", Value: cookie})
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != 401 || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Fatalf("authentication: %d %v", rec.Code, rec.Header())
			}
		}
		for _, tc := range []struct {
			origin, body string
			status       int
		}{
			{"https://foreign.example", "{}", 403},
			{"", strings.Repeat("x", 1<<20+1), 413},
		} {
			req := httptest.NewRequest("POST", "/api/mcp", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Errorf("status %d, want %d", rec.Code, tc.status)
			}
		}
		// Reject discovery batches before the SDK dispatches any messages.
		// Leading whitespace spans several reads, and old clients can omit
		// the protocol header entirely.
		for _, version := range []string{"", "2025-03-26", "2025-11-25"} {
			const batch = `[{"jsonrpc":"2.0","id":1,"method":"tools/list"},{"jsonrpc":"2.0","id":2,"method":"tools/list"}]`
			req := httptest.NewRequest("POST", "/api/mcp", strings.NewReader(strings.Repeat(" \t\r\n", 1024)+batch))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if version != "" {
				req.Header.Set("MCP-Protocol-Version", version)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "one JSON-RPC message") {
				t.Errorf("discovery batch with version %q: %d %.150s", version, rec.Code, rec.Body.String())
			}
		}
		// A same-host proxy can reach Lumen over loopback while preserving
		// its public Host header. Also exercise a pre-2026 MCP client.
		for host, status := range map[string]int{"music.example.com": 200, "other.example.com": 403} {
			const body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_playlists","arguments":{}}}`
			req, err := http.NewRequest("POST", server.URL+"/api/mcp", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("MCP-Protocol-Version", "2025-11-25")
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != status {
				t.Errorf("Host %s: got %d, want %d", host, res.StatusCode, status)
				continue
			}
			if status == 200 {
				if header := res.Header.Get("Cache-Control"); !strings.Contains(header, "no-store") {
					t.Errorf("MCP reply can be cached: %q", header)
				}
				var reply struct {
					Result struct {
						StructuredContent map[string]any `json:"structuredContent"`
					} `json:"result"`
				}
				if err := json.NewDecoder(res.Body).Decode(&reply); err != nil || reply.Result.StructuredContent["playlists"] == nil {
					t.Fatalf("legacy response: %v %v", reply, err)
				}
			}
		}
		tools, err := a.ListTools(ctx, nil)
		if err != nil || len(tools.Tools) != 11 {
			t.Fatalf("discovery: %+v %v", tools, err)
		}
	})
	type args = map[string]any
	call := func(cl *mcp.ClientSession, name string, in args, wantErr bool) args {
		t.Helper()
		out, err := cl.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: in})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if out.IsError != wantErr {
			t.Fatalf("%s: isError=%t content=%.200s", name, out.IsError, out.Content[0].(*mcp.TextContent).Text)
		}
		if wantErr {
			if msg := out.Content[0].(*mcp.TextContent).Text; strings.Contains(msg, "internal error") {
				t.Fatalf("%s: expected a specific tool error, got %q", name, msg)
			}
			return nil
		}
		return out.StructuredContent.(args)
	}
	t.Run("playlists", func(t *testing.T) {
		call(a, "search", args{"query": "bad\x00query"}, true)
		call(a, "create_playlist", args{"name": "bad\x00name"}, true)
		call(a, "create_playlist", args{"name": "Queue", "description": "bad\x00text"}, true)
		x, y := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, nil, nil)
		private := redteamTrack(t, ctx, pool, &other, nil)
		created := call(a, "create_playlist", args{"name": "Queue"}, false)
		id := created["id"].(string)
		if created["visibility"] != "private" {
			t.Fatalf("created: %v", created)
		}
		list := call(a, "list_playlists", args{}, false)
		if len(list["playlists"].([]any)) != 1 {
			t.Fatalf("list: %v", list)
		}
		call(b, "get_playlist", args{"playlist_id": id}, true)
		add := args{"playlist_id": id, "track_ids": []string{x.String(), y.String(), x.String()}}
		call(b, "add_to_playlist", add, true)
		call(a, "add_to_playlist", args{"playlist_id": id, "track_ids": []string{private.String()}}, true)
		call(a, "add_to_playlist", add, false)
		call(a, "remove_from_playlist", args{"playlist_id": id, "position": 1 << 31, "track_id": x.String()}, true)
		call(a, "remove_from_playlist", args{"playlist_id": id, "position": 0, "track_id": "tidal:%00"}, true)
		call(a, "reorder_playlist", args{"playlist_id": id, "track_ids": []string{"tidal:%ff"}}, true)
		call(a, "reorder_playlist", args{"playlist_id": id, "track_ids": []string{x.String(), y.String()}}, true)
		call(a, "reorder_playlist", args{"playlist_id": id, "track_ids": []string{y.String(), x.String(), x.String()}}, false)
		read := call(a, "get_playlist", args{"playlist_id": id, "offset": 1, "limit": 1}, false)
		tracks := read["tracks"].([]any)
		if read["next_offset"] != json.Number("2") || len(tracks) != 1 || tracks[0].(args)["track_id"] != "local:"+x.String() || tracks[0].(args)["position"] != json.Number("1") {
			t.Fatalf("page: %v", read)
		}
		del := args{"playlist_id": id, "position": 1, "track_id": y.String()}
		call(a, "remove_from_playlist", del, true)
		del["track_id"] = "local:" + x.String()
		call(a, "remove_from_playlist", del, false)
		rows, _, err := pls.TracksWithQueue(ctx, uuid.MustParse(id), owner)
		if err != nil || len(rows) != 2 || rows[0].TrackID != y || rows[1].TrackID != x {
			t.Fatalf("rows: %v %v", rows, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE playlists SET visibility='collaborative' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO playlist_collaborators(playlist_id,user_id,role,status) VALUES($1,$2,'viewer','accepted')`, id, other); err != nil {
			t.Fatal(err)
		}
		call(b, "get_playlist", args{"playlist_id": id}, false)
		call(b, "remove_from_playlist", del, true)
		call(b, "add_to_playlist", add, true)
	})
	t.Run("edit around a hidden personal entry", func(t *testing.T) {
		x, y := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, nil, nil)
		hidden := redteamTrack(t, ctx, pool, &owner, nil)
		p, err := pls.CreateWithTracks(ctx, owner, "Shared", []uuid.UUID{x, hidden})
		if err != nil {
			t.Fatal(err)
		}
		id := p.ID.String()
		mustExec(t, pool, `UPDATE playlists SET visibility='collaborative' WHERE id=$1`, id)
		mustExec(t, pool, `INSERT INTO playlist_collaborators(playlist_id,user_id,role,status) VALUES($1,$2,'editor','accepted')`, id, other)
		call(b, "add_to_playlist", args{"playlist_id": id, "track_ids": []string{y.String()}}, false)
		visible := call(b, "get_playlist", args{"playlist_id": id}, false)["tracks"].([]any)
		if len(visible) != 2 || visible[1].(args)["position"] != json.Number("2") {
			t.Fatalf("editor view: %v", visible)
		}
		call(b, "remove_from_playlist", args{"playlist_id": id, "position": 1, "track_id": hidden.String()}, true)
		call(b, "reorder_playlist", args{"playlist_id": id, "track_ids": []string{hidden.String(), y.String(), x.String()}}, true)
		call(b, "reorder_playlist", args{"playlist_id": id, "track_ids": []string{y.String(), x.String()}}, false)
		call(b, "remove_from_playlist", args{"playlist_id": id, "position": 2, "track_id": x.String()}, false)
		all := call(a, "get_playlist", args{"playlist_id": id}, false)["tracks"].([]any)
		if len(all) != 2 || all[0].(args)["track_id"] != "local:"+y.String() || all[1].(args)["track_id"] != "local:"+hidden.String() {
			t.Fatalf("owner view: %v", all)
		}
	})
	t.Run("edit remote entries before a downloaded copy is adopted", func(t *testing.T) {
		remote, saved := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, nil, nil)
		tid := uuid.NewString()
		mustExec(t, pool, `UPDATE tracks SET source='tidal',external_id=$2,library_visible=false WHERE id=$1`, remote, tid)
		p, err := pls.CreateWithTracks(ctx, owner, "Downloads", []uuid.UUID{remote})
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, pool, `INSERT INTO tidal_downloads(tidal_id,status,local_track_id) VALUES($1,'existing',$2)`, tid, saved)
		t.Cleanup(func() { pool.Exec(ctx, `DELETE FROM tidal_downloads WHERE tidal_id=$1`, tid) })
		// During this window a new addition should use the saved copy, while
		// edits must still address the existing remote entry independently.
		id := p.ID.String()
		call(a, "add_to_playlist", args{"playlist_id": id, "track_ids": []string{"tidal:" + tid + "%00"}}, true)
		call(a, "add_to_playlist", args{"playlist_id": id, "track_ids": []string{"tidal:" + tid}}, false)
		rows := call(a, "get_playlist", args{"playlist_id": id}, false)["tracks"].([]any)
		if len(rows) != 2 || rows[0].(args)["track_id"] != "tidal:"+tid || rows[1].(args)["track_id"] != "local:"+saved.String() {
			t.Fatalf("unexpected playlist rows: %v", rows)
		}
		call(a, "reorder_playlist", args{"playlist_id": id, "track_ids": []string{saved.String(), "tidal:" + tid}}, false)
		call(a, "remove_from_playlist", args{"playlist_id": id, "position": 0, "track_id": "tidal:" + tid}, true)
		call(a, "remove_from_playlist", args{"playlist_id": id, "position": 1, "track_id": "tidal:" + tid}, false)
	})
	t.Run("remote download paths", func(t *testing.T) {
		remote := redteamTrack(t, ctx, pool, nil, nil)
		tid := fmt.Sprint(time.Now().UnixNano())
		mustExec(t, pool, `UPDATE tracks SET source='tidal',external_id=$2,library_visible=false WHERE id=$1`, remote, tid)
		for _, id := range []string{"tidal:" + tid, remote.String()} {
			file := call(a, "get_file", args{"track_id": id}, false)
			if file["download_path"] != "/api/tracks/tidal:"+tid+"/stream?download=1" {
				t.Fatalf("remote path: %v", file)
			}
			call(a, "get_file", args{"track_id": id, "max_bytes": 4}, true)
		}
	})
	t.Run("upload, search and retrieve", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "TestSong.wav")
		writeWAV(t, path, uuid.NewString(), 2)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		const split = 512 << 10
		encoded := base64.StdEncoding.EncodeToString
		call(a, "upload_file", args{"filename": "../bad.wav", "data_base64": "YQ=="}, true)
		in := args{"filename": "TestSong.wav", "data_base64": encoded(data[:4]), "total_bytes": len(data)}
		cancelID := call(a, "upload_file", in, false)["upload_id"]
		cancel := args{"upload_id": cancelID}
		call(b, "cancel_upload", cancel, true)
		call(a, "cancel_upload", cancel, false)
		call(a, "cancel_upload", cancel, true)
		in["upload_id"] = uuid.NewString()
		first := call(a, "upload_file", in, false)
		if retry := call(a, "upload_file", in, false); retry["upload_id"] != first["upload_id"] || retry["next_offset"] != first["next_offset"] {
			t.Fatal("first chunk retry changed the transfer")
		}
		in["offset"], in["data_base64"] = first["next_offset"], encoded(data[4:split+4])
		part := call(a, "upload_file", in, false)
		if retry := call(a, "upload_file", in, false); retry["next_offset"] != part["next_offset"] {
			t.Fatal("retry advanced the offset")
		}
		in["data_base64"] = encoded([]byte{1, 2, 3})
		call(a, "upload_file", in, true)
		in["offset"], in["data_base64"] = part["next_offset"], encoded(data[split+4:])
		call(b, "upload_file", in, true)
		second, _, _, _ := client(owner)
		call(second, "upload_file", in, true)
		complete := call(a, "upload_file", in, false)
		if complete["complete"] != true || complete["inserted"] != true {
			t.Fatalf("upload: %v", complete)
		}
		if retry := call(a, "upload_file", in, false); retry["track_id"] != complete["track_id"] || retry["inserted"] != true {
			t.Fatal("lost the final receipt")
		}
		call(second, "upload_file", in, true)
		call(a, "cancel_upload", args{"upload_id": in["upload_id"]}, true)
		call(a, "upload_file", args{"filename": "More.wav", "data_base64": encoded(data[:100000])}, true)
		// The same client may always supply a UUID, even for one-call uploads.
		small := filepath.Join(t.TempDir(), "Short.wav")
		writeWAV(t, small, uuid.NewString(), 1)
		short, err := os.ReadFile(small)
		if err != nil {
			t.Fatal(err)
		}
		one := args{"filename": "Short.wav", "data_base64": encoded(short), "upload_id": uuid.NewString()}
		done := call(b, "upload_file", one, false)
		if retry := call(b, "upload_file", one, false); retry["track_id"] != done["track_id"] || retry["inserted"] != true {
			t.Fatal("lost the single-call receipt")
		}
		id := complete["track_id"].(string)
		for _, tc := range []struct {
			client *mcp.ClientSession
			count  int
		}{{a, 1}, {b, 0}} {
			hits := call(tc.client, "search", args{"query": "TestSong"}, false)["tracks"].([]any)
			if len(hits) != tc.count {
				t.Fatalf("results: %v", hits)
			}
		}
		call(b, "get_file", args{"track_id": id}, true)
		meta := call(a, "get_file", args{"track_id": id}, false)
		if meta["download_path"] != "/api/tracks/"+id+"/stream?download=1" || meta["data_base64"] != nil {
			t.Fatalf("metadata: %v", meta)
		}
		call(a, "get_file", args{"track_id": id, "max_bytes": 1, "file_version": "stale"}, true)
		var got []byte
		for len(got) < len(data) {
			page := call(a, "get_file", args{"track_id": "local:" + id, "max_bytes": split, "offset": len(got), "file_version": meta["file_version"]}, false)
			chunk, err := base64.StdEncoding.DecodeString(page["data_base64"].(string))
			if err != nil || len(chunk) == 0 || len(chunk) > split {
				t.Fatal("bad chunk")
			}
			got = append(got, chunk...)
			if page["complete"] != (len(got) == len(data)) {
				t.Fatal("wrong completion flag")
			}
		}
		if !bytes.Equal(got, data) {
			t.Fatal("audio changed during transfer")
		}
	})
	t.Run("lyrics", func(t *testing.T) {
		out := call(a, "get_lyrics", args{"title": "Song", "artist": "Singer"}, false)
		if out["provider"] != "lrclib" || out["lyrics"].(args)["syncedLyrics"] != "[00:02.00]Test line" {
			t.Fatalf("lyrics: %v", out)
		}
	})
	if err := keys.Delete(ctx, owner, listed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ListTools(ctx, nil); err == nil {
		t.Fatal("revoked key still works")
	}
}
