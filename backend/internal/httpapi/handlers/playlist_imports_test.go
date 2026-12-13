package handlers

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPlaylistImportCapacity(t *testing.T) {
	h := &PlaylistImports{jobs: make(map[uuid.UUID]*importJob)}
	add := func(owner uuid.UUID, state string) *importJob {
		id := uuid.New()
		j := &importJob{owner: owner, started: time.Unix(int64(len(h.jobs)), 0), status: importStatus{ID: id, State: state}}
		h.jobs[id] = j
		return j
	}
	u := uuid.New()
	other := add(uuid.New(), "ready")
	saving := add(u, "ready")
	saving.saving = true
	orphan := add(u, "ready")
	recent := add(u, "ready")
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
