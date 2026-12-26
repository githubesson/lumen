package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/preview"
	"github.com/githubesson/lumen/internal/storage"
)

// Creating a share link renders the clip's preview only. The Instagram story
// video costs far more and few links ever need one, so it is rendered when
// first asked for, and once however many ask.
func TestShareRendersStoryOnlyWhenAsked(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	ctx, pool := openRedteamDB(t)
	user := redteamUser(t, ctx, pool)
	track := redteamTrack(t, ctx, pool, nil, nil)
	root, bin := t.TempDir(), t.TempDir()
	file := filepath.Join(root, "tone.flac")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=duration=8",
		"-c:a", "flac", file).CombinedOutput(); err != nil {
		t.Fatalf("%v (%s)", err, out)
	}
	if _, err := pool.Exec(ctx, `UPDATE tracks SET file_path=$2, duration_ms=8000 WHERE id=$1`, track, file); err != nil {
		t.Fatal(err)
	}

	// An ffmpeg that notes its arguments, one run per line.
	log := filepath.Join(bin, "runs")
	wrapper := filepath.Join(bin, "ffmpeg")
	broken := filepath.Join(bin, "broken") // while this exists, every run fails
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\n[ -e '" + broken + "' ] && exit 1\nexec ffmpeg \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Only previews are encoded at 1 fps. A story takes two runs, one that
	// encodes and one that copies.
	runs := func() (previews, others int) {
		t.Helper()
		b, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		previews = strings.Count(string(b), " -r 1 ")
		return previews, strings.Count(string(b), "\n") - previews
	}
	wantRuns := func(when string, wantPreviews, wantOthers int) {
		t.Helper()
		if previews, others := runs(); previews != wantPreviews || others != wantOthers {
			t.Fatalf("%s: ffmpeg ran %d times for previews and %d times for stories, want %d and %d",
				when, previews, others, wantPreviews, wantOthers)
		}
	}

	var jobs sync.WaitGroup
	sessions := auth.NewSessionStore(pool, "session", false, time.Hour)
	token, _, err := sessions.Create(ctx, user, httptest.NewRequest("GET", "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	lib := library.NewStore(pool)
	store := storage.NewLocal(t.TempDir())
	router := httpapi.NewRouter(httpapi.Deps{
		DB: pool, Sessions: sessions, Library: lib, Storage: store, CoverSignKey: []byte("test"),
		Ingest:   &ingest.Service{DB: pool, Library: lib, Storage: store, MusicRoot: root},
		Preview:  &preview.Builder{CacheDir: t.TempDir(), FFmpegPath: wrapper},
		StartJob: func(job func()) { jobs.Go(job) },
	})
	do := func(ctx context.Context, method, target string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, nil).WithContext(ctx)
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if ctx.Err() == nil && rec.Code != status {
			t.Errorf("%s %s = %d, want %d: %.200s", method, target, rec.Code, status, rec.Body)
		}
		return rec
	}
	share := func(start string) (info struct {
		PreviewURL         string `json:"preview_url"`
		StoryURL           string `json:"story_url"`
		StoryBackgroundURL string `json:"story_background_url"`
	}) {
		t.Helper()
		rec := do(ctx, "POST", "/api/tracks/"+track.String()+"/share?t="+start+"&d=5", http.StatusOK)
		var link struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &link); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(link.URL)
		if err != nil {
			t.Fatal(err)
		}
		rec = do(ctx, "GET", "/api/public"+u.RequestURI(), http.StatusOK)
		if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
			t.Fatal(err)
		}
		return info
	}

	info := share("1")
	// Asked for before its prewarm is done, the preview is still built once.
	do(ctx, "GET", info.PreviewURL, http.StatusOK)
	jobs.Wait()
	wantRuns("new link", 1, 0)
	share("1")
	jobs.Wait()
	wantRuns("same link again", 1, 0)

	// One viewer gives up as soon as the render starts, the others wait for it.
	quit, cancel := context.WithCancel(ctx)
	defer cancel()
	var viewers sync.WaitGroup
	viewers.Go(func() { do(quit, "GET", info.StoryBackgroundURL, http.StatusOK) })
	for {
		if _, others := runs(); others > 0 {
			break
		}
		if t.Failed() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	for range 3 {
		viewers.Go(func() {
			if rec := do(ctx, "GET", info.StoryBackgroundURL, http.StatusOK); rec.Body.Len() == 0 {
				t.Error("empty story background")
			}
		})
	}
	viewers.Wait()
	wantRuns("story background", 1, 2)
	do(ctx, "GET", info.StoryBackgroundURL, http.StatusOK)
	wantRuns("cached story background", 1, 2)
	do(ctx, "GET", info.StoryURL, http.StatusOK)
	wantRuns("story", 1, 4)

	// A clip that failed for a viewer, whichever video they asked for first, is
	// made again when it is shared again. The old failure then blocks neither.
	for start, storyFirst := range map[string]bool{"2": false, "3": true} {
		if err := os.WriteFile(broken, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		info = share(start)
		jobs.Wait()
		first, second := info.PreviewURL, info.StoryBackgroundURL
		if storyFirst {
			first, second = second, first
		}
		do(ctx, "GET", first, http.StatusInternalServerError)
		if err := os.Remove(broken); err != nil {
			t.Fatal(err)
		}
		do(ctx, "GET", second, http.StatusServiceUnavailable)
		info = share(start)
		jobs.Wait()
		do(ctx, "GET", info.PreviewURL, http.StatusOK)
		do(ctx, "GET", info.StoryBackgroundURL, http.StatusOK)
	}

	// A cover that can't be read costs the clip its picture, not its sound.
	if _, err := store.Put(ctx, "covers/broken.jpg", strings.NewReader("not a picture"), 13, "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	album := redteamAlbum(t, ctx, pool, "covers/broken.jpg", nil)
	if _, err := pool.Exec(ctx, `UPDATE tracks SET album_id=$2 WHERE id=$1`, track, album); err != nil {
		t.Fatal(err)
	}
	info = share("0")
	do(ctx, "GET", info.StoryBackgroundURL, http.StatusOK)
	do(ctx, "GET", info.PreviewURL, http.StatusOK)
	jobs.Wait()
}
