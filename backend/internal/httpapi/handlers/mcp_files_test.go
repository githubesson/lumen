package handlers

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/models"
	"github.com/githubesson/lumen/internal/tidal"
)

func testMCPUploads() *MCP {
	return &MCP{AllowUpload: func(*http.Request) (bool, int) { return true, 0 }}
}

func TestMCPDownloadWithoutTIDAL(t *testing.T) {
	for _, client := range []*tidal.Client{nil, tidal.NewClient(tidal.Config{})} {
		h := &MCP{Tracks: &Tracks{TIDAL: client}}
		if _, err := h.getFile(t.Context(), nil, mcpFile{TrackID: "tidal:123"}); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("expected a configuration error, got %v", err)
		}
	}
}

// Idle expiry reclaims a user's slots and closes the staging files. Advancing
// one transfer refreshes only that transfer's timer.
func TestMCPUploadExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := testMCPUploads()
		caller := &mcpCaller{user: &models.User{ID: uuid.New()}, key: uuid.New()}
		start := mcpUpload{Filename: "audio.flac", Total: 3}
		first, _, err := h.stageUpload(caller, start, []byte{1})
		if err != nil {
			t.Fatal(err)
		}
		second, _, err := h.stageUpload(caller, start, []byte{1})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.stageUpload(caller, start, []byte{1}); err == nil {
			t.Fatal("accepted a third incomplete upload")
		}
		time.Sleep(6 * time.Minute)
		next := start
		next.ID, next.Offset = first.id, 1
		if _, _, err := h.stageUpload(caller, next, []byte{2}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(7 * time.Minute)
		if _, _, err := h.stageUpload(caller, next, []byte{2}); err != nil || first.written != 2 {
			t.Fatal("retry failed or appended duplicate bytes")
		}
		if _, _, err := h.stageUpload(caller, next, []byte{9}); err == nil {
			t.Fatal("accepted conflicting data for a duplicate offset")
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if _, err := second.file.Stat(); err == nil || len(h.uploads.pending) != 1 {
			t.Fatal("idle transfer still open")
		}
		next.Offset = 2
		if _, _, err := h.stageUpload(caller, next, []byte{3}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(11 * time.Minute)
		synctest.Wait()
		if _, err := first.file.Stat(); err != nil {
			t.Fatal("closed a completed transfer during ingest")
		}
		h.uploads.finish(first, nil, false)
		if len(h.uploads.pending) != 0 {
			t.Fatal("completed transfer retained")
		}
	})
}

func TestMCPUploadLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := testMCPUploads()
		caller := &mcpCaller{user: &models.User{ID: uuid.New()}, key: uuid.New()}
		in := mcpUpload{Filename: "slow.wav", Total: 100, ID: uuid.NewString()}
		for range 7 {
			if _, _, err := h.stageUpload(caller, in, []byte{1}); err != nil {
				t.Fatal(err)
			}
			in.Offset++
			time.Sleep(9 * time.Minute)
		}
		synctest.Wait()
		if len(h.uploads.pending) != 0 {
			t.Fatal("small writes kept an upload alive beyond one hour")
		}
	})
}

func TestMCPUploadInterruptedImport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		user := &models.User{ID: uuid.New()}
		caller := &mcpCaller{user: user, key: uuid.New()}
		h := testMCPUploads()
		h.Library = &Library{Ingest: &ingest.Service{MusicRoot: t.TempDir()}, UploadQuotaBytes: 100}
		charges := 0
		h.AllowUpload = func(*http.Request) (bool, int) {
			charges++
			return true, 0
		}
		id := uuid.NewString()
		in := mcpUpload{Filename: "audio.wav", Total: 2, ID: id, Data: "YQ=="}
		for range 2 {
			if _, err := h.uploadFile(t.Context(), caller, in); err != nil {
				t.Fatal(err)
			}
		}
		if charges != 1 {
			t.Fatal("duplicate acknowledgement charged a second upload")
		}

		// Interrupt the import at the quota lock after both bytes arrived.
		lock := make(chan struct{}, 1)
		lock <- struct{}{}
		h.Library.uploadLocks.Store(user.ID, lock)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		in.Offset, in.Data = 1, "Yg=="
		if _, err := h.uploadFile(ctx, caller, in); err == nil {
			t.Fatal("expected cancelled import")
		}
		<-lock
		if _, _, err := h.stageUpload(caller, in, []byte("c")); err == nil {
			t.Fatal("allowed changing the final chunk")
		}
		part, _, err := h.stageUpload(caller, in, []byte("b"))
		if err != nil || !part.importing || charges != 2 {
			t.Fatalf("import retry failed: %v, charges %d", err, charges)
		}
		buf := make([]byte, 3)
		if n, _ := part.file.ReadAt(buf, 0); n != 2 || string(buf[:n]) != "ab" {
			t.Fatal("retry changed the staged bytes")
		}
		if _, _, err := h.stageUpload(caller, in, []byte("b")); err == nil {
			t.Fatal("started concurrent import")
		}
		stop := mcpCancel{ID: "{" + strings.ToUpper(id) + "}"}
		if _, err := h.cancelUpload(t.Context(), caller, stop); err == nil {
			t.Fatal("cancelled an active import")
		}
		h.uploads.finish(part, nil, true)
		if _, err := h.cancelUpload(t.Context(), caller, stop); err != nil {
			t.Fatal(err)
		}
		if len(h.uploads.pending) != 0 {
			t.Fatal("cancelled upload retained")
		}
	})
}
