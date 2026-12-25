package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
)

// newTIDALTracks returns a database and ten TIDAL ids it has no tracks for.
func newTIDALTracks(t *testing.T) (*pgxpool.Pool, []string) {
	t.Helper()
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
	return pool, ids
}

// tidalProxy is a fake hifi-api that runs hook before it answers a lookup.
func tidalProxy(t *testing.T, hook func(id string, w http.ResponseWriter, r *http.Request) (answered bool)) *tidal.Client {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if !hook(id, w, r) {
			fmt.Fprintf(w, `{"data":{"id":%s,"title":"Fetched track"}}`, id)
		}
	}))
	t.Cleanup(proxy.Close)
	return tidal.NewClient(tidal.Config{HifiAPIURL: proxy.URL})
}

func savedTIDALTracks(t *testing.T, pool *pgxpool.Pool, ids []string) (saved []string) {
	t.Helper()
	err := pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(external_id ORDER BY external_id), '{}') FROM tracks WHERE source='tidal' AND external_id=ANY($1)`, ids).Scan(&saved)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// Tracks are looked up before the request gets to them. What happens to the
// tracks meanwhile has to count all the same, in the order of the request.
func TestAddingTIDALTracksSeesWhatChangedDuringTheLookups(t *testing.T) {
	refuse := func(w http.ResponseWriter) { http.Error(w, `{"detail":"Not here"}`, http.StatusForbidden) }
	for _, tt := range []struct {
		name string
		// during runs while the first track is looked up.
		during      func(t *testing.T, pool *pgxpool.Pool, local uuid.UUID, ids []string)
		refused     bool // whether TIDAL refuses the second track
		missing     bool // whether the request fails for the local track
		wantedSaves int
	}{
		{"another request saves the refused track", func(t *testing.T, pool *pgxpool.Pool, _ uuid.UUID, ids []string) {
			if _, err := library.NewStore(pool).UpsertRemoteTrack(t.Context(), library.RemoteTrackInput{Source: "tidal", ExternalID: ids[1], Title: "Saved meanwhile"}); err != nil {
				t.Error(err)
			}
		}, true, false, 3},
		{"the local track before the refused one goes", deleteTrack, true, true, 1},
		{"the local track before the others goes", deleteTrack, false, true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pool, ids := newTIDALTracks(t)
			ids = ids[:3]
			tx, err := pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			name := uuid.New()
			local, _, _, err := library.InsertTrack(t.Context(), tx, library.TrackInsert{
				Title: "Local", FilePath: "/music/" + name.String() + ".mp3", FileSize: 1, Format: "mp3", AudioSHA256: append(name[:], name[:]...),
			})
			if err == nil {
				err = tx.Commit(t.Context())
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM tracks WHERE id=$1`, local) })
			client := tidalProxy(t, func(id string, w http.ResponseWriter, _ *http.Request) bool {
				if id == ids[0] {
					tt.during(t, pool, local, ids)
				}
				if id == ids[1] && tt.refused {
					refuse(w)
					return true
				}
				return false
			})
			raw := []string{"tidal:" + ids[0], local.String(), "tidal:" + ids[1], "tidal:" + ids[2]}
			rows, err := resolveTrackEntries(t.Context(), library.NewStore(pool), client, uuid.New(), raw, true)
			var missing *missingTrack
			if tt.missing {
				if !errors.As(err, &missing) || missing.index != 1 {
					t.Errorf("error = %v, want the local track to be missing", err)
				}
			} else if err != nil || len(rows) != len(raw) {
				t.Errorf("got %d tracks, %v, want all %d", len(rows), err, len(raw))
			}
			if saved := savedTIDALTracks(t, pool, ids); len(saved) != tt.wantedSaves {
				t.Errorf("saved %v, want %d tracks", saved, tt.wantedSaves)
			}
		})
	}
}

func deleteTrack(t *testing.T, pool *pgxpool.Pool, local uuid.UUID, _ []string) {
	if _, err := pool.Exec(t.Context(), `DELETE FROM tracks WHERE id=$1`, local); err != nil {
		t.Error(err)
	}
}

// A large add that runs out of time must leave the tracks TIDAL already
// answered for, so that a retry gets further.
func TestAddingTIDALTracksKeepsTheProgressOfADroppedRequest(t *testing.T) {
	pool, ids := newTIDALTracks(t)
	ctx, drop := context.WithCancel(t.Context())
	client := tidalProxy(t, func(id string, _ http.ResponseWriter, r *http.Request) bool {
		if id != ids[1] {
			return false
		}
		drop()
		<-r.Context().Done()
		return true
	})
	_, err := resolveTrackEntries(ctx, library.NewStore(pool), client, uuid.New(), tidalRefs(ids), true)
	if !errors.Is(err, errTIDALLookup) || !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the lookup that was dropped", err)
	}
	if saved := savedTIDALTracks(t, pool, ids); !slices.Equal(saved, ids[:1]) {
		t.Errorf("saved %v, want only %s", saved, ids[0])
	}
}

func tidalRefs(ids []string) []string {
	refs := make([]string, len(ids))
	for i, id := range ids {
		refs[i] = "tidal:" + id
	}
	return refs
}
