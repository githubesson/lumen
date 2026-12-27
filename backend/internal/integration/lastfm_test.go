package integration

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
	responses := make(chan string, 2)
	responses <- `{"scrobbles":{"@attr":{"accepted":"0","ignored":"1"},"scrobble":{"ignoredMessage":{"#text":"Timestamp too old"}}}}`
	responses <- `{"scrobbles":{"@attr":{"accepted":"1","ignored":"0"}}}`
	close(responses)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(<-responses))
	}))
	defer server.Close()
	svc := lastfm.Service{
		Store: lastfm.NewStore(pool), Library: library.NewStore(pool),
		Client: lastfm.NewClient(lastfm.Config{APIURL: server.URL, APIKey: "test", SharedSecret: "test"}),
	}
	if err := svc.NowPlaying(ctx, user, track); !errors.Is(err, lastfm.ErrNotConnected) {
		t.Fatalf("no connection returned %v", err)
	}
	mustExec(t, pool, "INSERT INTO lastfm_connections(user_id, session_key) VALUES($1, 'test')", user)
	for _, ignored := range []bool{true, false} {
		err := svc.Scrobble(ctx, user, track, time.Now(), 90)
		if ignored != (err != nil) {
			t.Fatalf("ignored=%v, got %v", ignored, err)
		}
		status, err := svc.Status(ctx, user)
		if err != nil || !status.Connected || (ignored && !strings.Contains(status.LastError, "Timestamp too old")) ||
			(!ignored && status.LastError != "") {
			t.Fatalf("ignored=%v, status=%+v, %v", ignored, status, err)
		}
	}
}
