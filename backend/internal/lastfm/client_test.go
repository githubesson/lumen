package lastfm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSignatureMatchesAuthenticationSpec(t *testing.T) {
	params := url.Values{
		"api_key": {"xxxxxxxx"},
		"method":  {"auth.getSession"},
		"token":   {"xxxxxxx"},
		"format":  {"json"}, // explicitly excluded from the signature
	}
	if got, want := signature(params, "mysecret"), "68afb32bee072407a63b6c41f3e1e2b4"; got != want {
		t.Fatalf("signature = %q, want %q", got, want)
	}
}

func TestPlaybackReportsConnectionLookupFailure(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), "postgres://lumen@127.0.0.1:1/lumen")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	s := Service{Store: NewStore(pool)}
	user, track := uuid.New(), uuid.New()
	for _, err := range []error{s.NowPlaying(t.Context(), user, track), s.Scrobble(t.Context(), user, track, time.Now(), 120)} {
		if err == nil || errors.Is(err, ErrNotConnected) {
			t.Errorf("got %v, want the database error", err)
		}
	}
}

func TestScrobbleReportsIgnoredPlay(t *testing.T) {
	for _, tc := range []struct{ response, want string }{
		{`{"scrobbles":{"@attr":{"accepted":"0","ignored":"1"}}}`, "ignored"},
		{`{"scrobbles":{"@attr":{"accepted":"0","ignored":"1"},"scrobble":{"ignoredMessage":{"code":"3","#text":"Timestamp too old"}}}}`, "Timestamp too old"},
		{`{"scrobbles":{"@attr":{"accepted":0,"ignored":1},"scrobble":[{"ignoredMessage":{"code":3}}]}}`, "code 3"},
		{`{"scrobbles":{"@attr":{"accepted":"0","ignored":"0"}}}`, "did not confirm"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(tc.response))
		}))
		t.Cleanup(server.Close)
		client := NewClient(Config{APIKey: "key", SharedSecret: "secret", APIURL: server.URL})
		if err := client.Scrobble(t.Context(), "session", Track{}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("got %v, want an error containing %q", err, tc.want)
		}
	}
}

func TestScrobbleSendsSignedMetadata(t *testing.T) {
	var form url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		form = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"scrobbles":{"@attr":{"accepted":"1","ignored":"0"}}}`))
	}))
	defer server.Close()

	client := NewClient(Config{
		APIKey:       "key",
		SharedSecret: "secret",
		APIURL:       server.URL,
	})
	started := time.Unix(1_700_000_000, 0)
	err := client.Scrobble(context.Background(), "session", Track{
		Artist:      "Artist",
		Title:       "Track",
		Album:       "Album",
		TrackNumber: 4,
		DurationSec: 213,
		StartedAt:   started,
	})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"method":       "track.scrobble",
		"artist":       "Artist",
		"track":        "Track",
		"album":        "Album",
		"trackNumber":  "4",
		"duration":     "213",
		"timestamp":    "1700000000",
		"chosenByUser": "1",
		"api_key":      "key",
		"sk":           "session",
		"format":       "json",
		"api_sig":      "6576309f64320786128d1abed591af77",
	} {
		if got := form.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

}
