package ingest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
)

// catchUpLibrary is a scanned folder of tagged files, each its own recording.
type catchUpLibrary struct {
	t    *testing.T
	pool *pgxpool.Pool
	svc  *Service
	root string
	flac []byte

	overwritten string // a file that was, see difference
}

func newCatchUpLibrary(t *testing.T) *catchUpLibrary {
	t.Helper()
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	sfx := uuid.NewString()
	flac, err := os.ReadFile(writeVorbisFLAC(t, "TITLE=Song", "ARTIST=Catch-up "+sfx, "ALBUM=Catch-up "+sfx))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM tracks WHERE starts_with(file_path, $1) AND $2 <> ''`,
			`DELETE FROM ingest_errors WHERE starts_with(file_path, $1) AND $2 <> ''`,
			`DELETE FROM albums WHERE title = $2 AND $1 <> ''`,
			`DELETE FROM artists WHERE name = $2 AND $1 <> ''`,
		} {
			if _, err := pool.Exec(context.Background(), q, root, "Catch-up "+sfx); err != nil {
				t.Error(err)
			}
		}
	})
	return &catchUpLibrary{t: t, pool: pool, root: root, flac: append(flac, sfx...), svc: &Service{
		DB: pool, Library: library.NewStore(pool), Storage: storage.NewLocal(root), MusicRoot: root,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}}
}

// write writes a file whose recording is named by audio.
func (l *catchUpLibrary) write(rel, audio string) string {
	l.t.Helper()
	path := filepath.Join(l.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, append(slices.Clone(l.flac), audio...), 0o644); err != nil {
		l.t.Fatal(err)
	}
	return path
}

func (l *catchUpLibrary) exec(sql string, args ...any) {
	l.t.Helper()
	if _, err := l.pool.Exec(context.Background(), sql, args...); err != nil {
		l.t.Fatal(err)
	}
}

func (l *catchUpLibrary) rescan() *RescanProgress {
	l.t.Helper()
	p := &RescanProgress{}
	if err := l.svc.Rescan(context.Background(), p); err != nil {
		l.t.Fatal(err)
	}
	return p
}

// watcher returns one that is watching, with the ingests it schedules held
// back so a test can list them.
func (l *catchUpLibrary) watcher() *Watcher {
	l.t.Helper()
	return l.watchWith(NewWatcher(l.svc))
}

func (l *catchUpLibrary) watchWith(w *Watcher) *Watcher {
	l.t.Helper()
	w.debounce = time.Hour
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { w.stopPending(); fw.Close() })
	w.fw = fw
	w.Refresh(context.Background())
	w.primed.Store(true)
	return w
}

// scheduled lists the files w is about to read, and forgets them.
func (l *catchUpLibrary) scheduled(w *Watcher) []string {
	l.t.Helper()
	w.mu.Lock()
	paths := slices.Sorted(maps.Keys(w.pending))
	w.mu.Unlock()
	w.stopPending()
	for i, path := range paths {
		rel, err := filepath.Rel(l.root, path)
		if err != nil {
			l.t.Fatal(err)
		}
		paths[i] = rel
	}
	return paths
}

// After an overflow the watcher reads the files a rescan would read, not the
// whole library again.
func TestCatchUpReadsWhatARescanWould(t *testing.T) {
	l := newCatchUpLibrary(t)
	ctx := context.Background()
	names := []string{"same 1", "same 2", "retagged", "replaced, same size", "replaced, same time", "renamed", "failed", "personal", "deleted"}
	paths := map[string]string{}
	for _, name := range names {
		paths[name] = l.write("album/"+name+".flac", name)
	}
	if p := l.rescan(); p.Inserted.Load() != int64(len(names)) {
		t.Fatalf("first scan added %d of %d files", p.Inserted.Load(), len(names))
	}
	w := l.watcher()

	w.catchUp(ctx)
	if got := l.scheduled(w); len(got) != 0 {
		t.Fatalf("read again with nothing changed: %q", got)
	}

	info, err := os.Stat(paths["same 1"])
	if err != nil {
		t.Fatal(err)
	}
	later, before := info.ModTime().Add(time.Minute), info.ModTime()
	l.write("album/retagged.flac", "retagged") // same bytes, new time
	if err := os.Chtimes(paths["retagged"], later, later); err != nil {
		t.Fatal(err)
	}
	l.write("album/replaced, same size.flac", "REPLACED, SAME SIZE")
	if err := os.Chtimes(paths["replaced, same size"], later, later); err != nil {
		t.Fatal(err)
	}
	l.write("album/replaced, same time.flac", "another recording, longer")
	l.exec(`UPDATE tracks SET ingested_mtime_ns = $2 WHERE file_path = $1`, paths["replaced, same time"], before.UnixNano())
	if err := os.Chtimes(paths["replaced, same time"], before, before); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(paths["renamed"], filepath.Join(l.root, "album", "new name.flac")); err != nil {
		t.Fatal(err)
	}
	if err := l.svc.Library.RecordIngestError(ctx, paths["failed"], "try again"); err != nil {
		t.Fatal(err)
	}
	user := uuid.New()
	l.exec(`INSERT INTO users(id, username, password_hash, role) VALUES($1,$2,'test','user')`, user, "catch-up-"+user.String())
	t.Cleanup(func() { l.exec(`DELETE FROM users WHERE id = $1`, user) })
	l.exec(`UPDATE tracks SET owner_id = $2 WHERE file_path = $1`, paths["personal"], user)
	// The Remove event was handled; the one for the file coming back was lost.
	if err := l.svc.Library.SoftDeleteByPath(ctx, paths["deleted"]); err != nil {
		t.Fatal(err)
	}
	l.write("album/added.flac", "added")
	l.write("new album/disc 1/added.flac", "added in a new folder")
	l.write(".users/someone/upload.flac", "upload") // never shared content

	w.catchUp(ctx)
	got := l.scheduled(w)
	want := []string{
		"album/added.flac", "album/deleted.flac", "album/failed.flac", "album/new name.flac", "album/personal.flac",
		"album/replaced, same size.flac", "album/replaced, same time.flac", "album/retagged.flac",
		"new album/disc 1/added.flac",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("catch-up reads\n%q, want\n%q", got, want)
	}
	if _, watched := w.watchSet[filepath.Join(l.root, "new album", "disc 1")]; !watched {
		t.Fatal("the new folder is not watched")
	}
	if p := l.rescan(); p.Processed.Load()-p.Unchanged.Load() != int64(len(want)) {
		t.Fatalf("a rescan reads %d files, the catch-up %d", p.Processed.Load()-p.Unchanged.Load(), len(want))
	}
}

func TestRefreshWalksNewSubtreesOnce(t *testing.T) {
	l := newCatchUpLibrary(t)
	w := l.watcher()
	l.write("album/disc/song.flac", "song")
	l.write("album/.extra/other.flac", "other")
	album := filepath.Join(l.root, "album")
	hidden := filepath.Join(album, ".extra")
	l.svc.Roots = func(context.Context) []string { return []string{l.root, hidden} }

	add := w.add
	visits := map[string]int{}
	w.add = func(fw *fsnotify.Watcher, dir string) error {
		visits[dir]++
		return add(fw, dir)
	}
	w.Refresh(t.Context())
	if visits[filepath.Join(album, "disc")] > visits[album] {
		t.Errorf("a child was visited again after walking its parent: %v", visits)
	}
	if got, want := l.scheduled(w), []string{filepath.Join("album", ".extra", "other.flac"), filepath.Join("album", "disc", "song.flac")}; !slices.Equal(got, want) {
		t.Fatalf("scheduled %q, want %q", got, want)
	}
}

// A folder that is watched again, such as a paused root an admin turns back
// on, only has its new and changed files read.
func TestRewatchedFolderSkipsKnownFiles(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("known 1.flac", "known 1")
	changed := l.write("changed.flac", "changed")
	l.rescan()
	w := l.watcher()

	elsewhere := t.TempDir()
	l.svc.Roots = func(context.Context) []string { return []string{elsewhere} }
	w.Refresh(context.Background())
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(changed, later, later); err != nil {
		t.Fatal(err)
	}
	l.write("added.flac", "added")
	l.svc.Roots = nil
	w.Refresh(context.Background())
	if got, want := l.scheduled(w), []string{"added.flac", "changed.flac"}; !slices.Equal(got, want) {
		t.Fatalf("reads %q, want %q", got, want)
	}
}

// outage makes the library's fingerprint queries fail while down is set, or
// wait until hold is closed, and counts the attempts.
type outage struct {
	down  atomic.Bool
	hold  chan struct{}
	tries atomic.Int32
}

func (l *catchUpLibrary) outage(w *Watcher) *outage {
	l.t.Helper()
	o := &outage{}
	o.down.Store(true)
	cfg := l.pool.Config()
	cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
		o.tries.Add(1)
		if o.down.Load() {
			return errors.New("database is down")
		}
		if o.hold != nil {
			<-o.hold
		}
		return nil
	}
	flaky, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(flaky.Close)
	l.svc.Library = library.NewStore(flaky)
	w.catchUpRetry = time.Millisecond
	return o
}

func (l *catchUpLibrary) eventually(what string, ok func() bool) {
	l.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			l.t.Fatal("timed out waiting until " + what)
		}
	}
}

// When the database can't say which files are known, a catch-up waits for it
// instead of reading everything, also in a folder that wasn't watched before.
func TestCatchUpWaitsForFingerprints(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("known.flac", "known")
	l.write("back/known too.flac", "known too")
	l.rescan()
	back, away := filepath.Join(l.root, "back"), filepath.Join(t.TempDir(), "away")
	if err := os.Rename(back, away); err != nil {
		t.Fatal(err)
	}
	w := l.watcher()
	if err := os.Rename(away, back); err != nil {
		t.Fatal(err)
	}
	l.write("added.flac", "added")
	l.write("back/added.flac", "added too")

	o := l.outage(w)
	done := make(chan struct{})
	go func() { defer close(done); w.catchUp(context.Background()) }()
	l.eventually("it has retried", func() bool { return o.tries.Load() > 3 })
	o.down.Store(false)
	<-done
	if got, want := l.scheduled(w), []string{"added.flac", "back/added.flac"}; !slices.Equal(got, want) {
		t.Fatalf("reads %q, want %q", got, want)
	}

	// Shutting down ends the wait.
	o = l.outage(w)
	w.catchUpRetry = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() { defer close(done); w.catchUp(ctx) }()
	l.eventually("it has tried", func() bool { return o.tries.Load() > 0 })
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting after shutdown")
	}
}

// The same goes for a folder added while the database is down.
func TestRefreshWaitsForFingerprints(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("known.flac", "known")
	l.rescan()
	l.write("added.flac", "added")
	elsewhere := t.TempDir()
	l.svc.Roots = func(context.Context) []string { return []string{elsewhere} }
	w := l.watcher()
	l.svc.Roots = nil

	o := l.outage(w)
	w.Refresh(context.Background())
	l.eventually("it has retried", func() bool { return o.tries.Load() > 3 })
	o.down.Store(false)
	l.eventually("the new file is scheduled", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.pending) > 0 })
	w.catchUpMu.Lock() // the walk is done
	w.catchUpMu.Unlock()
	if got, want := l.scheduled(w), []string{"added.flac"}; !slices.Equal(got, want) {
		t.Fatalf("reads %q, want %q", got, want)
	}
}

// A music folder removed while a catch-up waits for the database, or while a
// file in it waits to be ingested, stays removed.
func TestCatchUpLeavesOutRemovedRoot(t *testing.T) {
	l := newCatchUpLibrary(t)
	ctx := context.Background()
	kept, removed := filepath.Join(l.root, "kept"), filepath.Join(l.root, "removed")
	for _, dir := range []string{kept, removed} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var gone atomic.Bool
	l.svc.Roots = func(context.Context) []string {
		if gone.Load() {
			return []string{kept}
		}
		return []string{kept, removed}
	}
	w := l.watcher()
	l.write("kept/song.flac", "kept")
	purged := l.write("removed/song.flac", "removed")

	o := l.outage(w)
	done := make(chan struct{})
	go func() { defer close(done); w.catchUp(ctx) }()
	l.eventually("it has retried", func() bool { return o.tries.Load() > 1 })
	gone.Store(true)
	w.Refresh(ctx)
	o.down.Store(false)
	<-done
	if got, want := l.scheduled(w), []string{"kept/song.flac"}; !slices.Equal(got, want) {
		t.Fatalf("reads %q, want %q", got, want)
	}
	if _, watched := w.watchSet[removed]; watched {
		t.Fatal("the removed folder is watched again")
	}

	// The folder goes while the walk that includes it is under way.
	gone.Store(false)
	w.Refresh(ctx)
	o = l.outage(w)
	o.down.Store(false)
	o.hold = make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { w.catchUp(ctx) })
	l.eventually("the walk has its folders", func() bool { return o.tries.Load() > 0 })
	gone.Store(true)
	wg.Go(func() { w.Refresh(ctx) })
	time.Sleep(50 * time.Millisecond)
	close(o.hold)
	wg.Wait()
	if _, watched := w.watchSet[removed]; watched {
		t.Fatal("the walk put the removed folder back")
	}
	w.stopPending()

	// Both files are past their delay and waiting for a turn when one's
	// folder goes.
	gone.Store(false)
	w.debounce = time.Millisecond
	w.sem = make(chan struct{}, 1)
	w.sem <- struct{}{}
	for _, path := range []string{purged, filepath.Join(kept, "song.flac")} {
		w.schedule(ctx, path)
		l.eventually("its delay is over", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.pending) == 0 })
		time.Sleep(10 * time.Millisecond) // turns are taken in the order asked for
	}
	gone.Store(true)
	<-w.sem
	var paths []string
	l.eventually("the other file is ingested", func() bool {
		rows, err := l.pool.Query(ctx, `SELECT file_path FROM tracks WHERE starts_with(file_path, $1)`, l.root)
		if err != nil {
			t.Fatal(err)
		}
		if paths, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			t.Fatal(err)
		}
		return slices.Contains(paths, filepath.Join(kept, "song.flac"))
	})
	if len(paths) != 1 {
		t.Fatalf("the removed folder's file came back: %q", paths)
	}
	w.sem <- struct{}{} // both are finished
}

// Without a working directory the files under an absolute root are still
// known, so the watcher doesn't wait for something that won't come back.
func TestFingerprintsWithoutWorkingDirectory(t *testing.T) {
	l := newCatchUpLibrary(t)
	known := l.write("known.flac", "known")
	l.rescan()
	w := l.watcher()
	l.write("added.flac", "added")
	cwd, err := os.MkdirTemp("", "cwd")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	if err := os.Remove(cwd); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Getwd(); err == nil {
		t.Skip("a removed working directory still has a path here")
	}
	got, err := l.svc.Library.IngestFingerprints(context.Background(), []string{"music", l.root})
	if _, ok := got[known]; err != nil || len(got) != 1 || !ok {
		t.Fatalf("fingerprints = %v, %v; want only %s", got, err, known)
	}
	w.catchUp(context.Background())
	if got, want := l.scheduled(w), []string{"added.flac"}; !slices.Equal(got, want) {
		t.Fatalf("reads %q, want %q", got, want)
	}
}

// However many overflows arrive during a catch-up walk, one more walk follows
// it: with none what they dropped is missed, and with one each they pile up.
func TestCatchUpsDoNotStack(t *testing.T) {
	entered, leave := make(chan struct{}), make(chan struct{})
	w := NewWatcher(&Service{Roots: func(context.Context) []string {
		entered <- struct{}{}
		<-leave
		return nil
	}})
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()
	w.fw = fw
	w.primed.Store(true)
	ctx := context.Background()
	var wg sync.WaitGroup
	wg.Go(func() { w.catchUp(ctx) })
	<-entered

	wg.Go(func() { w.catchUp(ctx) })
	for !w.catchUpWaiting.Load() {
		time.Sleep(time.Millisecond)
	}
	for range 20 {
		w.catchUp(ctx) // returns at once: the waiting walk covers it
	}
	select {
	case <-entered:
		t.Fatal("two walks at once")
	case <-time.After(50 * time.Millisecond):
	}

	leave <- struct{}{}
	<-entered
	// This overflow came after the second walk started, so it gets a third.
	wg.Go(func() { w.catchUp(ctx) })
	leave <- struct{}{}
	<-entered
	leave <- struct{}{}
	wg.Wait()
	if w.catchUpWaiting.Load() {
		t.Fatal("a walk is still waiting")
	}
}
