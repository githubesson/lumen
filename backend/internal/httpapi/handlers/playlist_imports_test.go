package handlers

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

func TestPlaylistImportCapacity(t *testing.T) {
	h := &PlaylistImports{jobs: make(map[uuid.UUID]*importJob)}
	add := func(owner uuid.UUID, state string) *importJob {
		id := uuid.New()
		j := &importJob{owner: owner, lastSeen: time.Unix(int64(len(h.jobs)), 0), status: importStatus{ID: id, State: state}}
		h.jobs[id] = j
		return j
	}
	u := uuid.New()
	other := add(uuid.New(), "ready")
	saving := add(u, "ready")
	saving.saving = true
	orphan := add(u, "ready")
	recent := add(u, "ready")
	orphan.lastSeen, recent.lastSeen = time.Now(), time.Now()
	if h.reserve(u) {
		t.Fatal("fresh previews must not be evicted")
	}
	orphan.lastSeen = time.Now().Add(-3 * time.Minute)
	for range 64 {
		add(u, "failed")
	}
	if !h.reserve(u) || h.jobs[orphan.status.ID] != nil || h.jobs[saving.status.ID] == nil || h.jobs[recent.status.ID] == nil || h.jobs[other.status.ID] == nil {
		t.Fatal("only the oldest unused preview belonging to this user should be evicted")
	}
	h.expire(recent.status.ID)
	if h.jobs[recent.status.ID] != nil {
		t.Fatal("expired preview was retained")
	}
	for range 4 {
		add(uuid.New(), "working")
	}
	if h.reserve(u) {
		t.Fatal("exceeded concurrent job limit")
	}
}

func TestPlaylistImportReclaimWorking(t *testing.T) {
	h := &PlaylistImports{jobs: make(map[uuid.UUID]*importJob)}
	u := uuid.New()
	var cancelled []int
	now := time.Now()
	for i, owner := range []uuid.UUID{uuid.New(), u, u, uuid.New()} {
		id := uuid.New()
		h.jobs[id] = &importJob{
			owner: owner, status: importStatus{ID: id, State: "working"}, lastSeen: now.Add(time.Duration(i) * time.Second),
			cancel: func() { cancelled = append(cancelled, i) },
		}
	}
	if h.reserve(u) || len(cancelled) != 0 {
		t.Fatal("recently polled jobs should keep their slots")
	}
	for _, j := range h.jobs {
		j.lastSeen = j.lastSeen.Add(-time.Minute)
	}
	if !h.reserve(u) || len(cancelled) != 1 || cancelled[0] != 1 || len(h.jobs) != 3 {
		t.Fatalf("cancelled jobs: %v", cancelled)
	}
}

func TestPlaylistImportExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := uuid.New()
		job := &importJob{expires: time.Now().Add(previewTTL)}
		h := &PlaylistImports{jobs: map[uuid.UUID]*importJob{id: job}}
		present := func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.jobs[id] != nil
		}
		time.AfterFunc(previewTTL, func() { h.expire(id) })
		time.Sleep(20 * time.Minute)
		h.mu.Lock()
		job.expires = time.Now().Add(previewTTL)
		h.mu.Unlock()
		time.Sleep(11 * time.Minute)
		synctest.Wait()
		if !present() {
			t.Fatal("active preview expired")
		}
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		if present() {
			t.Fatal("idle preview retained")
		}
	})
}
