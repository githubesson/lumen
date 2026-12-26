package integration

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
)

func TestRescanSkipsKnownCopies(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.write(m.primary, "original.flac", "Song")
	id := m.ingest(path)
	m.love(id)
	twin := m.write(m.extra, "copy.flac", "Song")
	scan := func(force bool, unchanged int64) {
		t.Helper()
		p := &ingest.RescanProgress{}
		if err := m.svc.RescanWithOptions(m.ctx, p, ingest.RescanOptions{Force: force}); err != nil {
			t.Fatal(err)
		}
		if p.Total.Load() != 2 || p.Processed.Load() != 2 || p.Dedup.Load() != 2 || p.Unchanged.Load() != unchanged {
			t.Fatalf("total=%d processed=%d dedup=%d unchanged=%d, want 2/2/2/%d", p.Total.Load(), p.Processed.Load(), p.Dedup.Load(), p.Unchanged.Load(), unchanged)
		}
		if got := snapshotTrack(t, m.ctx, m.pool, id); got.FilePath != path || len(got.Aliases) != 1 {
			t.Fatalf("track = %+v", got)
		}
	}
	scan(false, 1)
	scan(false, 2)
	scan(true, 0)
	scan(false, 2)
	if err := m.lib.RecordIngestError(m.ctx, twin, "retry"); err != nil {
		t.Fatal(err)
	}
	scan(false, 1)
	scan(false, 2)
	m.exec(`DELETE FROM track_aliases WHERE track_id=$1`, id)
	scan(false, 1) // the alias must be recorded again
	other := redteamTrack(t, m.ctx, m.pool, nil, nil)
	m.exec(`INSERT INTO track_aliases(track_id, file_path) VALUES($1,$2)`, other, twin)
	scan(false, 1) // two tracks now claim the same copy
	m.exec(`DELETE FROM track_aliases WHERE track_id=$1`, other)
	scan(false, 2)

	// A copy can be the only recording left. Keep the listener's track.
	m.remove(path)
	m.write(m.primary, "neighbor.flac", "Another song")
	m.rescan()
	if m.at(twin) != id {
		t.Fatal("the surviving copy lost its track")
	}
	m.wantRefs(id, loved)
}

func TestRescanRechecksOriginalWhenCopyIsQueued(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.write(m.primary, "0.flac", "Song")
	id := m.ingest(path)
	m.love(id)
	twin := m.write(m.primary, "2.flac", "Song")
	m.ingest(twin)
	if p := m.rescan(); p.Unchanged.Load() != 2 {
		t.Fatal("copy wasn't remembered")
	}

	// The walk has already counted the original as unchanged and queued
	// the copy behind a slow cover. Overwrite the original before the
	// writer reaches the copy. Pruning won't help: both paths still exist.
	pic := coverJPEG(t, 6)
	m.song(m.primary, "1.flac", "Held", append(m.tags("Held"), pictureTag(pic))...)
	m.write(m.primary, "3.flac", "Last")
	replacement := m.write(t.TempDir(), "new.flac", "Different song")
	p := &ingest.RescanProgress{}
	m.svc.Storage = &heldStore{Storage: m.svc.Storage, key: coverKey(t, pic), hold: func() error {
		if err := waitFor(t, "copy to be queued", func() bool { return p.Total.Load() == 4 }); err != nil {
			return err
		}
		return os.Rename(replacement, path)
	}}
	if err := m.svc.Rescan(m.ctx, p); err != nil {
		t.Fatal(err)
	}
	if p.Unchanged.Load() != 1 || m.at(twin) != id {
		t.Fatalf("unchanged=%d, tracks=%v", p.Unchanged.Load(), m.live())
	}
	m.rescan()
	if m.at(path) == id || m.at(twin) != id {
		t.Fatalf("tracks after the next scan = %v", m.live())
	}
	m.wantRefs(id, loved)
}

func TestRescanRechecksCopyAfterEdits(t *testing.T) {
	for _, edited := range []bool{false, true} {
		m := newMovedLibrary(t)
		path := m.song(m.primary, "original.flac", "Song", "TITLE=Original")
		id := m.ingest(path)
		twin := m.song(m.extra, "copy.flac", "Song", "TITLE=Copy")
		m.ingest(twin)
		want := "Fuller"
		if edited {
			want = "Edited in the app"
			if err := m.lib.UpdateTrack(m.ctx, id, library.TrackPatch{Title: &want}); err != nil {
				t.Fatal(err)
			}
		}
		m.save(twin, "Song", m.tags("Fuller")...)
		m.rescan()
		if s := snapshotTrack(t, m.ctx, m.pool, id); s.Title != want || s.FilePath != path {
			t.Fatalf("track = %+v, want %s at %s", s, want, path)
		}

		// In-place overwrite, same length and restored mtime.
		m.rescan()
		before, err := os.Stat(twin)
		if err != nil {
			t.Fatal(err)
		}
		m.save(twin, "Else", m.tags("Fuller")...)
		if err := os.Chtimes(twin, time.Time{}, before.ModTime()); err != nil {
			t.Fatal(err)
		}
		m.rescan()
		if m.at(twin) == id || m.at(path) != id {
			t.Fatalf("tracks after overwrite = %v", m.live())
		}
	}
}

func TestRescanRetriesIncompleteCopy(t *testing.T) {
	m := newMovedLibrary(t)
	m.ingest(m.write(m.primary, "original.flac", "Song"))
	pic := coverJPEG(t, 7)
	twin := m.song(m.extra, "copy.flac", "Song", append(m.tags("Song"), pictureTag(pic))...)
	m.ingest(twin)
	if p := m.rescan(); p.Unchanged.Load() != 2 {
		t.Fatal("copy wasn't remembered")
	}
	store := m.svc.Storage
	m.svc.Storage = &heldStore{Storage: store, key: coverKey(t, pic), hold: func() error {
		return errors.New("cover storage offline")
	}}
	m.forceRescan()
	m.svc.Storage = store
	for _, want := range []int64{1, 2} {
		if p := m.rescan(); p.Unchanged.Load() != want {
			t.Fatalf("unchanged=%d, want %d", p.Unchanged.Load(), want)
		}
	}
}

func TestRescanKnownCopyWhenDriveLeaves(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.write(m.extra, "original.flac", "Song")
	id := m.ingest(path)
	m.love(id)
	twin := m.write(m.primary, "copy.flac", "Song")
	m.ingest(twin)
	m.rescan()
	away := filepath.Join(t.TempDir(), "offline")
	m.move(m.extra, away)
	p := m.rescan()
	if p.Unchanged.Load() != 0 || p.Pruned.Load() != 0 || len(kept(p)) != 1 || m.at(path) != id {
		t.Fatalf("unplugged drive: kept=%v, tracks=%v", kept(p), m.live())
	}
	m.move(away, m.extra)
	m.rescan()
	// Removing a configured root, even a readable one, is different.
	m.roots = []string{m.primary}
	m.rescan()
	m.wantOnly(id, twin)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

// Which copy should supply the tags can change even if neither file did.
func TestRescanKnownCopyCanBecomeFuller(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.write(m.primary, "original.flac", "Song")
	id := m.ingest(path)
	twin := m.write(m.extra, "copy.flac", "Song")
	m.ingest(twin)
	m.exec(`DELETE FROM track_artists WHERE track_id=$1`, id)
	if p := m.rescan(); p.Unchanged.Load() != 1 {
		t.Fatal("the copy should have supplied the missing artist")
	}
	if got := snapshotTrack(t, m.ctx, m.pool, id); len(got.Artists) != 1 || got.FilePath != path {
		t.Fatalf("track = %+v", got)
	}
}
