package integration

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/lastfm"
	"github.com/githubesson/lumen/internal/library"
)

func TestLastFMStatusReportsIgnoredPlayUntilSuccess(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	user := redteamUser(t, ctx, pool)
	track := redteamTrack(t, ctx, pool, nil, nil)
	credit(t, ctx, pool, track, pageArtist(t, ctx, pool, "Band"))
	mustExec(t, pool, "UPDATE tracks SET duration_ms=120000 WHERE id=$1", track)
	responses := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case response := <-responses:
			_, _ = w.Write([]byte(response))
		default:
			t.Error("unexpected Last.fm request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	svc := lastfm.Service{
		Store: lastfm.NewStore(pool), Library: library.NewStore(pool),
		Client: lastfm.NewClient(lastfm.Config{APIURL: server.URL, APIKey: "test", SharedSecret: "test"}),
	}
	if err := svc.NowPlaying(ctx, user, track); !errors.Is(err, lastfm.ErrNotConnected) {
		t.Fatalf("no connection returned %v", err)
	}
	// Older releases stored an empty string after a successful submission.
	mustExec(t, pool, "INSERT INTO lastfm_connections(user_id, session_key, last_error) VALUES($1, 'test', '')", user)
	const (
		unavailable = `{"error":11,"message":"Service unavailable"}`
		ignored     = `{"scrobbles":{"@attr":{"accepted":"0","ignored":"1"},"scrobble":{"ignoredMessage":{"#text":"Timestamp too old"}}}}`
		accepted    = `{"scrobbles":{"@attr":{"accepted":"1","ignored":"0"}}}`
		ignoredErr  = "last.fm ignored the scrobble: Timestamp too old"
	)
	for i, step := range []struct {
		method, response string
		wantErr          bool
		lastError        string
	}{
		{"now playing", unavailable, true, "last.fm error 11: Service unavailable"},
		{"now playing", "{}", false, ""},
		{"scrobble", ignored, true, ignoredErr},
		{"now playing", "{}", false, ignoredErr},
		{"now playing", unavailable, true, ignoredErr},
		{"now playing", "{}", false, ignoredErr},
		{"scrobble", accepted, false, ""},
	} {
		responses <- step.response
		var err error
		if step.method == "scrobble" {
			err = svc.Scrobble(ctx, user, track, time.Now(), 90)
		} else {
			err = svc.NowPlaying(ctx, user, track)
		}
		if step.wantErr != (err != nil) {
			t.Fatalf("step %d %s: got %v", i, step.method, err)
		}
		status, err := svc.Status(ctx, user)
		if err != nil || !status.Connected || status.LastError != step.lastError {
			t.Fatalf("step %d %s: status=%+v, %v, want %q", i, step.method, status, err, step.lastError)
		}
	}
}

func TestLastFMReconnectClearsSubmissionErrors(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	user := redteamUser(t, ctx, pool)
	store := lastfm.NewStore(pool)
	mustExec(t, pool, "INSERT INTO lastfm_connections(user_id) VALUES($1)", user)
	setErrors := func() {
		mustExec(t, pool, `UPDATE lastfm_connections SET last_error = 'scrobble',
			now_playing_error = 'now playing' WHERE user_id = $1`, user)
	}
	setErrors()
	if err := store.Begin(ctx, user, "token", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if conn, err := store.Get(ctx, user); err != nil || conn.LastError != "" {
		t.Fatalf("begin: connection = %+v, %v", conn, err)
	}
	setErrors()
	if err := store.Complete(ctx, user, lastfm.Session{Username: "tester", Key: "test"}); err != nil {
		t.Fatal(err)
	}
	if conn, err := store.Get(ctx, user); err != nil || conn.LastError != "" {
		t.Fatalf("complete: connection = %+v, %v", conn, err)
	}
	setErrors()
	if err := store.Disconnect(ctx, user); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, user); !errors.Is(err, lastfm.ErrNotConnected) {
		t.Fatalf("disconnect: got %v", err)
	}
}
