package handlers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/downloadfile"
	"github.com/githubesson/lumen/internal/mediaembed"
	"github.com/githubesson/lumen/internal/tidal"
)

// spoolFile writes data where streamTIDALDownload would have spooled the
// assembled track.
func spoolFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "spool")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A TIDAL download is tagged from the spooled file, so a failed remux can
// serve that same file untagged instead of fetching the track again.
func TestServeTaggedTIDAL(t *testing.T) {
	if !mediaembed.Available() {
		t.Skip("ffmpeg not available")
	}
	flac := filepath.Join(t.TempDir(), "in.flac")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "anullsrc=channel_layout=mono:sample_rate=44100",
		"-t", "0.5", "-c:a", "flac", flac).CombinedOutput(); err != nil {
		t.Fatalf("generate flac: %v: %s", err, out)
	}
	audio, err := os.ReadFile(flac)
	if err != nil {
		t.Fatal(err)
	}
	h := &Tracks{}
	meta := mediaembed.Metadata{Title: "Spooled Title", Artist: "Someone"}

	t.Run("tagged", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.serveTaggedTIDAL(rec, httptest.NewRequest(http.MethodGet, "/", nil), "1", spoolFile(t, audio), "audio/flac", meta, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/flac" {
			t.Fatalf("status=%d type=%q", rec.Code, rec.Header().Get("Content-Type"))
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte("Spooled Title")) {
			t.Fatal("download is missing the embedded title")
		}
		if rec.Header().Get("Accept-Ranges") != "bytes" || rec.Header().Get("Cache-Control") != "private, max-age=0" {
			t.Fatalf("headers = %v", rec.Header())
		}
	})

	// A phone's download has no metadata, only the plain container. It is built
	// anew for each request, so it can resume only if it comes out the same,
	// whenever that is: MP4 has fields for dates.
	t.Run("resumes", func(t *testing.T) {
		m4a := filepath.Join(t.TempDir(), "in.m4a")
		if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", flac,
			"-c:a", "aac", "-movflags", "frag_keyframe+empty_moov", m4a).CombinedOutput(); err != nil {
			t.Fatalf("generate fragmented mp4: %v: %s", err, out)
		}
		fragmented, err := os.ReadFile(m4a)
		if err != nil {
			t.Fatal(err)
		}
		sources := map[string][]byte{"audio/flac": audio, "audio/mp4": fragmented}
		serve := func(contentType string, header http.Header) *httptest.ResponseRecorder {
			rec, req := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header = header
			h.serveTaggedTIDAL(rec, req, "1", spoolFile(t, sources[contentType]), contentType, mediaembed.Metadata{}, nil)
			return rec
		}
		whole := map[string]*httptest.ResponseRecorder{}
		for contentType := range sources {
			whole[contentType] = serve(contentType, http.Header{})
		}
		time.Sleep(1100 * time.Millisecond)
		for contentType, first := range whole {
			etag := first.Header().Get("ETag")
			rest := serve(contentType, http.Header{"Range": {"bytes=100-"}, "If-Range": {etag}})
			if etag == "" || rest.Code != http.StatusPartialContent || !bytes.Equal(rest.Body.Bytes(), first.Body.Bytes()[100:]) {
				t.Errorf("%s: status=%d etag=%q", contentType, rest.Code, etag)
			}
			changed := serve(contentType, http.Header{"Range": {"bytes=100-"}, "If-Range": {`"another file"`}})
			if changed.Code != http.StatusOK || !bytes.Equal(changed.Body.Bytes(), first.Body.Bytes()) {
				t.Errorf("%s: status=%d, want the whole file", contentType, changed.Code)
			}
		}
	})

	t.Run("remux fails", func(t *testing.T) {
		garbage := []byte("not audio at all")
		rec := httptest.NewRecorder()
		h.serveTaggedTIDAL(rec, httptest.NewRequest(http.MethodGet, "/", nil), "1", spoolFile(t, garbage), "audio/flac", meta, nil)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), garbage) {
			t.Fatalf("status=%d body=%q, want the spooled file as is", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Content-Type") != "audio/flac" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("headers = %v", rec.Header())
		}
	})

	t.Run("waits for a tag slot", func(t *testing.T) {
		for range cap(tagSlots) {
			tagSlots <- struct{}{}
		}
		defer func() {
			for range cap(tagSlots) {
				<-tagSlots
			}
		}()
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // the client gives up while every slot is taken
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		h.serveTaggedTIDAL(rec, req, "1", spoolFile(t, audio), "audio/flac", meta, nil)
		if rec.Body.Len() != 0 {
			t.Fatalf("served %d bytes without a tag slot", rec.Body.Len())
		}
	})
}

// An assembled TIDAL track past the download size limit is refused, not
// taken for a failure writing it to disk and streamed again with no limit.
func TestTIDALDownloadPastTheSizeLimitIsRefused(t *testing.T) {
	prev := downloadfile.MaxFileBytes
	downloadfile.MaxFileBytes = 8
	t.Cleanup(func() { downloadfile.MaxFileBytes = prev })
	// Asking TIDAL for the track again gets a refusal.
	h := &Tracks{TIDAL: refusingTIDAL(t, "asked again")}
	resp := &http.Response{
		Header: http.Header{"Content-Type": {"audio/flac"}},
		Body:   io.NopCloser(strings.NewReader("more than eight bytes")),
	}
	rec := httptest.NewRecorder()
	h.spoolTaggedTIDAL(rec, httptest.NewRequest(http.MethodGet, "/", nil), "1", resp, mediaembed.Metadata{Title: "T"}, nil)
	if rec.Code != http.StatusBadGateway || rec.Body.String() != "track too large\n" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

// Where the system doesn't tell when a file last changed, a raw download gets
// no ETag, so a client can't resume it into another file.
func TestFileStateWithoutChangeTimeHasNoETag(t *testing.T) {
	state := fileState{size: 1, modified: 2, inode: 3, changed: 4}
	if state.etag("song.mp3") == "" {
		t.Error("no ETag for a known state")
	}
	state.changed = 0
	if etag := state.etag("song.mp3"); etag != "" {
		t.Errorf("ETag %s for an unknown state", etag)
	}
}

// A raw TIDAL download asks TIDAL for nothing but the audio: the metadata and
// cover it leaves out are a lookup each.
func TestRawTIDALDownloadLooksUpNoTags(t *testing.T) {
	if !mediaembed.Available() {
		t.Skip("ffmpeg not available")
	}
	var lookups, streams atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/info") {
			lookups.Add(1)
		} else {
			streams.Add(1)
		}
		http.Error(w, `{"detail":"no"}`, http.StatusForbidden)
	}))
	t.Cleanup(proxy.Close)
	for query, want := range map[string]int32{"raw": 0, "1": 1} {
		lookups.Store(0)
		streams.Store(0)
		h := &Tracks{TIDAL: tidal.NewClient(tidal.Config{HifiAPIURL: proxy.URL})}
		serveAuthenticated(t, "/api/tracks/{id}/stream", h.Stream, "/api/tracks/tidal:123/stream?download="+query)
		if lookups.Load() != want || streams.Load() == 0 {
			t.Errorf("download=%s: %d metadata lookups (want %d), %d for the audio", query, lookups.Load(), want, streams.Load())
		}
	}
}
