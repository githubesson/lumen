package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/githubesson/lumen/internal/playlists"
)

func TestPlaylistTracksValidator(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		checkPlaylistValidator(t, func(w http.ResponseWriter, r *http.Request, rows []playlists.TrackDetail) {
			writePlaylistTracks(w, r, rows, playlists.TIDALQueue{})
		})
	})
	t.Run("preview", func(t *testing.T) {
		checkPlaylistValidator(t, func(w http.ResponseWriter, r *http.Request, rows []playlists.TrackDetail) {
			writePlaylistPreview(w, r, rows, 100)
		})
	})
}

func checkPlaylistValidator(t *testing.T, write func(http.ResponseWriter, *http.Request, []playlists.TrackDetail)) {
	t.Helper()
	resetCoverCache(t)
	// Leave jobs in the queue so even a single speculative fetch is visible.
	coverCache.warmOnce.Do(func() {})
	const cover = "https://resources.tidal.com/images/aa/640x640.jpg"
	rows := []playlists.TrackDetail{{Title: "Original", CoverURL: cover}, {Position: 1, CoverURL: "/local"}}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	first := httptest.NewRecorder()
	write(first, request, rows)
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag != `"`+digest(first.Body.Bytes())+`"` ||
		!strings.Contains(first.Body.String(), "/api/covers/remote?url="+url.QueryEscape(cover)) {
		t.Fatalf("first read: status %d, tag %q, body %s", first.Code, tag, first.Body)
	}
	checkWarm := func() {
		t.Helper()
		if got := len(coverCache.warmQueue); got != 1 {
			t.Fatalf("queued %d covers, want one", got)
		}
		if got := <-coverCache.warmQueue; got != "https://resources.tidal.com/images/aa/80x80.jpg" {
			t.Fatalf("warmed %q, want row thumbnail", got)
		}
	}
	checkWarm()
	request.Header.Set("If-None-Match", "W/"+tag)
	unchanged := httptest.NewRecorder()
	write(unchanged, request, rows)
	if unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 || unchanged.Header().Get("ETag") != tag {
		t.Fatalf("unchanged rows: status %d, body %q", unchanged.Code, unchanged.Body.String())
	}
	if got := len(coverCache.warmQueue); got != 0 {
		t.Fatalf("304 queued %d covers on a cold cache", got)
	}
	rows[0].Title = "Edited"
	edited := httptest.NewRecorder()
	write(edited, request, rows)
	if edited.Code != http.StatusOK || edited.Header().Get("ETag") == tag {
		t.Fatal("track metadata changes must invalidate the response")
	}
	checkWarm()
}

func TestPlaylistRemovalTagsSkipCoverWarming(t *testing.T) {
	resetCoverCache(t)
	coverCache.warmOnce.Do(func() {})
	rows := []playlists.TrackDetail{
		{CoverURL: "https://resources.tidal.com/images/aa/640x640.jpg"},
		{Position: 1, CoverURL: "https://resources.tidal.com/images/bb/640x640.jpg"},
	}
	list := makeTracksResp(rows, playlists.TIDALQueue{})
	if _, _, err := contentTag(list); err != nil || !list.remove(0) {
		t.Fatal("could not hash and edit the playlist")
	}
	_, receipt, err := contentTag(list)
	if err != nil {
		t.Fatal(err)
	}
	rows[1].Position = 0
	_, current, err := contentTag(makeTracksResp(rows[1:], playlists.TIDALQueue{}))
	if err != nil || current != receipt {
		t.Fatalf("receipt tag %q, current tag %q, error %v", receipt, current, err)
	}
	if got := len(coverCache.warmQueue); got != 0 {
		t.Fatalf("hashing the removal queued %d covers", got)
	}
}

type failedPlaylistWriter struct{ *httptest.ResponseRecorder }

func (failedPlaylistWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestPlaylistTracksSkipWarmingOnDisconnect(t *testing.T) {
	resetCoverCache(t)
	coverCache.warmOnce.Do(func() {})
	rows := []playlists.TrackDetail{{CoverURL: "https://resources.tidal.com/images/aa/640x640.jpg"}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	writePlaylistTracks(failedPlaylistWriter{httptest.NewRecorder()}, req, rows, playlists.TIDALQueue{})
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	writePlaylistTracks(httptest.NewRecorder(), req.WithContext(ctx), rows, playlists.TIDALQueue{})
	if got := len(coverCache.warmQueue); got != 0 {
		t.Fatalf("disconnected requests queued %d covers", got)
	}
}

func TestClientHas(t *testing.T) {
	for _, test := range []struct {
		sent string
		want bool
	}{
		{`"tag"`, true},
		{`W/"tag"`, true},
		{`"old", W/"tag"`, true},
		{`"old","tag","older"`, true},
		{`*`, true},
		{``, false},
		{`"old"`, false},
		{`tag`, false},
		// Commas belong to a tag as much as anything between its quotes.
		{`"old,*,tag"`, false},
		{`"old,", "tag"`, true},
		{`"old, W/"`, false},
		{`"old", *`, false},
		{`"tag`, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("If-None-Match", test.sent)
		if got := clientHas(r, `"tag"`); got != test.want {
			t.Errorf("If-None-Match: %s has it: %t, want %t", test.sent, got, test.want)
		}
	}
}

func TestClientHasMultipleFields(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Add("If-None-Match", `"old,tag"`)
	r.Header.Add("If-None-Match", `W/"current"`)
	if !clientHas(r, `"current"`) || clientHas(r, `"tag"`) {
		t.Fatal("expected a match in the second header field while preserving a quoted comma in the first")
	}
}
