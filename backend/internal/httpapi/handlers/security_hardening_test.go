package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/githubesson/lumen/internal/safego"
)

func TestTIDALProxyContentType(t *testing.T) {
	for upstream, want := range map[string]string{
		"":                              "audio/mp4",
		"audio/flac":                    "audio/flac",
		"audio/mp4; codecs=mp4a.40.2":   "audio/mp4; codecs=mp4a.40.2",
		"video/mp2t":                    "video/mp2t",
		"application/vnd.apple.mpegurl": "application/vnd.apple.mpegurl",
		"text/html; charset=utf-8":      "application/octet-stream",
		"image/svg+xml":                 "application/octet-stream",
		"application/dash+xml":          "application/octet-stream",
		"application/xhtml+xml":         "application/octet-stream",
		"not a / valid ; type ===":      "application/octet-stream",
	} {
		if got := tidalProxyContentType(upstream); got != want {
			t.Errorf("tidalProxyContentType(%q) = %q, want %q", upstream, got, want)
		}
	}
}

func TestWriteTIDALProxyResponseNeverEchoesRenderableType(t *testing.T) {
	rec := httptest.NewRecorder()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/html"}},
		Body:       http.NoBody,
	}
	writeTIDALProxyResponse(rec, resp)
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff")
	}
}

// Failures persist for five minutes, including across repeated test runs.
func publicMediaTestKey(t *testing.T) string {
	t.Helper()
	key := publicBuildKey("test", t.Name(), 0, 30)
	t.Cleanup(func() {
		publicBuildFails.mu.Lock()
		defer publicBuildFails.mu.Unlock()
		delete(publicBuildFails.until, key)
	})
	return key
}

func TestBuildPublicMediaCoalescesAndRemembersFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := publicMediaTestKey(t)
		req := httptest.NewRequest(http.MethodGet, "/", nil)

		boom := errors.New("ffmpeg exploded")
		var calls atomic.Int32
		release := make(chan struct{})
		build := func(context.Context) (string, error) {
			calls.Add(1)
			<-release
			return "", boom
		}
		errs := make([]error, 5)
		for i := range errs {
			go func() { _, errs[i] = buildPublicMedia(req, key, build) }()
		}
		// Every caller must join the same build before it fails.
		synctest.Wait()
		close(release)
		synctest.Wait()
		if n := calls.Load(); n != 1 {
			t.Fatalf("build ran %d times, want 1", n)
		}
		for i, err := range errs {
			if !errors.Is(err, boom) {
				t.Fatalf("request %d got %v, want the shared failure", i, err)
			}
		}

		_, err := buildPublicMedia(req, key, func(context.Context) (string, error) {
			return "", errors.New("build retried during failure TTL")
		})
		if !errors.Is(err, errRecentBuildFailure) {
			t.Fatalf("err = %v, want errRecentBuildFailure", err)
		}
		rec := httptest.NewRecorder()
		writePublicBuildError(rec, err, "failed")
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("recent failure response = %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
		}
	})
}

// A build runs inside singleflight's DoChan, which re-raises a panic on a
// goroutine of its own: unguarded, this test would crash the test binary.
func TestBuildPublicMediaSurvivesPanickingBuild(t *testing.T) {
	key := publicMediaTestKey(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	_, err := buildPublicMedia(req, key, func(context.Context) (string, error) {
		var m map[string]int
		m["boom"]++ // assignment to entry in nil map
		return "", nil
	})
	if !errors.Is(err, safego.ErrPanicked) {
		t.Fatalf("err = %v, want safego.ErrPanicked", err)
	}
	// Remembered like any failure, so a crashing track isn't rebuilt per request.
	if _, err := buildPublicMedia(req, key, func(context.Context) (string, error) {
		return "", errors.New("build retried during failure TTL")
	}); !errors.Is(err, errRecentBuildFailure) {
		t.Fatalf("retry err = %v, want errRecentBuildFailure", err)
	}
}

// A prewarm is only a head start: whatever happens to it, the first request for
// the clip still gets a build of its own. Nor may a build that fails because one
// inside it did, which has a key for that, be blocked once the inner one works.
func TestRunPublicBuildFailuresNotRemembered(t *testing.T) {
	boom := errors.New("ffmpeg exploded")
	for _, tt := range []struct {
		name        string
		useFailures bool
		err         error
	}{
		{"prewarm", false, boom},
		{"nested", true, nestedBuildError{boom}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			key := publicMediaTestKey(t)
			_, err := runPublicBuild(context.Background(), key, tt.useFailures, func(context.Context) (string, error) {
				return "", tt.err
			})
			if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}
			out, err := buildPublicMedia(httptest.NewRequest(http.MethodGet, "/", nil), key,
				func(context.Context) (string, error) { return "/cache/out.mp4", nil })
			if err != nil || out != "/cache/out.mp4" {
				t.Fatalf("next request = %q, %v; want a fresh build", out, err)
			}
		})
	}

	// The same goes for a request that joins the prewarm before it fails.
	key := publicMediaTestKey(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		go runPublicBuild(t.Context(), key, false, func(context.Context) (string, error) {
			<-release
			return "", boom
		})
		synctest.Wait()
		go func() {
			out, err := buildPublicMedia(httptest.NewRequest(http.MethodGet, "/", nil), key,
				func(context.Context) (string, error) { return "/cache/out.mp4", nil })
			if err != nil || out != "/cache/out.mp4" {
				t.Errorf("request that joined a failing prewarm = %q, %v; want a fresh build", out, err)
			}
		}()
		synctest.Wait()
		close(release)
	})

	// And sharing a clip again tries again, even right after a failed request.
	publicBuildFails.add(key)
	if _, err := runPublicBuild(context.Background(), key, false, func(context.Context) (string, error) {
		return "/cache/out.mp4", nil
	}); err != nil {
		t.Fatalf("prewarm after a failure: %v", err)
	}
}

func TestFailureCacheExpiresAndStaysBounded(t *testing.T) {
	c := newFailureCache(time.Hour, 2)
	c.add("a")
	c.add("b")
	c.add("c") // full with live entries: resets rather than growing
	if len(c.until) > 2 {
		t.Fatalf("cache grew to %d entries", len(c.until))
	}
	if !c.recent("c") {
		t.Fatal("newest entry missing")
	}

	expired := newFailureCache(-time.Second, 10)
	expired.add("x")
	if expired.recent("x") {
		t.Fatal("expired entry still reported")
	}
}

func TestBuildPublicMediaCanceledWaiterLeavesBuildRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := publicMediaTestKey(t)
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})
		build := func(ctx context.Context) (string, error) {
			close(started)
			<-release
			defer close(finished)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "/cache/out.mp4", nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		errCh := make(chan error, 1)
		go func() {
			_, err := buildPublicMedia(req, key, build)
			errCh <- err
		}()
		<-started
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waiter err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("canceled waiter kept blocking on the shared build")
		}

		// A second caller joins the still-running build and gets its result.
		resCh := make(chan string, 1)
		go func() {
			out, _ := buildPublicMedia(httptest.NewRequest(http.MethodGet, "/", nil), key, build)
			resCh <- out
		}()
		synctest.Wait()
		close(release)
		<-finished
		if out := <-resCh; out != "/cache/out.mp4" {
			t.Fatalf("joined build result = %q", out)
		}
	})
}
