package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/discovery"
	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/models"
)

func TestDiscoveryWire(t *testing.T) {
	id := uuid.New()
	resp := discoveryMix(discovery.Mix{NextPage: 1, Tracks: []discovery.Track{
		{TrackListItem: library.TrackListItem{ID: id, Source: "local", Favorited: true}},
		{TrackListItem: library.TrackListItem{Source: "tidal", ExternalID: "123"}, SourceAlbumID: "42"},
	}})
	a, b := resp.Tracks[0], resp.Tracks[1]
	if a.ID != "local:"+id.String() || !a.Favorited || b.ID != "tidal:123" || b.SourceAlbumID != "42" || b.DBTrackID != "" || resp.NextPage != 1 {
		t.Fatalf("bad response: %+v", resp)
	}
	raw, err := json.Marshal(discoveryMix(discovery.Mix{}))
	if err != nil || !strings.Contains(string(raw), `"tracks":[]`) || strings.Contains(string(raw), "next_page") {
		t.Fatalf("bad empty response: %s %v", raw, err)
	}
}

func TestDiscoveryGuards(t *testing.T) {
	h := &Discovery{}
	for _, method := range []http.HandlerFunc{h.Home, h.Radio, h.Releases} {
		w := httptest.NewRecorder()
		method(w, httptest.NewRequest(http.MethodGet, "/api/discovery", nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("missing viewer: %d", w.Code)
		}
	}
	sessions := &activitySocketSessions{cookieName: "session", user: &models.User{ID: uuid.New()}}
	for _, query := range []string{"", "seed=bogus", "seed=tidal:", "seed=tidal:123&page=-1", "seed=tidal:123&page=x", "seed=tidal:123&page=4294967296"} {
		r := httptest.NewRequest(http.MethodGet, "/api/discovery/radio?"+query, nil)
		r.AddCookie(&http.Cookie{Name: "session", Value: "test"})
		w := httptest.NewRecorder()
		middleware.Authenticate(sessions)(http.HandlerFunc(h.Radio)).ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("invalid %q: %d", query, w.Code)
		}
	}
}
