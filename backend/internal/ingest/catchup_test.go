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
	w := NewWatcher(l.svc)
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

// When the database can't say which files are known, a catch-up waits for it
// instead of reading everything.
func TestCatchUpWaitsForFingerprints(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("known.flac", "known")
	l.rescan()
	l.write("added.flac", "added")

	var tries atomic.Int32
	cfg := l.pool.Config()
	cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
		if tries.Add(1) <= 3 {
			return errors.New("database is down")
		}
		return nil
	}
	flaky, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(flaky.Close)
	w := l.watcher()
	l.svc.Library = library.NewStore(flaky)
	w.catchUpRetry = time.Millisecond
	w.catchUp(context.Background())
	if got, want := l.scheduled(w), []string{"added.flac"}; tries.Load() < 4 || !slices.Equal(got, want) {
		t.Fatalf("after %d tries reads %q, want %q", tries.Load(), got, want)
	}

	// Shutting down ends the wait.
	tries.Store(-1 << 30)
	flaky.Reset()
	w.catchUpRetry = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.catchUp(ctx) }()
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting after shutdown")
	}
}

// However many overflows arrive during a catch-up walk, one more walk follows
// it: with none what they dropped is missed, and with one each they pile up.
func TestCatchUpsDoNotStack(t *testing.T) {
	entered, leave := make(chan struct{}), make(chan struct{})
	w := NewWatcher(&Service{Roots: func(context.Context) []string {
		entered <- struct{}{}
		<-leave
		return []string{t.TempDir()}
	}})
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
