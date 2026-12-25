package integration

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/githubesson/lumen/internal/users"
)

// Browsers ask again for a cover with the ETag they hold. An unchanged cover
// is a 304 that costs no query more than before, a replaced one is sent, and
// another user's own cover never counts as held.
func TestCoverRevalidation(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	admin, owner, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	mustExec(t, pool, `UPDATE users SET role = 'admin', must_reset_password = FALSE WHERE id = $1`, admin)

	counter := &readQueryCounter{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	root := t.TempDir()
	store := storage.NewLocal(root)
	pls := playlists.NewStore(traced)
	sessions := auth.NewSessionStore(traced, "session", false, time.Hour)
	router := httpapi.NewRouter(httpapi.Deps{
		DB: traced, Users: users.NewStore(traced), Sessions: sessions,
		Library: library.NewStore(traced), Playlists: pls, Storage: store,
		Ingest:       &ingest.Service{DB: traced, Storage: store, MusicRoot: root},
		CoverSignKey: []byte("test-key"),
	})
	cookies := map[uuid.UUID]*http.Cookie{}
	for _, user := range []uuid.UUID{admin, owner, other} {
		token, _, err := sessions.Create(ctx, user, httptest.NewRequest(http.MethodGet, "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		cookies[user] = &http.Cookie{Name: "session", Value: token}
	}
	// get returns the response's status, tag and query count.
	get := func(user uuid.UUID, path, held string) (int, string, int64) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if held != "" {
			req.Header.Set("If-None-Match", held)
		}
		req.AddCookie(cookies[user])
		rec := httptest.NewRecorder()
		counter.queries.Store(0)
		router.ServeHTTP(rec, req)
		return rec.Code, rec.Header().Get("ETag"), counter.queries.Load()
	}
	shade := uint8(0)
	upload := func(user uuid.UUID, path string) {
		t.Helper()
		shade += 60
		img := image.NewRGBA(image.Rect(0, 0, 100, 100))
		for i := range img.Pix {
			img.Pix[i] = shade
		}
		img.Set(0, 0, color.White)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "cover.png")
		if err != nil {
			t.Fatal(err)
		}
		if err := png.Encode(part, img); err != nil {
			t.Fatal(err)
		}
		mw.Close()
		req := httptest.NewRequest(http.MethodPut, path, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.AddCookie(cookies[user])
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", path, rec.Code, rec.Body)
		}
	}

	album := redteamAlbum(t, ctx, pool, "", nil)
	shared, own := redteamTrack(t, ctx, pool, nil, &album), redteamTrack(t, ctx, pool, &owner, &album)
	theirs := redteamTrack(t, ctx, pool, &other, &album)
	pl, err := pls.Create(ctx, owner, "covered", "", playlists.VisibilityPrivate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM playlists WHERE id = $1`, pl.ID) })
	albumCover := "/api/albums/" + album.String() + "/cover"
	playlistCover := "/api/playlists/" + pl.ID.String() + "/cover"

	// Two users' own covers for one album share its URL, never a tag.
	upload(owner, "/api/tracks/"+own.String()+"/cover")
	upload(other, "/api/tracks/"+theirs.String()+"/cover")
	for _, path := range []string{albumCover + "?size=64", "/api/tracks/" + shared.String() + "/cover"} {
		_, tag, _ := get(owner, path, "")
		code, otherTag, _ := get(other, path, tag)
		if tag == "" || code != http.StatusOK || otherTag == tag {
			t.Fatalf("%s: another user holding the owner's cover got %d, tag %s (owner's %s)", path, code, otherTag, tag)
		}
		if code, _, _ := get(admin, path, tag); code != http.StatusNotFound {
			t.Fatalf("%s: a user with no cover of their own got %d for the owner's tag", path, code)
		}
	}

	upload(owner, playlistCover)
	upload(admin, albumCover)
	exp, sig := auth.SignCoverURL([]byte("test-key"), "album", album.String(), time.Now())
	signed := "/api/public/covers/album/" + album.String() + "?exp=" + auth.FormatExp(exp) + "&sig=" + sig
	for path, replace := range map[string]string{
		albumCover:              albumCover,
		albumCover + "?size=64": albumCover,
		"/api/tracks/" + shared.String() + "/cover?size=64": albumCover,
		signed:                     albumCover,
		playlistCover + "?size=64": playlistCover,
	} {
		code, tag, full := get(owner, path, "")
		if code != http.StatusOK || tag == "" {
			t.Fatalf("%s: %d, tag %q", path, code, tag)
		}
		code, again, queries := get(owner, path, tag)
		if code != http.StatusNotModified || again != tag || queries > full {
			t.Fatalf("%s unchanged: %d, tag %s (held %s), %d queries (%d for the image)", path, code, again, tag, queries, full)
		}
		editor := admin
		if replace == playlistCover {
			editor = owner
		}
		upload(editor, replace)
		if code, fresh, _ := get(owner, path, tag); code != http.StatusOK || fresh == tag {
			t.Fatalf("%s replaced: %d, tag %s (held %s)", path, code, fresh, tag)
		}
	}
	if code, _, _ := get(other, playlistCover, "*"); code != http.StatusNotFound {
		t.Fatalf("another user's private playlist cover: %d", code)
	}
}
