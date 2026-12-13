package handlers

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/models"
)

// Idle expiry reclaims a user's slots and closes the staging files. Advancing
// one transfer refreshes only that transfer's timer.
func TestMCPUploadExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var uploads mcpUploads
		caller := &mcpCaller{user: &models.User{ID: uuid.New()}, key: uuid.New()}
		start := mcpUpload{Filename: "audio.flac", Total: 3}
		first, _, err := uploads.append(caller, start, []byte{1})
		if err != nil {
			t.Fatal(err)
		}
		second, _, err := uploads.append(caller, start, []byte{1})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := uploads.append(caller, start, []byte{1}); err == nil {
			t.Fatal("accepted a third incomplete upload")
		}
		time.Sleep(6 * time.Minute)
		next := start
		next.ID, next.Offset = first.id, 1
		if _, _, err := uploads.append(caller, next, []byte{2}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := uploads.append(caller, next, []byte{2}); err != nil || first.written != 2 {
			t.Fatal("retry failed or appended duplicate bytes")
		}
		if _, _, err := uploads.append(caller, next, []byte{9}); err == nil {
			t.Fatal("accepted conflicting data for a duplicate offset")
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if _, err := second.file.Stat(); err == nil || len(uploads.pending) != 1 {
			t.Fatal("idle transfer still open")
		}
		next.Offset = 2
		if _, _, err := uploads.append(caller, next, []byte{3}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(11 * time.Minute)
		synctest.Wait()
		if _, err := first.file.Stat(); err != nil {
			t.Fatal("closed a completed transfer during ingest")
		}
		uploads.finish(first, nil)
		if len(uploads.pending) != 0 {
			t.Fatal("completed transfer retained")
		}
	})
}

func TestMCPUploadLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var uploads mcpUploads
		caller := &mcpCaller{user: &models.User{ID: uuid.New()}, key: uuid.New()}
		in := mcpUpload{Filename: "slow.wav", Total: 100, ID: uuid.NewString()}
		for range 7 {
			if _, _, err := uploads.append(caller, in, []byte{1}); err != nil {
				t.Fatal(err)
			}
			in.Offset++
			time.Sleep(9 * time.Minute)
		}
		synctest.Wait()
		if len(uploads.pending) != 0 {
			t.Fatal("small writes kept an upload alive beyond one hour")
		}
	})
}
