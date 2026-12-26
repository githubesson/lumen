package ingest

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/jackc/pgx/v5"
)

// watchLimit stands in for the system's inotify limit: while full, no folder
// can be watched, or none of those it is for.
type watchLimit struct {
	full  atomic.Bool
	only  func(dir string) bool
	tries atomic.Int64
}

func (m *watchLimit) add(fw *fsnotify.Watcher, dir string) error {
	m.tries.Add(1)
	// Adding a watch again takes no other one.
	if m.full.Load() && (m.only == nil || m.only(dir)) && !slices.Contains(fw.WatchList(), dir) {
		return syscall.ENOSPC
	}
	return fw.Add(dir)
}

// limited returns a watcher that looks at a file twice without a wait between.
func (l *catchUpLibrary) limited(only func(dir string) bool) (*Watcher, *watchLimit) {
	m := &watchLimit{only: only}
	m.full.Store(true)
	w := NewWatcher(l.svc)
	w.add = m.add
	w.settle = 0
	w.debounce = 5 * time.Millisecond
	return w, m
}

// run starts w for real, with inotify's events and its own checks.
func (l *catchUpLibrary) run(w *Watcher) {
	l.t.Helper()
	w.removals.hold = 2 * w.debounce // as it is by default
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	l.t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			l.t.Error("the watcher hangs")
		}
	})
	l.eventually("it is watching", w.primed.Load)
}

func (w *Watcher) counts() (watched, unwatched int) {
	w.fwMu.Lock()
	defer w.fwMu.Unlock()
	return len(w.watchSet), len(w.unwatched)
}

// difference says how the library differs from the files on disk. A file that
// was overwritten with another recording keeps the track of the one before,
// wherever it is.
func (l *catchUpLibrary) difference() string {
	l.t.Helper()
	disk := map[string]string{}
	err := filepath.WalkDir(l.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		disk[path], err = AudioSHA256(context.Background(), path)
		return err
	})
	if err != nil {
		return err.Error()
	}
	rows, err := l.pool.Query(context.Background(), `SELECT file_path, audio_sha256 FROM tracks
		WHERE deleted_at IS NULL AND starts_with(file_path, $1)`, l.root)
	if err != nil {
		l.t.Fatal(err)
	}
	var path string
	var sum []byte
	tracks := map[string][]string{}
	if _, err := pgx.ForEachRow(rows, []any{&path, &sum}, func() error {
		tracks[path] = append(tracks[path], hex.EncodeToString(sum))
		return nil
	}); err != nil {
		l.t.Fatal(err)
	}
	var out []string
	for path, sum := range disk {
		if !slices.Contains(tracks[path], sum) {
			out = append(out, "missing or old: "+path)
		} else if len(tracks[path]) > 1 && path != l.overwritten {
			out = append(out, "has the track of another file too: "+path)
		}
	}
	for path := range tracks {
		if _, ok := disk[path]; !ok {
			out = append(out, "not on disk: "+path)
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// dropGone does what Run does some time after files went.
func (l *catchUpLibrary) dropGone(w *Watcher) {
	l.t.Helper()
	w.removals.mu.Lock()
	held := w.removals.held
	w.removals.held = nil
	w.removals.mu.Unlock()
	var paths []string
	for _, r := range held {
		if r.read {
			continue // it didn't go
		}
		w.svc.gone.remove(r.path)
		paths = append(paths, r.path)
	}
	w.svc.dropMissing(context.Background(), paths)
}

// follow waits until the library has just the files on disk, doing check
// between looks if there is one.
func (l *catchUpLibrary) follow(what string, check func(context.Context) time.Duration) {
	l.t.Helper()
	diff := "?"
	for deadline := time.Now().Add(30 * time.Second); diff != ""; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			l.t.Fatalf("%s:\n%s", what, diff)
		}
		if check != nil {
			check(context.Background())
		}
		diff = l.difference()
	}
}

func (l *catchUpLibrary) must(err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
}

// Whatever happens to the files of a folder that couldn't be watched, the
// library ends up as it does with inotify's events.
func TestUnwatchedFoldersFollowTheDisk(t *testing.T) {
	for _, mode := range []string{"watched", "unwatched", "only the root is watched", "only the root is unwatched"} {
		t.Run(mode, func(t *testing.T) {
			l := newCatchUpLibrary(t)
			for i, name := range []string{"a/1", "a/2", "a/3", "a/disc/1", "b/1", "b/deep/er/1", "c/1", "c/sub/1", "d/1", "d/2", "e/1"} {
				// Of different sizes, as they can all get the same mtime.
				l.write(name+".flac", name+strings.Repeat(".", i))
			}
			l.rescan()
			in := func(rel string) string { return filepath.Join(l.root, rel) }
			away := t.TempDir()

			w, limit := l.limited(func(dir string) bool {
				switch mode {
				case "only the root is watched":
					return dir != l.root
				case "only the root is unwatched":
					return dir == l.root
				}
				return true
			})
			limit.full.Store(mode != "watched")
			l.run(w)

			follow := func(what string) {
				t.Helper()
				l.follow(what, w.checkUnwatched)
			}
			follow("at the start")
			l.write("a/new.flac", "new")
			follow("a new file")
			l.overwritten = l.write("a/1.flac", "another recording")
			follow("a changed file")
			l.must(os.Remove(in("a/2.flac")))
			follow("a removed file")
			l.must(os.Rename(in("a/3.flac"), in("a/three.flac")))
			follow("a renamed file")
			l.must(os.Rename(in("a/three.flac"), in("a/disc/three.flac")))
			follow("a file moved to another folder")
			l.write("new/disc 1/1.flac", "in new folders")
			follow("a file in new folders")
			l.write("new/disc 1/2.flac", "in new folders, later")
			follow("a file in a folder that was new")
			l.must(os.Rename(in("b"), filepath.Join(away, "b")))
			follow("a folder moved out")
			l.must(os.Rename(filepath.Join(away, "b"), in("back")))
			follow("a folder moved in")
			l.write("back/deep/er/2.flac", "in a folder that was moved in")
			follow("a file in a folder that was moved in")
			l.must(os.Rename(in("c"), in("see")))
			follow("a renamed folder")
			l.write("see/sub/2.flac", "in a renamed folder")
			l.write("c/sub/2.flac", "in a new folder of the old name")
			follow("files in a renamed folder and its old name")
			l.must(os.RemoveAll(in("d")))
			follow("a removed folder")
			l.write("d/3.flac", "in a folder made again")
			follow("a folder made again")
			l.write("d/4.flac", "in a folder made again, later")
			follow("a file in a folder made again")
			l.must(os.RemoveAll(in("e")))
			l.must(os.Rename(in("back"), in("e")))
			follow("a folder in place of another")
			l.write("e/deep/er/3.flac", "in place of another")
			follow("a file in a folder in place of another")
			l.write(".users/someone/upload.flac", "upload")
			follow("a personal upload")
		})
	}
}

// Nothing says when a file being copied into an unwatched folder is complete,
// so it is read once it stopped changing.
func TestUnwatchedFileIsReadOnceItStoppedChanging(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("album/known.flac", "known")
	l.rescan()
	w, _ := l.limited(nil)
	w.settle = 20 * time.Millisecond
	l.watchWith(w)
	ctx := context.Background()
	reads := func(what string, want ...string) {
		t.Helper()
		w.checkUnwatched(ctx)
		if got := l.scheduled(w); !slices.Equal(got, want) {
			t.Fatalf("%s: reads %q, want %q", what, got, want)
		}
	}
	reads("nothing new")

	path := filepath.Join(l.root, "album", "copy.flac")
	f, err := os.Create(path)
	l.must(err)
	defer f.Close()
	for _, part := range [][]byte{l.flac[:10], l.flac[10:30], l.flac[30:]} {
		_, err := f.Write(part)
		l.must(err)
		reads("being copied")
		time.Sleep(2 * w.settle)
	}
	reads("complete", "album/copy.flac")
	reads("read before")

	// Looks right after each other don't show that it stopped, nor do they
	// start the wait again.
	w.settle = time.Second
	l.write("album/copy.flac", "changed")
	start := time.Now()
	reads("changed")
	reads("a moment later")
	for time.Since(start) < w.settle/2 {
		w.checkUnwatched(ctx)
	}
	time.Sleep(w.settle * 3 / 5)
	reads("later", "album/copy.flac")
	w.settle = 0

	// A folder that comes with a file that is still being copied.
	l.write("new/copy.flac", "half")
	reads("new folder")
	l.write("new/copy.flac", "half, and the other half")
	reads("grew")
	reads("stopped growing", "new/copy.flac")
	reads("read before")

	// The same when its parent's event told of it.
	made := filepath.Dir(l.write("made/copy.flac", "half"))
	w.handle(ctx, fsnotify.Event{Name: made, Op: fsnotify.Create})
	if got := l.scheduled(w); len(got) != 0 {
		t.Fatalf("reads %q at once", got)
	}
	reads("made", "made/copy.flac")
}

// Duplicates and files that can't be read have no fingerprint in the
// database. A check reads them once, even before a rescan.
func TestUnwatchedDuplicatesAndBrokenFilesAreReadOnce(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.svc.MusicRoot = t.TempDir()
	l.svc.Roots = func(context.Context) []string { return []string{l.root} }
	l.write("album/song.flac", "song")
	l.rescan()
	w, _ := l.limited(nil)
	l.watchWith(w)
	ctx := context.Background()

	l.write("album/duplicate.flac", "song")
	broken := filepath.Join(l.root, "album", "broken.flac")
	l.must(os.WriteFile(broken, []byte("not a song"), 0o644))
	files := []string{"album/broken.flac", "album/duplicate.flac"}
	read := map[string]int{}
	check := func(n int) {
		for range n {
			w.checkUnwatched(ctx)
			for _, rel := range l.scheduled(w) {
				read[rel]++
				l.svc.IngestFile(ctx, filepath.Join(l.root, rel))
			}
		}
	}
	check(5)
	if want := map[string]int{files[0]: 1, files[1]: 1}; !maps.Equal(read, want) {
		t.Fatalf("5 checks read %v, want %v", read, want)
	}
	// Restart without the in-memory record of the successful duplicate.
	l.svc = &Service{
		DB: l.pool, Library: l.svc.Library, Storage: l.svc.Storage,
		MusicRoot: l.svc.MusicRoot, Roots: l.svc.Roots, Logger: l.svc.Logger,
	}
	if p := l.rescan(); p.Processed.Load()-p.Unchanged.Load() != 2 {
		t.Fatalf("a rescan reads %d files: this test needs both without a fingerprint", p.Processed.Load()-p.Unchanged.Load())
	}

	// Those that were there before are left to a rescan, as in a watched folder.
	w, _ = l.limited(nil)
	l.watchWith(w)
	clear(read)
	check(5)
	if len(read) != 0 {
		t.Fatalf("after a restart it reads %v", read)
	}
	l.must(os.WriteFile(broken, append(slices.Clone(l.flac), "repaired"...), 0o644))
	check(5)
	if want := map[string]int{files[0]: 1}; !maps.Equal(read, want) {
		t.Fatalf("after the repair it reads %v, want %v", read, want)
	}
}

// Once watches are free again the folders get theirs, and what happened up to
// that moment isn't lost.
func TestUnwatchedFoldersGetTheirWatchesBack(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("album/known.flac", "known")
	gone := l.write("album/gone.flac", "gone")
	l.write("album/disc/known.flac", "known too")
	l.rescan()
	w, limit := l.limited(nil)
	l.watchWith(w)
	ctx := context.Background()
	if watched, unwatched := w.counts(); watched != 0 || unwatched != 3 {
		t.Fatalf("%d folders watched, %d not; want none of 3", watched, unwatched)
	}

	l.write("album/seen once.flac", "seen once")
	w.checkUnwatched(ctx)
	if got := l.scheduled(w); len(got) != 0 {
		t.Fatalf("reads %q", got)
	}
	l.write("album/not seen.flac", "not seen")
	l.write("album/new/not seen.flac", "not seen, new folder")
	l.must(os.Remove(gone))
	limit.full.Store(false)
	w.checkUnwatched(ctx)
	want := []string{"album/new/not seen.flac", "album/not seen.flac", "album/seen once.flac"}
	if got := l.scheduled(w); !slices.Equal(got, want) {
		t.Fatalf("reads %q, want %q", got, want)
	}
	l.dropGone(w)
	if diff := l.difference(); strings.Contains(diff, "not on disk") {
		t.Fatal(diff)
	}
	if watched, unwatched := w.counts(); watched != 4 || unwatched != 0 {
		t.Fatalf("%d folders watched, %d not; want all 4", watched, unwatched)
	}
	l.write("album/disc/after.flac", "after")
	select {
	case ev := <-w.fw.Events:
		if filepath.Base(ev.Name) != "after.flac" && filepath.Base(ev.Name) != "new" {
			t.Fatalf("event %v", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no events")
	}
	tries := limit.tries.Load()
	w.checkUnwatched(ctx)
	if got := limit.tries.Load() - tries; got != 0 {
		t.Fatalf("a check with nothing to check adds %d watches", got)
	}
}

// Watches run out and come free while files and folders come and go. Every
// file on disk ends up in the library and no other.
func TestNothingIsLostWhileWatchesRunOutAndComeFree(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("0/first.flac", "first")
	l.rescan()
	w, limit := l.limited(func(string) bool { return rand.IntN(3) > 0 })
	w.checkEvery = time.Millisecond
	w.settle = 50 * time.Millisecond
	w.debounce = 300 * time.Millisecond // what is gone is always handled by then
	l.run(w)

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-time.After(rand.N(30 * time.Millisecond)):
				limit.full.Store(!limit.full.Load())
			}
		}
	}()
	away := t.TempDir()
	change := func(worker, i int) error {
		path := filepath.Join(l.root, fmt.Sprintf("%d/%d", worker, rand.IntN(4)))
		to := fmt.Sprintf("%s was %d", path, i)
		switch rand.IntN(9) {
		case 0:
			return os.RemoveAll(path)
		case 1:
			to = filepath.Join(l.root, fmt.Sprintf("%d/%d from %d", rand.IntN(4), i, worker))
			fallthrough
		case 2:
			if err := os.Rename(path, to); !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return nil
		}
		// Moved into place, as nothing here waits for it to be complete.
		name := fmt.Sprintf("%d %d.flac", worker, i)
		return errors.Join(
			os.WriteFile(filepath.Join(away, name), append(slices.Clone(l.flac), name...), 0o644),
			os.MkdirAll(filepath.Join(path, "sub"), 0o755),
			os.Rename(filepath.Join(away, name), filepath.Join(path, "sub", name)),
		)
	}
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			for i := range 60 {
				if err := change(worker, i); err != nil {
					t.Error(err)
				}
				time.Sleep(rand.N(10 * time.Millisecond))
			}
		})
	}
	wg.Wait()
	close(stop)
	<-stopped

	limit.full.Store(true)
	l.follow("out of watches", nil)
	limit.full.Store(false)
	l.eventually("every folder is watched", func() bool { _, n := w.counts(); return n == 0 })
	l.follow("every folder watched", nil)
	n := 0
	l.must(filepath.WalkDir(l.root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			rel, _ := filepath.Rel(l.root, path)
			l.write(filepath.Join(rel, "last.flac"), fmt.Sprint("last ", n))
			n++
		}
		return err
	}))
	l.follow("a last file in every folder", nil)
}

// A disk that isn't there right now has not lost its files.
func TestUnwatchedFolderThatIsAwayKeepsItsTracks(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read every folder")
	}
	l := newCatchUpLibrary(t)
	music := filepath.Join(l.root, "music")
	l.svc.Roots = func(context.Context) []string { return []string{music} }
	l.svc.MusicRoot = music
	l.write("music/song.flac", "song")
	l.write("music/album/song.flac", "album song")
	l.rescan()
	w, _ := l.limited(nil)
	l.watchWith(w)
	ctx := context.Background()
	tracks := func() (n int) {
		t.Helper()
		l.must(l.pool.QueryRow(ctx, `SELECT count(*) FROM tracks WHERE deleted_at IS NULL AND starts_with(file_path, $1)`, l.root).Scan(&n))
		return n
	}
	disk := filepath.Join(l.root, "disk")
	for _, away := range []struct {
		how       string
		out, back func()
	}{
		{"unreadable", func() { l.must(os.Chmod(music, 0)) }, func() { l.must(os.Chmod(music, 0o755)) }},
		{"a folder in it unreadable", func() { l.must(os.Chmod(music+"/album", 0)) }, func() { l.must(os.Chmod(music+"/album", 0o755)) }},
		{"no root", func() { l.must(os.Rename(music, disk)) }, func() { l.must(os.Rename(disk, music)) }},
		{
			"an empty mount point",
			func() { l.must(os.Rename(music, disk)); l.must(os.Mkdir(music, 0o755)) },
			func() { l.must(os.Remove(music)); l.must(os.Rename(disk, music)) },
		},
	} {
		away.out()
		for range 3 {
			w.checkUnwatched(ctx)
		}
		n := tracks()
		away.back()
		if n != 2 {
			t.Fatalf("%s: %d of 2 tracks left", away.how, n)
		}
		w.checkUnwatched(ctx)
		w.checkUnwatched(ctx)
		if got := l.scheduled(w); tracks() != 2 || len(got) != 0 {
			t.Fatalf("back after %s: %d of 2 tracks left, reads %q", away.how, tracks(), got)
		}
		l.write("music/album/"+away.how+".flac", away.how)
		w.checkUnwatched(ctx)
		w.checkUnwatched(ctx)
		if got, want := l.scheduled(w), []string{"music/album/" + away.how + ".flac"}; !slices.Equal(got, want) {
			t.Fatalf("back after %s: reads %q, want %q", away.how, got, want)
		}
	}
}

// A watched folder in an unwatched one can turn out to be another without an
// event. Then what it held is gone, unless that is still on a disk that isn't
// mounted there anymore.
func TestWatchedFolderReplacedInUnwatchedOne(t *testing.T) {
	for _, tt := range []struct {
		name    string
		swap    func(l *catchUpLibrary, w *Watcher, album string)
		live    int
		scanned []string
	}{
		{"another folder", func(l *catchUpLibrary, _ *Watcher, _ string) { l.write("album/new.flac", "new") }, 0, []string{"album/new.flac"}},
		{"an empty mount point", func(*catchUpLibrary, *Watcher, string) {}, 1, nil},
		{"another disk", func(l *catchUpLibrary, w *Watcher, album string) {
			l.write("album/new.flac", "new")
			id := w.watchSet[album]
			id.dev++
			w.watchSet[album] = id
		}, 1, []string{"album/new.flac"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newCatchUpLibrary(t)
			album := filepath.Dir(l.write("album/song.flac", "song"))
			l.rescan()
			w, _ := l.limited(func(dir string) bool { return dir == l.root })
			l.watchWith(w)
			l.must(os.Rename(album, filepath.Join(t.TempDir(), "away")))
			l.must(os.Mkdir(album, 0o755))
			tt.swap(l, w, album)
			w.checkUnwatched(context.Background())
			if got := l.scheduled(w); !slices.Equal(got, tt.scanned) {
				t.Errorf("reads %q, want %q", got, tt.scanned)
			}
			l.dropGone(w)
			var live int
			l.must(l.pool.QueryRow(context.Background(), `SELECT count(*) FROM tracks WHERE deleted_at IS NULL AND starts_with(file_path, $1)`, l.root).Scan(&live))
			if live != tt.live {
				t.Errorf("%d of its tracks left, want %d", live, tt.live)
			}
			if id := w.watchSet[album]; id != currentID(album) {
				t.Errorf("the folder there now is not watched")
			}
		})
	}
}

// Folders added while running are read even though they can't be watched, and
// nothing in a removed one is.
func TestUnwatchedRootAddedAndRemoved(t *testing.T) {
	l := newCatchUpLibrary(t)
	added := filepath.Join(l.root, "added")
	l.write("added/known.flac", "known")
	l.write("first/known.flac", "known too")
	l.rescan()
	l.write("added/disc/new.flac", "new")
	roots := []string{filepath.Join(l.root, "first")}
	l.svc.Roots = func(context.Context) []string { return roots }
	l.svc.MusicRoot = roots[0]
	w, _ := l.limited(nil)
	l.watchWith(w)
	ctx := context.Background()

	roots = append(roots, added)
	w.Refresh(ctx)
	w.checkUnwatched(ctx)
	if got, want := l.scheduled(w), []string{"added/disc/new.flac"}; !slices.Equal(got, want) {
		t.Fatalf("reads %q, want %q", got, want)
	}

	l.write("added/disc/later.flac", "later")
	w.checkUnwatched(ctx)
	roots = roots[:1]
	w.Refresh(ctx)
	w.checkUnwatched(ctx)
	if got := l.scheduled(w); len(got) != 0 {
		t.Fatalf("reads %q in a removed root", got)
	}
	if _, unwatched := w.counts(); unwatched != 1 {
		t.Fatalf("%d folders kept, want the first root only", unwatched)
	}
}

// With every folder watched there are no checks, and once the last folder gets
// its watch they stop.
func TestChecksRunOnlyWhileAFolderIsUnwatched(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("album/song.flac", "song")
	w, limit := l.limited(nil)
	limit.full.Store(false)
	w.checkEvery = time.Millisecond
	l.run(w)
	quiet := func(what string) {
		t.Helper()
		before := limit.tries.Load()
		time.Sleep(50 * time.Millisecond)
		if got := limit.tries.Load(); got != before {
			t.Fatalf("%s: %d tries to add a watch", what, got-before)
		}
		// It takes this signal only when it isn't doing checks.
		w.needsChecks <- struct{}{}
		l.eventually("the checks have stopped", func() bool { return len(w.needsChecks) == 0 })
	}
	quiet("every folder watched")
	limit.full.Store(true)
	l.write("new/song.flac", "new")
	before := limit.tries.Load()
	l.eventually("it checks", func() bool { return limit.tries.Load() > before+5 })
	limit.full.Store(false)
	l.eventually("the folder is watched", func() bool { _, n := w.counts(); return n == 0 })
	quiet("watched again")
}

func TestCheckInterval(t *testing.T) {
	w := NewWatcher(&Service{})
	for took, want := range map[time.Duration]time.Duration{
		0:                      time.Minute,
		500 * time.Millisecond: time.Minute,
		6 * time.Second:        2 * time.Minute,
		10 * time.Minute:       200 * time.Minute,
	} {
		if got := w.checkInterval(took); got != want {
			t.Errorf("after a check of %v the next is in %v, want %v", took, got, want)
		}
	}
}

// Running out of watches is logged once, however many folders and checks it
// takes, and so is having enough again.
func TestRunningOutOfWatchesIsLoggedOnce(t *testing.T) {
	l := newCatchUpLibrary(t)
	for i := range 30 {
		l.write(fmt.Sprintf("album %d/song.flac", i), fmt.Sprint(i))
	}
	var logged bytes.Buffer
	l.svc.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	w, limit := l.limited(nil)
	l.watchWith(w)
	ctx := context.Background()
	for range 5 {
		w.checkUnwatched(ctx)
		w.Refresh(ctx)
	}
	lines := func(want ...string) {
		t.Helper()
		got := strings.Split(strings.TrimSpace(logged.String()), "\n")
		logged.Reset()
		ok := len(got) == len(want)
		for i := range want {
			ok = ok && strings.Contains(got[i], want[i])
		}
		if !ok {
			t.Fatalf("logged %d lines, want %q:\n%s", len(got), want, strings.Join(got, "\n"))
		}
	}
	lines("folders=31 raise=fs.inotify.max_user_watches")
	limit.full.Store(false)
	w.checkUnwatched(ctx)
	w.checkUnwatched(ctx)
	lines("watched again")
	limit.full.Store(true)
	made := filepath.Dir(l.write("one more/song.flac", "one more"))
	w.handle(ctx, fsnotify.Event{Name: made, Op: fsnotify.Create})
	w.checkUnwatched(ctx)
	w.checkUnwatched(ctx)
	lines("folders=1 raise=fs.inotify.max_user_watches")
}

// The system can also be out of inotify instances. Then no folder is watched
// until there is one.
func TestFoldersAreCheckedWithoutAnInotifyInstance(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("album/known.flac", "known")
	l.rescan()
	var logged bytes.Buffer
	var logMu sync.Mutex
	l.svc.Logger = slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return logged.Write(p)
	}), nil))
	w, _ := l.limited(func(string) bool { return false })
	w.checkEvery = time.Millisecond
	var none atomic.Bool
	none.Store(true)
	w.open = func() (*fsnotify.Watcher, error) {
		if none.Load() {
			return nil, syscall.EMFILE
		}
		return fsnotify.NewWatcher()
	}
	l.run(w)
	l.write("album/new.flac", "new")
	l.follow("a new file", nil)
	none.Store(false)
	l.eventually("the folders are watched", func() bool { watched, unwatched := w.counts(); return watched == 2 && unwatched == 0 })
	l.write("album/newer.flac", "newer")
	l.follow("a newer file", nil)
	logMu.Lock()
	defer logMu.Unlock()
	if n := strings.Count(logged.String(), "fs.inotify.max_user_instances"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, logged.String())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A folder that is removed or renamed takes its watch along, also those of the
// folders in it. The next folder of that name needs its own.
func TestFolderOfAnOldNameIsWatched(t *testing.T) {
	for how, away := range map[string]func(path string) error{
		"removed": os.RemoveAll,
		"renamed": func(path string) error { return os.Rename(path, path+" (old)") },
		"moved out": func(path string) error {
			return os.Rename(path, filepath.Join(filepath.Dir(filepath.Dir(path)), "out"))
		},
	} {
		t.Run(how, func(t *testing.T) {
			l := newCatchUpLibrary(t)
			l.svc.MusicRoot = filepath.Join(l.root, "music")
			l.write("music/album/disc/song.flac", "song")
			l.svc.Roots = func(context.Context) []string { return []string{l.svc.MusicRoot} }
			l.rescan()
			w := NewWatcher(l.svc)
			w.debounce = 5 * time.Millisecond
			l.run(w)
			has := func(rel string) func() bool {
				return func() bool {
					var n int
					l.must(l.pool.QueryRow(context.Background(), `SELECT count(*) FROM tracks WHERE deleted_at IS NULL AND file_path = $1`, filepath.Join(l.root, rel)).Scan(&n))
					return n == 1
				}
			}
			l.must(away(filepath.Join(l.root, "music", "album")))
			l.write("music/album/disc/first.flac", "first")
			l.eventually("the new folder's first file is there", has("music/album/disc/first.flac"))
			l.write("music/album/disc/second.flac", "second")
			l.eventually("its second file is there", has("music/album/disc/second.flac"))
			if how == "renamed" {
				l.write("music/album (old)/disc/third.flac", "third")
				l.eventually("the renamed folder's new file is there", has("music/album (old)/disc/third.flac"))
			}
		})
	}
}

// Folders go by where they are now, also when only some have a watch and so
// only some of the events come.
func TestMovedFolderIsWatchedUnderItsNewName(t *testing.T) {
	for _, tt := range []struct {
		name      string
		unwatched []string // folders the limit is for
		move      func(in func(string) string) error
		folders   []string // to add files in afterwards
	}{
		{
			"out of an unwatched folder", []string{"from"},
			func(in func(string) string) error { return os.Rename(in("from/album"), in("to/album 2")) },
			[]string{"to/album 2", "to/album 2/disc"},
		},
		{
			"into an unwatched folder", []string{"to"},
			func(in func(string) string) error { return os.Rename(in("from/album"), in("to/album 2")) },
			[]string{"to/album 2", "to/album 2/disc"},
		},
		{
			"another in place of an unwatched one", []string{"", "from", "from/album"},
			func(in func(string) string) error {
				return errors.Join(os.Rename(in("from/album"), in("to/album 2")), os.Rename(in("other"), in("from/album")))
			},
			[]string{"to/album 2", "to/album 2/disc", "from/album", "from/album/disc"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newCatchUpLibrary(t)
			l.write("from/album/disc/song.flac", "song")
			l.write("to/song.flac", "another song")
			l.write("other/disc/song.flac", "a third song")
			l.rescan()
			in := func(rel string) string { return filepath.Join(l.root, rel) }
			w, _ := l.limited(func(dir string) bool {
				return slices.ContainsFunc(tt.unwatched, func(rel string) bool { return in(rel) == dir })
			})
			w.debounce = 300 * time.Millisecond
			l.run(w)
			l.must(tt.move(in))
			l.follow("moved", w.checkUnwatched)
			for _, folder := range tt.folders {
				l.write(folder+"/later.flac", folder)
			}
			l.follow("files added after the move", w.checkUnwatched)
		})
	}
}

// The same when the events that would tell of it are lost.
func TestCatchUpWatchesReplacedFolders(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("album/disc/song.flac", "song")
	l.write("other/disc/song.flac", "another song")
	l.rescan()
	w := l.watcher()
	in := func(rel string) string { return filepath.Join(l.root, rel) }
	l.must(os.Rename(in("album"), in("album 2")))
	l.must(os.Rename(in("other"), in("album")))
	l.must(os.Rename(in("album 2"), in("other")))
	w.catchUp(context.Background())
	missing := map[string]bool{}
	for _, folder := range []string{"album", "album/disc", "other", "other/disc"} {
		missing[l.write(folder+"/later.flac", folder)] = true
	}
	for timeout := time.After(10 * time.Second); len(missing) > 0; {
		select {
		case ev := <-w.fw.Events:
			if ev.Has(fsnotify.Create) {
				delete(missing, ev.Name)
			}
		case <-timeout:
			t.Fatalf("no events for %v", slices.Sorted(maps.Keys(missing)))
		}
	}
}

// fsnotify can hold its lock until an error is taken, which handling an event
// can be waiting for.
func TestErrorIsTakenWhileAnEventIsHandled(t *testing.T) {
	l := newCatchUpLibrary(t)
	var loads atomic.Int64
	l.svc.Roots = func(context.Context) []string { loads.Add(1); return nil }
	w := NewWatcher(l.svc)
	l.run(w)
	w.fwMu.Lock()
	l.must(os.Mkdir(filepath.Join(l.root, "new"), 0o755))
	time.Sleep(50 * time.Millisecond) // its event waits for fwMu now
	before := loads.Load()
	select {
	case w.fw.Errors <- fsnotify.ErrEventOverflow:
	case <-time.After(10 * time.Second):
		t.Error("the error is not taken")
	}
	w.fwMu.Unlock()
	l.eventually("the catch-up starts", func() bool { return loads.Load() > before })
}
