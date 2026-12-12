package discovery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/tidal"
)

func TestLiveReleaseRadar(t *testing.T) {
	var lookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/lumen/search/artists":
			switch q.Get("q") {
			case "One":
				fmt.Fprint(w, `{"data":{"items":[{"id":99,"name":"One more"},{"id":1,"name":"ONE"}]}}`)
			case "Two":
				fmt.Fprint(w, `{"data":{"items":[{"id":2,"name":"Two"},{"id":22,"name":"Two"}]}}`)
			case "Three":
				fmt.Fprint(w, `{"data":{"items":[{"id":3,"name":"Three cover band"}]}}`)
			case "Four":
				w.WriteHeader(http.StatusBadGateway)
			default:
				t.Errorf("unexpected artist %s", r.URL)
			}
		case "/lumen/artist":
			if q.Get("id") != "1" {
				t.Errorf("looked up ambiguous artist %s", r.URL)
			}
			fmt.Fprint(w, `{"artist":{"name":"One"},"albums":{"items":[
				{"id":30,"title":"Old","artist":{"id":1,"name":"One"},"releaseDate":"2025-12-18"},
				{"id":31,"title":"Future","artist":{"id":1,"name":"One"},"releaseDate":"2026-01-16"},
				{"id":32,"title":"Unknown date","artist":{"id":1,"name":"One"},"releaseDate":"2026"},
				{"id":33,"title":"Other artist","artist":{"id":4,"name":"Four"},"releaseDate":"2026-01-15"},
				{"id":34,"title":"New","artist":{"id":1,"name":"One"},"releaseDate":"2026-01-14"},
				{"id":35,"title":"New","artist":{"id":1,"name":"One"},"releaseDate":"2026-01-14","explicit":true},
				{"id":36,"title":"Also new","artist":{"id":1,"name":"One"},"releaseDate":"2025-12-19"}
			]},"tracks":[],"failed_sections":["singles"]}`)
		case "/album/":
			lookups.Add(1)
			if q.Get("limit") != "5" || q.Get("offset") != "0" {
				t.Errorf("unexpected paging: %s", r.URL)
			}
			switch q.Get("id") {
			case "35":
				fmt.Fprint(w, `{"data":{"id":35,"title":"New","items":[{"item":{"id":90,"title":"No audio","duration":0}},{"item":{"id":91,"title":"New track","duration":180}},{"item":{"id":92,"title":"Track two","duration":181}}]}}`)
			case "36":
				fmt.Fprint(w, `{"data":{"id":36,"title":"Also new","items":[{"item":{"id":93,"title":"New track","duration":190}}]}}`)
			default:
				t.Errorf("unexpected album request %s", r.URL)
			}
		default:
			t.Errorf("unexpected URL %s", r.URL)
		}
	}))
	defer server.Close()
	client := tidal.NewClient(tidal.Config{HifiAPIURL: server.URL})
	day := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	tracks, warnings, err := liveReleases(t.Context(), client, []string{"One", "Two", "Three", "Four"}, day)
	if err != nil || len(tracks) != 2 || tracks[0].ID != "91" || tracks[1].ID != "93" || lookups.Load() != 2 {
		t.Fatalf("tracks=%+v warnings=%v err=%v requests=%d", tracks, warnings, err, lookups.Load())
	}
	if len(warnings) != 4 || !strings.Contains(warnings[0], "One") || !strings.Contains(warnings[3], "Four") {
		t.Fatalf("partial failures lost: %v", warnings)
	}
}

func TestLiveReleaseBudget(t *testing.T) {
	var albumCount, active atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if active.Add(1) > 3 {
			t.Error("too many parallel requests")
		}
		defer active.Add(-1)
		switch r.URL.Path {
		case "/lumen/search/artists":
			fmt.Fprint(w, `{"data":{"items":[{"id":1,"name":"Artist"}]}}`)
		case "/lumen/artist":
			fmt.Fprint(w, `{"albums":{"items":[
			{"id":1,"title":"First","releaseDate":"2026-01-15","artist":{"id":1,"name":"Artist"}},
			{"id":2,"title":"Second","releaseDate":"2026-01-14","artist":{"id":1,"name":"Artist"}},
			{"id":3,"title":"Third","releaseDate":"2026-01-13","artist":{"id":1,"name":"Artist"}}
		]},"tracks":[],"failed_sections":[]}`)
		case "/album/":
			albumCount.Add(1)
			id := r.URL.Query().Get("id")
			fmt.Fprintf(w, `{"data":{"id":%s,"title":"Album","items":[{"item":{"id":%s,"title":"Track","duration":100}}]}}`, id, id)
		}
	}))
	defer server.Close()
	client := tidal.NewClient(tidal.Config{HifiAPIURL: server.URL})
	day := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	names := []string{"Artist", "Artist", "Artist", "Artist", "Artist"}
	tracks, warnings, err := liveReleases(t.Context(), client, names, day)
	if err != nil || len(warnings) > 0 || len(tracks) != 2 || albumCount.Load() != artistLimit*albumsPerArtist {
		t.Fatalf("deduplication or request cap: %v %v %v requests=%d", tracks, warnings, err, albumCount.Load())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tracks, warnings, err = liveReleases(ctx, client, names, day)
	if err != nil || len(tracks) > 0 || len(warnings) != len(names) {
		t.Fatalf("cancellation lost: %v %v %v", tracks, warnings, err)
	}
	_, _, err = liveReleases(t.Context(), tidal.NewClient(tidal.Config{}), names, day)
	if !errors.Is(err, tidal.ErrNotConfigured) {
		t.Fatalf("unconfigured client: %v", err)
	}
}
