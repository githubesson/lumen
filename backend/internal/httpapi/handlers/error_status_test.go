package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/testdb"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/tidaldl"
	"github.com/githubesson/lumen/internal/users"
)

// closedPool is a pool every query on fails, as when the database is
// unreachable: handlers must answer that with a server error, not a 4xx
// the client takes as the resource's final word.
func closedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), "postgres://lumen@127.0.0.1:1/lumen")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	return pool
}

// withURLParams sets chi URL parameters the way the router would.
func withURLParams(req *http.Request, kv ...string) *http.Request {
	rctx := chi.NewRouteContext()
	for i := 0; i+1 < len(kv); i += 2 {
		rctx.URLParams.Add(kv[i], kv[i+1])
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

// A failed cover lookup is a 500 for both kinds of signed URL. With `u=` it
// used to fall through to the remote lookup and 404, which Discord's media
// proxy then caches.
func TestPublicAlbumCoverReportsLookupFailure(t *testing.T) {
	key := []byte("test-signing-key")
	h := &Tracks{Library: library.NewStore(closedPool(t)), CoverSignKey: key}
	albumID, userID := uuid.New(), uuid.New()
	for _, user := range []*uuid.UUID{nil, &userID} {
		path, _ := signedAlbumCoverPath(key, albumID, user, time.Now())
		req := withURLParams(httptest.NewRequest(http.MethodGet, path, nil), "id", albumID.String())
		rec := httptest.NewRecorder()
		h.PublicAlbumCover(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500", path, rec.Code)
		}
	}
}

func TestCoverAndShareEndpointsReportLookupFailures(t *testing.T) {
	key := []byte("test-signing-key")
	lib := library.NewStore(closedPool(t))
	tracks := &Tracks{Library: lib, CoverSignKey: key}
	share := &Share{Library: lib, ShareSignKey: key}
	id := uuid.New()
	for _, tc := range []struct {
		name, path string
		handler    http.HandlerFunc
	}{
		{"track cover", id.String(), tracks.TrackCover},
		{"personal cover", id.String(), tracks.PutTrackCover},
		{"sign cover", "sign?album_id=" + id.String(), tracks.SignCover},
		{"share a TIDAL track", "tidal:1?t=0", share.Create},
	} {
		rec := serveAuthenticated(t, "/{id}", tc.handler, "/"+tc.path)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s returned %d, want 500", tc.name, rec.Code)
		}
	}
	path := "/share?t=0&sig=" + auth.SignShareURL(key, id.String(), 0)
	for name, handler := range map[string]http.HandlerFunc{
		"page": share.Page, "info": share.PublicInfo, "embed": share.Embed,
		"media": func(w http.ResponseWriter, r *http.Request) {
			share.loadPublicTrack(w, r, id, "test")
		},
	} {
		req := withURLParams(httptest.NewRequest(http.MethodGet, path, nil), "id", id.String())
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s returned %d, want 500", name, rec.Code)
		}
	}
}

// Fail only the indicated lookup, leaving the rest of each request healthy.
type failLookup string

func (f failLookup) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, string(f)) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled
	}
	return ctx
}

func (failLookup) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestSecondaryLookupFailures(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	failing := func(t *testing.T, lookup failLookup) *pgxpool.Pool {
		t.Helper()
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = lookup
		broken, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(broken.Close)
		return broken
	}
	t.Run("album download", func(t *testing.T) {
		id := uuid.NewString()
		if err := library.NewStore(pool).SaveTIDALAlbum(ctx, tidal.Album{ID: id, Title: "Record"}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.Exec(ctx, "DELETE FROM tidal_albums WHERE tidal_id=$1", id) })
		h := &AdminTIDALDownloads{Library: library.NewStore(failing(t, "a.tidal_album_id = $1")), Store: tidaldl.NewStore(pool)}
		if rec := serveAuthenticated(t, "/{id}", h.DownloadAlbum, "/"+id); rec.Code != http.StatusInternalServerError {
			t.Fatalf("download returned %d, want 500", rec.Code)
		}
	})
	t.Run("remote cover", func(t *testing.T) {
		id := uuid.New()
		h := &Tracks{Library: library.NewStore(failing(t, "t.external_meta->>'cover_id'")), CoverSignKey: []byte("test-signing-key")}
		if rec := serveAuthenticated(t, "/{id}", h.AlbumCover, "/"+id.String()); rec.Code != http.StatusInternalServerError {
			t.Errorf("album cover returned %d, want 500", rec.Code)
		}
		path, _ := signedAlbumCoverPath(h.CoverSignKey, id, nil, time.Now())
		req := withURLParams(httptest.NewRequest(http.MethodGet, path, nil), "id", id.String())
		rec := httptest.NewRecorder()
		h.PublicAlbumCover(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("public album cover returned %d, want 500", rec.Code)
		}
	})
	t.Run("collaborator", func(t *testing.T) {
		owner := uuid.New()
		if _, err := pool.Exec(ctx, "INSERT INTO users(id,username,password_hash,role) VALUES($1,$2,'test','user')", owner, owner.String()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.Exec(ctx, "DELETE FROM users WHERE id=$1", owner) })
		store := playlists.NewStore(pool)
		p, err := store.Create(ctx, owner, "Test", "", playlists.VisibilityCollaborative)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Delete(ctx, p.ID) })
		for db, want := range map[*pgxpool.Pool]int{pool: http.StatusNotFound, closedPool(t): http.StatusInternalServerError} {
			h := &Playlists{Store: store, Users: users.NewStore(db)}
			body := strings.NewReader(`{"username":"` + uuid.NewString() + `","role":"editor"}`)
			req := withURLParams(httptest.NewRequest(http.MethodPost, "/", body), "id", p.ID.String())
			req.AddCookie(&http.Cookie{Name: "session", Value: owner.String()})
			rec := httptest.NewRecorder()
			middleware.Authenticate(userSessions{})(http.HandlerFunc(h.InviteCollaborator)).ServeHTTP(rec, req)
			if rec.Code != want {
				t.Errorf("invite returned %d, want %d", rec.Code, want)
			}
		}
	})
}

// Only a malformed id is the caller's mistake. A missing track, TIDAL
// failing and the server failing each get their own status, so a client
// retries what can be retried and drops what is gone.
func TestWriteTrackResolveErrorStatuses(t *testing.T) {
	_, badRef := resolveTrackRowID(context.Background(), nil, nil, uuid.New(), "not-a-track", false)
	_, refusal := refusingTIDAL(t, "Not in your region").Track(context.Background(), "1")
	_, invalid := refusingTIDAL(t, "unused").Track(context.Background(), "abc")
	for _, tc := range []struct {
		name   string
		err    error
		status int
		body   string
	}{
		{"malformed id", badRef, http.StatusBadRequest, "bad track id"},
		// tidal:abc parses, but materializing it asks TIDAL.
		{"malformed tidal id", fmt.Errorf("%w: %w", errTIDALLookup, invalid), http.StatusBadRequest, "bad track id"},
		{"missing or not visible", library.ErrNotFound, http.StatusNotFound, "not found"},
		{"tidal not set up", tidal.ErrNotConfigured, http.StatusServiceUnavailable, "tidal proxy is not configured"},
		{"tidal refused", fmt.Errorf("%w: %w", errTIDALLookup, refusal), http.StatusBadGateway, "TIDAL refused this track: Not in your region"},
		{"tidal failed", fmt.Errorf("%w: %w", errTIDALLookup, errors.New("hifi-api request failed: 500")), http.StatusBadGateway, "tidal track lookup failed"},
		{"database", errors.New("closed pool"), http.StatusInternalServerError, "internal error"},
		{"deadline", context.DeadlineExceeded, http.StatusInternalServerError, "internal error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeTrackResolveError(rec, tc.err)
			if rec.Code != tc.status || rec.Body.String() != tc.body+"\n" {
				t.Fatalf("status=%d body=%q, want %d %q", rec.Code, rec.Body.String(), tc.status, tc.body)
			}
		})
	}
}

// A database failure resolving a track id used to come back as 400 "bad
// track id" from every endpoint taking one.
func TestTrackEndpointsReportResolveFailureAsServerError(t *testing.T) {
	h := &Tracks{Library: library.NewStore(closedPool(t))}
	for name, handler := range map[string]http.HandlerFunc{
		"favorite":    h.Favorite,
		"unfavorite":  h.Unfavorite,
		"get":         h.Get,
		"now playing": h.NowPlaying,
		"record play": h.RecordPlay,
	} {
		w := serveAuthenticated(t, "/api/tracks/{id}", handler, "/api/tracks/"+uuid.NewString())
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500", name, w.Code)
		}
		w = serveAuthenticated(t, "/api/tracks/{id}", handler, "/api/tracks/not-a-track")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s with a malformed id: status %d, want 400", name, w.Code)
		}
	}
}

// A failed playlist lookup is a 500 on every playlist endpoint. Most of
// them used to answer 404, which clients take as the playlist being gone
// and drop it from their cache.
func TestPlaylistEndpointsReportLookupFailureAsServerError(t *testing.T) {
	h := &Playlists{Store: playlists.NewStore(closedPool(t)), Covers: &Tracks{}}
	for name, handler := range map[string]http.HandlerFunc{
		"get":                   h.Get,
		"update":                h.Update,
		"delete":                h.Delete,
		"cover":                 h.Cover,
		"put cover":             h.PutCover,
		"delete cover":          h.DeleteCover,
		"list tracks":           h.ListTracks,
		"add tracks":            h.AddTracks,
		"remove track":          h.RemoveTrack,
		"reorder":               h.Reorder,
		"list collaborators":    h.ListCollaborators,
		"invite collaborator":   h.InviteCollaborator,
		"remove collaborator":   h.RemoveCollaborator,
		"set collaborator role": h.SetCollaboratorRole,
	} {
		target := "/api/playlists/" + uuid.NewString() + "/x/" + uuid.NewString()
		w := serveAuthenticated(t, "/api/playlists/{id}/x/{user_id}", handler, target)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500", name, w.Code)
		}
	}
}
