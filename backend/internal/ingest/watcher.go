package ingest

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/musicroots"
	"github.com/githubesson/lumen/internal/safego"
)

// Watcher debounces fsnotify events and feeds stable paths to the ingest
// service. Deletions are held back for a moment, in case the file was moved,
// and then forwarded to the library store for soft-delete.
//
// Call [Refresh] after the set of configured roots changes (e.g. an admin
// added or removed a root via the API) to add/remove watches without
// restarting the process.
type Watcher struct {
	svc      *Service
	debounce time.Duration
	sem      chan struct{} // caps concurrent ingests so a 1000-file burst can't starve the DB pool

	mu      sync.Mutex
	pending map[string]*time.Timer
	ingests map[*time.Timer]chan struct{} // closed once the scheduled ingest is over

	removals removals

	// refreshMu serializes Refresh against itself. The heavy part of a refresh
	// (a DB round-trip plus a recursive walk of every root) runs *outside*
	// fwMu, so this is what keeps two concurrent refreshes from interleaving
	// their reconciliations. It is held until the walks are done: the refresh
	// after a root is removed must come last, or a walk still under way would
	// watch the root again.
	refreshMu sync.Mutex

	fwMu     sync.Mutex
	fw       *fsnotify.Watcher // nil while there is none, for the reason in fwErr
	fwErr    error
	watchSet map[string]fileID // directories currently registered with fw
	roots    []string          // roots currently covered

	// unwatched holds the directories fsnotify refused, usually because the
	// system is out of inotify watches. See checkUnwatched.
	unwatched     map[string]*folderLook
	limitReported bool
	needsChecks   chan struct{} // signaled when unwatched gets an entry
	checkEvery    time.Duration
	settle        time.Duration // how long a file there must stay the same to be read

	opened chan *fsnotify.Watcher // hands a new fw to Run
	open   func() (*fsnotify.Watcher, error)
	add    func(*fsnotify.Watcher, string) error

	// primed flips to true after the initial Refresh. Subsequent Refresh calls
	// treat newly-added directories as "just appeared" and absorb their
	// contents (register subdirs + schedule existing files for ingest). The
	// initial pass skips absorption because existing contents are handled by
	// the explicit Rescan endpoint.
	primed atomic.Bool

	// One catch-up walk runs at a time, with at most one more waiting to start.
	catchUpMu      sync.Mutex
	catchUpWaiting atomic.Bool
	catchUpRetry   time.Duration
}

// ingestConcurrency bounds how many ingests run at once. Matches pgxpool's
// typical max-conns ceiling with headroom — a same-filesystem `mv` of
// thousands of files no longer fans out 1k goroutines fighting for a
// connection.
const ingestConcurrency = 6

func NewWatcher(svc *Service) *Watcher {
	return &Watcher{
		svc:          svc,
		debounce:     2 * time.Second,
		sem:          make(chan struct{}, ingestConcurrency),
		pending:      map[string]*time.Timer{},
		watchSet:     map[string]fileID{},
		unwatched:    map[string]*folderLook{},
		needsChecks:  make(chan struct{}, 1),
		checkEvery:   time.Minute,
		settle:       30 * time.Second,
		catchUpRetry: 30 * time.Second,
		opened:       make(chan *fsnotify.Watcher, 1),
		open:         fsnotify.NewWatcher,
		add:          (*fsnotify.Watcher).Add,
	}
}

// Run blocks until ctx is cancelled. It watches every configured root
// recursively and re-evaluates the set when [Refresh] is called.
func (w *Watcher) Run(ctx context.Context) {
	w.openWatcher(ctx)
	defer func() {
		w.fwMu.Lock()
		defer w.fwMu.Unlock()
		if w.fw != nil {
			w.fw.Close()
		}
	}()
	defer w.stopPending()

	w.Refresh(ctx)
	w.primed.Store(true)
	go w.runChecks(ctx)

	var events <-chan fsnotify.Event
	for {
		select {
		case <-ctx.Done():
			return
		case fw := <-w.opened:
			events = fw.Events
			go w.watchErrors(ctx, fw.Errors)
		case ev, ok := <-events:
			if !ok {
				return
			}
			w.handle(ctx, ev)
		case <-w.removals.due():
			w.dropRemovals(ctx)
		}
	}
}

// openWatcher creates the fsnotify watcher if there is none yet, which fails
// while the system is out of inotify instances.
func (w *Watcher) openWatcher(ctx context.Context) {
	w.fwMu.Lock()
	defer w.fwMu.Unlock()
	if w.fw != nil || ctx.Err() != nil {
		return
	}
	if w.fw, w.fwErr = w.open(); w.fwErr != nil {
		w.fw = nil
		return
	}
	w.opened <- w.fw
}

// watchErrors runs next to the handling of events: fsnotify can hold its lock
// until an error is received, while handling an event waits for that lock.
func (w *Watcher) watchErrors(ctx context.Context, errs <-chan error) {
	for err := range errs {
		// inotify buffer overflows and the like surface here. We have no
		// way to learn which specific events were dropped, so trigger a
		// best-effort catch-up walk that re-registers watches and
		// schedules the supported files that are new or have changed.
		w.svc.Logger.Warn("fsnotify error — running catch-up walk", "err", err)
		safego.Go("ingest catch-up walk", func() { w.catchUp(ctx) })
	}
}

// Refresh re-reads the configured roots and adds or removes watches so the
// watcher stays in sync. After the initial pass, any directory newly added to
// the watch set is absorbed — its subdirectories are registered and its new or
// changed supported files are scheduled for ingest. Safe to call from any
// goroutine.
func (w *Watcher) Refresh(ctx context.Context) {
	if err := w.refresh(ctx, false); err != nil {
		safego.Go("ingest catch-up walk", func() { w.catchUp(ctx) })
	}
}

// refresh does the work of Refresh. With all, it absorbs every root rather
// than just the new directories. When it can't tell which files are known it
// schedules none and returns the error: reading them all could mean the whole
// library.
func (w *Watcher) refresh(ctx context.Context, all bool) error {
	w.refreshMu.Lock()
	defer w.refreshMu.Unlock()

	w.fwMu.Lock()
	ready := w.fw != nil || w.fwErr != nil
	w.fwMu.Unlock()
	if !ready {
		return nil
	}
	defer w.reportLimit()

	// The DB query and the recursive walk of every root run without fwMu held.
	// Holding it across both blocked all fsnotify-driven directory absorption
	// (absorbDir contends on the same mutex) for the whole walk, so files
	// created during that window were only picked up on the next catch-up.
	newRoots := w.svc.AllRoots(ctx)

	// Record which directories are explicit roots. Their parents may be
	// unreadable or skip them as hidden.
	want := map[string]bool{}
	for _, root := range newRoots {
		if root == "" {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			if !d.IsDir() {
				return nil
			}
			if p != root && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			want[p] = p == root || want[p]
			return nil
		})
	}

	w.fwMu.Lock()
	absorb := w.unwatchMissing(want, newRoots)
	failed := map[string]error{}
	for p := range want {
		if w.isTracked(p) {
			delete(want, p)
			continue
		}
		if err := w.watch(p); err != nil {
			failed[p] = err
		}
	}
	w.roots = newRoots
	w.fwMu.Unlock()

	// Only absorb newly-added dirs after the initial prime. A root added via
	// the admin UI (and therefore containing pre-existing files) is absorbed
	// here; startup is not, because rescan/user action handles the initial
	// population.
	if !w.primed.Load() {
		for p, err := range failed {
			w.remember(p, err, func(string, fileLook) bool { return true })
		}
		return nil
	}
	if all {
		absorb = newRoots
	} else {
		// Only new directories remain in want. Walking a new parent will
		// already pick up every child discovered under it.
		for dir, root := range want {
			if _, covered := want[filepath.Dir(dir)]; root || !covered {
				absorb = append(absorb, dir)
			}
		}
	}
	if len(absorb) == 0 {
		return nil
	}
	var known map[string]library.IngestFingerprint
	if w.svc.Library != nil {
		var err error
		if known, err = w.svc.Library.IngestFingerprints(ctx, newRoots); err != nil {
			return err
		}
	}
	for _, dir := range absorb {
		if isNonSymlinkDir(dir) {
			w.absorbDir(ctx, dir, known)
		}
	}
	return nil
}

// A Create event can register a directory after the unlocked walk has
// already listed its parent. Recheck only the paths absent from that walk
// before dropping a watch or polling fallback. Call with fwMu held.
func (w *Watcher) unwatchMissing(want map[string]bool, roots []string) []string {
	return w.unwatch(func(dir string) bool {
		if _, seen := want[dir]; seen {
			return false
		}
		for _, root := range roots {
			if root != "" && musicroots.Reaches(root, dir, true) && isNonSymlinkDir(dir) {
				return false
			}
		}
		return true
	})
}

func (w *Watcher) handle(ctx context.Context, ev fsnotify.Event) {
	switch {
	case ev.Has(fsnotify.Create):
		info, err := os.Lstat(ev.Name)
		if err == nil && info.IsDir() {
			// Hidden directories are never library content: MUSIC_ROOT/.users
			// holds personal uploads, and created while running (the first
			// personal upload) absorbing it re-ingested them all as global.
			if strings.HasPrefix(filepath.Base(ev.Name), ".") {
				return
			}
			// A new directory appeared. Registering just this one dir is not
			// enough — on Linux, moving a populated directory into a watched
			// root fires a single IN_MOVED_TO at the directory, with no
			// per-file events for the contents that came with it. Walk and
			// absorb so nothing is missed.
			w.absorbDir(ctx, ev.Name, nil)
			return
		}
		w.schedule(ctx, ev.Name)
	case ev.Has(fsnotify.Write):
		w.schedule(ctx, ev.Name)
	case ev.Has(fsnotify.Remove), ev.Has(fsnotify.Rename):
		w.forget(ctx, ev.Name)
		if w.svc.Library != nil {
			w.holdRemoval(ev.Name)
		}
	}
}

func deletedTreePrefix(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p) + string(os.PathSeparator)
}

// fileID tells a directory from another one that got its name. It is zero
// where the system has none.
type fileID struct{ dev, ino uint64 }

func currentID(path string) fileID {
	info, err := os.Lstat(path)
	if err != nil {
		return fileID{}
	}
	return fileIDOf(info)
}

// watch registers dir with fsnotify. Call it with fwMu held.
func (w *Watcher) watch(dir string) error {
	if w.fw == nil {
		return w.fwErr
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	id := fileIDOf(info)
	drop := func() {
		for _, p := range w.unwatch(func(p string) bool { return p == dir }) {
			_ = w.add(w.fw, p)
		}
	}
	if was, have := w.watchSet[dir]; have && was != id {
		drop() // that watch went along with the one it was for
	}
	if err := w.add(w.fw, dir); err != nil {
		if _, have := w.watchSet[dir]; have {
			drop()
		}
		return err
	}
	w.watchSet[dir] = id
	return nil
}

// unwatch drops the directories gone selects. It returns those that need their
// watch added again: fsnotify keeps a directory that was renamed under its old
// path, also when it is added under the new one, until the old path is removed.
// Call it with fwMu held.
func (w *Watcher) unwatch(gone func(dir string) bool) (again []string) {
	dropped := map[fileID]bool{}
	for p, id := range w.watchSet {
		if gone(p) {
			_ = w.fw.Remove(p)
			delete(w.watchSet, p)
			dropped[id] = id != fileID{}
		}
	}
	for p, id := range w.watchSet {
		if dropped[id] {
			again = append(again, p)
		}
	}
	for p := range w.unwatched {
		if gone(p) {
			delete(w.unwatched, p)
		}
	}
	return again
}

// forget drops a directory that was removed or renamed, and all in it, so one
// that gets its name later counts as new.
func (w *Watcher) forget(ctx context.Context, path string) {
	w.fwMu.Lock()
	if IsSupported(path) && !w.isTracked(path) {
		w.fwMu.Unlock()
		return // a file
	}
	prefix := deletedTreePrefix(path)
	again := w.unwatch(func(p string) bool { return p == path || strings.HasPrefix(p, prefix) })
	w.fwMu.Unlock()
	for _, dir := range again {
		if isNonSymlinkDir(dir) {
			w.absorbDir(ctx, dir, nil)
		}
	}
}

// isTracked reports whether dir is watched or checked. Call it with fwMu held.
func (w *Watcher) isTracked(dir string) bool {
	_, watched := w.watchSet[dir]
	_, held := w.unwatched[dir]
	return watched || held
}

// absorbDir walks `root`, registering watches for every subdirectory and
// scheduling every supported file for ingest, except those still as known
// describes them. Used when a new directory appears inside a watched tree
// (Create event), when a new music root is wired up via Refresh, and to catch
// up — in each case the event stream alone can't be trusted to reveal
// already-present contents.
func (w *Watcher) absorbDir(ctx context.Context, root string, known map[string]library.IngestFingerprint) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if p != root && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			// Also when it is registered already: it may be another folder
			// than the one that had this name, whose watch went with it.
			w.fwMu.Lock()
			var err error
			if _, held := w.unwatched[p]; !held {
				err = w.watch(p)
			}
			w.fwMu.Unlock()
			if err != nil {
				w.remember(p, err, isKnown(known))
			}
			return nil
		}
		if w.isUnwatched(filepath.Dir(p)) {
			return nil // left to the folder's checks
		}
		if abs, err := filepath.Abs(p); err == nil {
			if fingerprint, ok := known[abs]; ok && matchesFingerprint(d, fingerprint) {
				return nil
			}
		}
		w.schedule(ctx, p)
		return nil
	})
}

// catchUp re-runs the refresh (to pick up any dirs that appeared while the
// event channel was saturated) and schedules the files under every live root
// that a rescan would read: new, changed or not ingested cleanly. The goal is
// to recover from fsnotify drops without losing anything, so it keeps trying
// until the database can say which files are known.
func (w *Watcher) catchUp(ctx context.Context) {
	// A walk that hasn't started yet will see what this overflow dropped. One
	// that has may be past it, or hold fingerprints from before it.
	if !w.catchUpWaiting.CompareAndSwap(false, true) {
		return
	}
	w.catchUpMu.Lock()
	defer w.catchUpMu.Unlock()
	w.catchUpWaiting.Store(false)

	for {
		err := w.refresh(ctx, true)
		if err == nil || ctx.Err() != nil {
			return
		}
		w.svc.Logger.Warn("loading ingest fingerprints failed, catch-up walk will retry", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(w.catchUpRetry):
		}
	}
}

// inLiveRoot reports whether a walk of the configured roots gets to path.
func (w *Watcher) inLiveRoot(ctx context.Context, path string) bool {
	for _, root := range w.svc.AllRoots(ctx) {
		if musicroots.Reaches(root, filepath.Dir(path), true) {
			return true
		}
	}
	return false
}

func (w *Watcher) schedule(ctx context.Context, path string) {
	if !isSupportedRegularFile(path) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if t, ok := w.pending[path]; ok {
		t.Stop()
		w.settled(t)
	}
	var timer *time.Timer
	timer = time.AfterFunc(w.debounce, func() {
		// The timer runs this on a goroutine of its own, outside any
		// recover, so a panic while ingesting the file ended the process.
		defer safego.Recover("watched file ingest")
		defer func() {
			w.mu.Lock()
			w.settled(timer)
			w.mu.Unlock()
		}()
		w.mu.Lock()
		// Identity check, not a bare delete: when the previous timer had already
		// fired and its callback was blocked on w.mu, Stop() returned false and
		// the stale callback would delete the *new* timer's entry — so both ran
		// and the file ingested twice.
		if w.pending[path] != timer {
			w.mu.Unlock()
			return
		}
		delete(w.pending, path)
		w.mu.Unlock()
		select {
		case w.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-w.sem }()
		// Its root may have been removed since: ingesting the file now would
		// bring back a track the removal purged.
		if !isSupportedRegularFile(path) || !w.inLiveRoot(ctx, path) {
			return
		}
		if out := w.svc.IngestFile(ctx, path); out.TrackID != uuid.Nil {
			w.removals.add(path, true)
		}
	})
	w.pending[path] = timer
	if w.ingests == nil {
		w.ingests = map[*time.Timer]chan struct{}{}
	}
	w.ingests[timer] = make(chan struct{})
}

// stopPending cancels every debounced ingest still waiting to fire. Called on
// Run's way out so a shutdown doesn't leave timers running against a cancelled
// context.
func (w *Watcher) stopPending() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for path, t := range w.pending {
		t.Stop()
		delete(w.pending, path)
	}
}

func isNonSymlinkDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func isSupportedRegularFile(path string) bool {
	if !IsSupported(path) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}
