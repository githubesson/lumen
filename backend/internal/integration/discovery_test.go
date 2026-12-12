package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/analysis"
	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/trackref"
)

// Exercise the real router and track reference resolver with the analysis
// worker stopped. Recommendations must be useful before anyone opts in.
func TestDiscoveryRoutes(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	member, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	shared := redteamTrack(t, ctx, pool, nil, nil)
	private := redteamTrack(t, ctx, pool, &other, nil)
	sessions := auth.NewSessionStore(pool, "session", false, time.Hour)
	router := httpapi.NewRouter(httpapi.Deps{
		DB: pool, Sessions: sessions, Library: library.NewStore(pool),
		Analysis: analysis.NewWorker(pool, nil), CoverSignKey: []byte("test-key"),
	})
	token, _, err := sessions.Create(ctx, member, httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, status, rec.Body)
		}
		return rec.Body.String()
	}
	call("GET", "/api/admin/analysis", "", http.StatusForbidden)
	call("POST", "/api/admin/analysis", `{"action":"enable"}`, http.StatusForbidden)
	call("GET", "/api/discovery/releases", "", http.StatusServiceUnavailable)
	home := call("GET", "/api/discovery", "", http.StatusOK)
	if strings.Contains(home, private.String()) || !strings.Contains(home, "Daily Mix 1") || !strings.Contains(home, "Release Radar") {
		t.Fatalf("unexpected discovery response: %s", home)
	}
	call("GET", "/api/discovery/radio?seed="+trackref.Local(private), "", http.StatusNotFound)
	radio := call("GET", "/api/discovery/radio?seed="+trackref.Local(shared), "", http.StatusOK)
	var got struct {
		Tracks []struct {
			ID string `json:"id"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal([]byte(radio), &got); err != nil || len(got.Tracks) == 0 || got.Tracks[0].ID != trackref.Local(shared) || strings.Contains(radio, private.String()) {
		t.Fatalf("unexpected station: %s (%v)", radio, err)
	}
}
