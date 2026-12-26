package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlists"
)

const countBase = "X-Lumen-Playlist-Base"

func (w *listWorld) playlistUpdate(user, viewer uuid.UUID, etag, base string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/api/playlists/"+w.playlist.String()+"/tracks?play_counts=1", nil)
	r.AddCookie(&http.Cookie{Name: "session", Value: w.tokens[user]})
	if viewer != uuid.Nil {
		r.Header.Set("X-Lumen-Playlist-User", viewer.String())
	}
	if etag != "" {
		r.Header.Set("If-None-Match", "W/"+etag)
	}
	if base != "" {
		r.Header.Set(countBase, base)
	}
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, r)
	return rec
}

func TestPlaylistPlayCounts(t *testing.T) {
	w := newListWorld(t, 1)
	ctx := t.Context()
	store := playlists.NewStore(w.pool)
	path := "/playlists/" + w.playlist.String() + "/tracks"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	full := func(user uuid.UUID, tag, base string) *httptest.ResponseRecorder {
		t.Helper()
		got := w.playlistUpdate(user, user, tag, base)
		want := w.send(user, "GET", path, "", nil)
		if got.Code != 200 || got.Header().Get(countBase) == "" || got.Header().Get("ETag") != want.Header().Get("ETag") ||
			!bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
			t.Fatalf("want full playlist, got %d %.200s", got.Code, got.Body)
		}
		return got
	}
	// Repeated tracks and a hidden personal upload leave gaps in positions.
	must(store.AddTracks(ctx, w.playlist, []uuid.UUID{w.tracks[1]}, w.viewer))
	mustExec(t, w.pool, "UPDATE tracks SET owner_id=$1 WHERE id=$2", w.stranger, w.tracks[2])
	first := full(w.viewer, "", "")
	tag, base := first.Header().Get("ETag"), first.Header().Get(countBase)
	if got := w.playlistUpdate(w.viewer, w.viewer, tag, base); got.Code != 304 || got.Body.Len() != 0 {
		t.Fatal("expected 304")
	}
	cache := decodeList(t, first.Body.Bytes()).(map[string]any)
	for range 2 {
		must(library.NewStore(w.pool).RecordPlay(ctx, w.viewer, w.tracks[1], 1))
		got := w.playlistUpdate(w.viewer, w.viewer, tag, base)
		var update struct {
			Base, ETag string
			Counts     []int
		}
		must(json.Unmarshal(got.Body.Bytes(), &update))
		if got.Code != 200 || got.Header().Get("ETag") != "" || !strings.Contains(got.Header().Get("Cache-Control"), "no-store") ||
			!strings.Contains(got.Header().Get("Vary"), countBase) || update.Base != base || got.Header().Get(countBase) == base {
			t.Fatalf("bad count response: %v %.200s", got.Header(), got.Body)
		}
		rows := cache["tracks"].([]any)
		if len(update.Counts) != len(rows) {
			t.Fatalf("got %d counts for %d rows", len(update.Counts), len(rows))
		}
		for i, row := range rows {
			row.(map[string]any)["play_count"] = float64(update.Counts[i])
		}
		want := w.send(w.viewer, "GET", path, tag, nil)
		if update.ETag != want.Header().Get("ETag") || !reflect.DeepEqual(cache, decodeList(t, want.Body.Bytes())) {
			t.Fatal("reconstructed playlist differs from an ordinary conditional GET")
		}
		tag, base = update.ETag, got.Header().Get(countBase)
		if got := w.send(w.viewer, "GET", path, tag, nil); got.Code != 304 {
			t.Fatalf("reconstructed tag got %d", got.Code)
		}
	}

	// A mismatched marker, missing proxy headers or a different viewer must
	// never get the vector for this copy, even with identical visible rows.
	must(library.NewStore(w.pool).RecordPlay(ctx, w.viewer, w.tracks[1], 1))
	full(w.viewer, tag, first.Header().Get(countBase))
	full(w.viewer, tag, "")
	full(w.viewer, "", base)
	if got := w.playlistUpdate(w.viewer, uuid.Nil, tag, base); got.Code != 200 || got.Header().Get("ETag") == "" || got.Header().Get(countBase) != "" {
		t.Fatal("a proxy stripping the user header must get an ordinary list")
	}
	friend := full(w.friend, tag, base)
	if got := w.playlistUpdate(w.friend, w.viewer, tag, base); got.Code != 403 {
		t.Fatalf("different session: %d", got.Code)
	}
	must(store.SetCollaboratorRole(ctx, w.playlist, w.friend, playlists.RoleViewer))
	must(library.NewStore(w.pool).RecordPlay(ctx, w.friend, w.tracks[1], 1))
	full(w.friend, friend.Header().Get("ETag"), friend.Header().Get(countBase))
	must(store.RemoveCollaborator(ctx, w.playlist, w.friend))
	if got := w.playlistUpdate(w.friend, w.friend, tag, base); got.Code != 404 {
		t.Fatalf("revoked access: %d", got.Code)
	}

	// Each change on its own must send the new full representation.
	changed := func() {
		t.Helper()
		got := full(w.viewer, tag, base)
		tag, base = got.Header().Get("ETag"), got.Header().Get(countBase)
	}
	mustExec(t, w.pool, "UPDATE tracks SET owner_id=NULL WHERE id=$1", w.tracks[2])
	changed()
	mustExec(t, w.pool, "UPDATE tracks SET title='Edited' WHERE id=$1", w.tracks[1])
	changed()
	mustExec(t, w.pool, "UPDATE tidal_quality_checks SET status='failed' WHERE playlist_id=$1", w.playlist)
	changed()
	mustExec(t, w.pool, "UPDATE playlists SET tidal_auto_download=true WHERE id=$1", w.playlist)
	changed()
	must(store.RemoveTrackAt(ctx, w.playlist, len(w.tracks)))
	changed()
	order := slices.Clone(w.tracks)
	order[1], order[2] = order[2], order[1]
	must(store.ReplaceOrder(ctx, w.playlist, w.viewer, order))
	changed()
}
