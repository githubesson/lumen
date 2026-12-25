package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
)

// A large add that runs out of time must leave the tracks TIDAL already
// answered for, so that a retry gets further.
func TestCreateTIDALTracksSavesProgressOfADroppedRequest(t *testing.T) {
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	base := time.Now().UnixMicro()
	ids := make([]string, 10)
	for i := range ids {
		ids[i] = strconv.FormatInt(base+int64(i), 10)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM tracks WHERE source='tidal' AND external_id=ANY($1)`, ids)
	})
	ctx, drop := context.WithCancel(t.Context())
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if id == ids[1] {
			drop()
			<-r.Context().Done()
			return
		}
		fmt.Fprintf(w, `{"data":{"id":%s,"title":"Fetched track"}}`, id)
	}))
	defer proxy.Close()
	client := tidal.NewClient(tidal.Config{HifiAPIURL: proxy.URL})
	got, err := createTIDALTracks(ctx, library.NewStore(pool), client, ids)
	if len(got) != 1 || !errors.Is(err, errTIDALLookup) || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, %v, want the first track and the lookup that was dropped", got, err)
	}
	var saved []string
	if err := pool.QueryRow(t.Context(), `SELECT array_agg(external_id) FROM tracks WHERE source='tidal' AND external_id=ANY($1)`, ids).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0] != ids[0] {
		t.Errorf("saved %v, want only %s", saved, ids[0])
	}
}
