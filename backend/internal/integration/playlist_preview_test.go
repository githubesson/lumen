package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/playlists"
)

func TestPlaylistTrackPreview(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	owner, viewer := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	s := newListServer(t, pool, owner, viewer)
	store := playlists.NewStore(pool)
	hidden := redteamTrack(t, ctx, pool, &owner, nil)
	deleted := redteamTrack(t, ctx, pool, nil, nil)
	personal := redteamTrack(t, ctx, pool, &viewer, nil)
	song := redteamTrack(t, ctx, pool, nil, nil)
	p, err := store.Create(ctx, owner, "Pinned", "", playlists.VisibilityCollaborative)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Delete(ctx, p.ID)
	path := "/playlists/" + p.ID.String() + "/tracks"
	preview := path + "?preview=1&limit=2"
	if got := s.send(viewer, "GET", preview, "", nil); got.Code != http.StatusNotFound {
		t.Fatalf("non-member got %d: %s", got.Code, got.Body)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO playlist_collaborators(playlist_id,user_id,role,status)
		VALUES($1,$2,'viewer','accepted')`, p.ID, viewer); err != nil {
		t.Fatal(err)
	}
	if err := store.AddTracks(ctx, p.ID, []uuid.UUID{hidden, deleted}, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tracks SET deleted_at = NOW() WHERE id = $1`, deleted); err != nil {
		t.Fatal(err)
	}
	empty := s.send(viewer, "GET", preview, "", nil)
	if empty.Code != http.StatusOK || empty.Body.String() != `{"tracks":[],"total":0}` {
		t.Fatalf("hidden-only preview: %d %s", empty.Code, empty.Body)
	}
	if err := store.AddTracks(ctx, p.ID, []uuid.UUID{song, personal, song}, owner); err != nil {
		t.Fatal(err)
	}

	type response struct {
		Tracks []json.RawMessage `json:"tracks"`
		Total  *int              `json:"total"`
		Queued *int              `json:"tidal_queued"`
	}
	full := s.send(viewer, "GET", path, "", nil)
	fullTag := full.Header().Get("ETag")
	var all response
	if err := json.Unmarshal(full.Body.Bytes(), &all); err != nil || len(all.Tracks) != 3 || all.Total != nil || all.Queued == nil || fullTag == "" {
		t.Fatalf("full list: %d %s", full.Code, full.Body)
	}
	short := s.send(viewer, "GET", preview, fullTag, nil)
	var page response
	if err := json.Unmarshal(short.Body.Bytes(), &page); err != nil || short.Code != http.StatusOK ||
		page.Total == nil || *page.Total != 3 || len(page.Tracks) != 2 || page.Queued != nil ||
		!bytes.Equal(page.Tracks[0], all.Tracks[0]) || !bytes.Equal(page.Tracks[1], all.Tracks[1]) {
		t.Fatalf("preview: %d %s", short.Code, short.Body)
	}
	shortTag := short.Header().Get("ETag")
	if got := s.send(viewer, "GET", path, shortTag, nil); shortTag == "" || got.Code != http.StatusOK || got.Header().Get("ETag") != fullTag {
		t.Fatalf("preview validator affected full list: %d %s", got.Code, got.Body)
	}
	for _, suffix := range []string{"", "?limit=1", "?preview=0&limit=1"} {
		if got := s.send(viewer, "GET", path+suffix, fullTag, nil); got.Code != http.StatusNotModified {
			t.Fatalf("full read %q: %d %s", suffix, got.Code, got.Body)
		}
	}
	for _, limit := range []string{"", "0", "-1", "101", "bad"} {
		if got := s.send(viewer, "GET", path+"?preview=1&limit="+limit, "", nil); got.Code != http.StatusBadRequest {
			t.Fatalf("preview limit %q: %d %s", limit, got.Code, got.Body)
		}
	}
	// A change outside the page changes the count and its validator.
	if err := store.AddTracks(ctx, p.ID, []uuid.UUID{song}, owner); err != nil {
		t.Fatal(err)
	}
	updated := s.send(viewer, "GET", preview, shortTag, nil)
	if updated.Code != http.StatusOK || !bytes.Contains(updated.Body.Bytes(), []byte(`"total":4`)) {
		t.Fatalf("appended preview: %d %s", updated.Code, updated.Body)
	}
}
