package ingest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// at returns the only live track at path once it was made from the file that
// is there now, uuid.Nil until then.
func (l *watchedLibrary) at(path string) (id uuid.UUID) {
	l.t.Helper()
	n := 0
	for i, p := range l.live() {
		if p == path {
			id, n = i, n+1
		}
	}
	info, err := os.Stat(path)
	if n != 1 || err != nil {
		return uuid.Nil
	}
	var read bool
	if err := l.pool.QueryRow(l.ctx, `SELECT COALESCE(ingested_mtime_ns = $2, FALSE) FROM tracks WHERE id = $1`, id, info.ModTime().UnixNano()).Scan(&read); err != nil || !read {
		return uuid.Nil
	}
	return id
}

// Another recording put in a song's place while the server runs.
func TestWatcherReplacesARecording(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(l *watchedLibrary, path string)
	}{
		{"written over", func(l *watchedLibrary, path string) {
			l.record(l.primary, "album/song.flac", "Song", "Better rip")
		}},
		{"from a temporary file", func(l *watchedLibrary, path string) {
			l.rename(l.record(l.primary, "album/.song.flac.tmp", "Song", "Better rip"), path)
		}},
		{"deleted first", func(l *watchedLibrary, path string) {
			if err := os.Remove(path); err != nil {
				l.t.Fatal(err)
			}
			l.record(l.primary, "album/song.flac", "Song", "Better rip")
		}},
		{"with its folder", func(l *watchedLibrary, path string) {
			outside := l.t.TempDir()
			l.record(outside, "album/song.flac", "Song", "Better rip")
			l.write(outside, "album/other.flac", "Other")
			l.rename(filepath.Dir(path), filepath.Join(outside, "before"))
			l.rename(filepath.Join(outside, "album"), filepath.Dir(path))
		}},
		{"twice", func(l *watchedLibrary, path string) {
			old := l.at(path)
			l.record(l.primary, "album/song.flac", "Song", "Good rip")
			l.until("the first is ingested", func() bool {
				now := l.at(path) // Nil while there are two
				return len(l.live()) == 3 || now != uuid.Nil && now != old
			})
			l.record(l.primary, "album/song.flac", "Song", "Better rip")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := watchLibrary(t)
			l.write(l.primary, "album/other.flac", "Other")
			path, old := l.add(l.primary, "album/song.flac", "Song")
			l.settle()
			tc.replace(l, path)
			l.until("one track is left of the song", func() bool {
				now := l.at(path)
				return len(l.live()) == 2 && now != uuid.Nil && now != old
			})
			l.settle()
			l.wantAt(l.at(path), path)
		})
	}
}

func TestWatcherDropsASongWrittenOver(t *testing.T) {
	l := watchLibrary(t)
	path, old := l.add(l.primary, "song.flac", "Song")
	l.settle()
	l.write(l.primary, "song.flac", "Another song")
	l.until("the old song is gone", func() bool {
		now := l.at(path)
		return len(l.live()) == 1 && now != uuid.Nil && now != old
	})
	l.wantLoved(old) // should it come back
}

// The old recording was kept, so its track goes on with that.
func TestWatcherFollowsARecordingBeforeItIsReplaced(t *testing.T) {
	for _, tc := range []struct {
		name string
		keep func(l *watchedLibrary, path string) (to string)
	}{
		{"moved away", func(l *watchedLibrary, path string) string {
			to := filepath.Join(l.primary, "kept.flac")
			l.rename(path, to)
			return to
		}},
		{"copied", func(l *watchedLibrary, path string) string { return l.write(l.primary, "kept.flac", "Song") }},
		{"copied long before", func(l *watchedLibrary, path string) string {
			to := l.write(l.extra, "kept.flac", "Song")
			time.Sleep(3 * l.w.debounce)
			l.settle()
			return to
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := watchLibrary(t)
			path, old := l.add(l.primary, "song.flac", "Song")
			l.settle()
			to := tc.keep(l, path)
			l.record(l.primary, "song.flac", "Song", "Better rip")
			l.until("both have a track", func() bool { return l.live()[old] == to && l.at(path) != uuid.Nil })
			time.Sleep(3 * l.w.removals.hold)
			l.settle()
			if len(l.live()) != 2 {
				t.Errorf("library = %v, want two tracks", l.live())
			}
			l.wantAt(old, to)
		})
	}
}

// A file that turns up slowly is waited for: until it is read, the recording
// that was replaced may still be in it.
func TestWatcherWaitsForTheOldRecording(t *testing.T) {
	l := watchLibraryHolding(t, 20*time.Millisecond) // shorter than it takes to read a file
	path, old := l.add(l.primary, "song.flac", "Song")
	l.settle()
	l.record(l.primary, "song.flac", "Song", "Better rip")
	time.Sleep(60 * time.Millisecond)
	to := l.write(l.primary, "kept.flac", "Song")
	l.until("both have a track", func() bool { return l.at(path) != uuid.Nil && l.at(to) != uuid.Nil })
	time.Sleep(200 * time.Millisecond)
	l.settle()
	l.wantAt(old, to)
}

// A file that goes while an earlier reading of it is held stays held itself.
func TestWatcherHoldsAFileReadBefore(t *testing.T) {
	l := watchLibraryHolding(t, 300*time.Millisecond)
	path := l.write(l.primary, "song.flac", "Song")
	l.w.removals.add(path, true)
	time.Sleep(200 * time.Millisecond)
	l.w.holdRemoval(path)
	time.Sleep(200 * time.Millisecond) // the reading is due
	if !l.svc.gone.has(path) {
		t.Error("the file is no longer held")
	}
}

// A rescan doesn't decide about files the watcher saw go.
func TestRescanLeavesReplacedFilesToTheWatcher(t *testing.T) {
	l := watchLibraryHolding(t, time.Hour)
	path, old := l.add(l.primary, "song.flac", "Song")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	l.record(l.primary, "song.flac", "Song", "Better rip")
	l.until("the new file is ingested", func() bool { return len(l.live()) == 2 })
	if err := l.svc.Rescan(l.ctx, &RescanProgress{}); err != nil {
		t.Fatal(err)
	}
	if live := l.live(); live[old] != path || len(live) != 2 {
		t.Errorf("library = %v, want both tracks still there", live)
	}
}

// What can't be told apart from a drive that went away, or from a file that
// is still being copied, changes nothing.
func TestAReplacedFileThatCannotBeRead(t *testing.T) {
	l := watchLibraryHolding(t, time.Hour)
	path, old := l.add(l.primary, "song.flac", "Song")
	for _, tc := range []struct {
		name   string
		change func() error
	}{
		{"unreadable", func() error { return os.WriteFile(path, []byte("half a file"), 0o600) }},
		{"not in the library yet", func() error { l.record(l.primary, "song.flac", "Song", "Better rip"); return nil }},
		{"missing", func() error { return os.Remove(path) }},
	} {
		if err := tc.change(); err != nil {
			t.Fatal(err)
		}
		l.svc.settleReplaced(context.Background(), []string{path}, false)
		if l.live()[old] != path {
			t.Fatalf("%s: library = %v, want the track kept", tc.name, l.live())
		}
	}
	l.svc.settleReplaced(context.Background(), []string{path}, true)
	if len(l.live()) != 0 {
		t.Errorf("library = %v, want nothing left of a file that went", l.live())
	}
}
