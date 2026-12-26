package ingest

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/safego"
)

// folderLook is what a directory without a watch held when last looked at.
type folderLook struct {
	id    fileID
	files map[string]fileLook // nil if it couldn't be listed
	dirs  map[string]struct{}
	limit bool // it has no watch because there are none left
}

type fileLook struct {
	size, mtime int64
	since       time.Time // when it was first seen like this
	// done files are ingested, or were there before. The library can't say so
	// for all: it has no fingerprint for a duplicate or a broken file.
	done bool
}

// looksLike says the same of two files as a rescan would.
func (f fileLook) looksLike(other fileLook) bool {
	return f.size == other.size && f.mtime == other.mtime
}

func lookAt(dir string) (*folderLook, error) {
	if !isNonSymlinkDir(dir) {
		return nil, fs.ErrNotExist
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	look := &folderLook{files: map[string]fileLook{}, dirs: map[string]struct{}{}}
	now := time.Now()
	info, err := f.Stat() // of the open directory, so it is the one listed
	if err != nil {
		return nil, err
	}
	look.id = fileIDOf(info)
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		switch name := e.Name(); {
		case e.IsDir():
			if !strings.HasPrefix(name, ".") {
				look.dirs[name] = struct{}{}
			}
		case e.Type().IsRegular() && IsSupported(name):
			info, err := e.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			look.files[name] = fileLook{size: info.Size(), mtime: info.ModTime().UnixNano(), since: now}
		}
	}
	return look, nil
}

func (l *folderLook) empty() bool { return len(l.files)+len(l.dirs) == 0 }

// has reports whether all that old held is still there.
func (l *folderLook) has(old *folderLook) bool {
	for name := range old.files {
		if _, ok := l.files[name]; !ok {
			return false
		}
	}
	for name := range old.dirs {
		if _, ok := l.dirs[name]; !ok {
			return false
		}
	}
	return true
}

// isKnown matches the files that are still as the library has them.
func isKnown(known map[string]library.IngestFingerprint) func(string, fileLook) bool {
	return func(path string, f fileLook) bool {
		abs, err := filepath.Abs(path)
		if err != nil {
			return false
		}
		fingerprint, ok := known[abs]
		return ok && f.size == fingerprint.Size && f.mtime == fingerprint.MTimeNS
	}
}

// remember has dir checked now and then, as it can't be watched. The files in
// it that aren't done are read once a check finds them unchanged: they may
// still be being copied, and nothing will tell when that is over.
func (w *Watcher) remember(dir string, reason error, done func(path string, f fileLook) bool) {
	if errors.Is(reason, fs.ErrNotExist) {
		return
	}
	look, err := lookAt(dir)
	if err != nil {
		look = &folderLook{}
	}
	for name, f := range look.files {
		f.done = done(filepath.Join(dir, name), f)
		look.files[name] = f
	}

	w.fwMu.Lock()
	defer w.fwMu.Unlock()
	// Its removal may have been handled in the meantime.
	if w.isTracked(dir) || !isNonSymlinkDir(dir) {
		return
	}
	if look.limit = w.outOfWatches(reason); !look.limit {
		w.svc.Logger.Warn("fsnotify add failed", "path", dir, "err", reason)
	}
	w.unwatched[dir] = look
	select {
	case w.needsChecks <- struct{}{}:
	default:
	}
}

// outOfWatches reports whether err, from watch, is about the system's limits
// and not the directory. Call it with fwMu held.
func (w *Watcher) outOfWatches(err error) bool {
	return w.fw == nil || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EMFILE)
}

func (w *Watcher) isUnwatched(dir string) bool {
	w.fwMu.Lock()
	defer w.fwMu.Unlock()
	_, held := w.unwatched[dir]
	return held
}

// reportLimit logs when the watches ran out and when there are enough again.
func (w *Watcher) reportLimit() {
	w.fwMu.Lock()
	defer w.fwMu.Unlock()
	folders := 0
	for _, look := range w.unwatched {
		if look.limit {
			folders++
		}
	}
	if w.limitReported == (folders > 0) {
		return
	}
	w.limitReported = folders > 0
	if folders == 0 {
		w.svc.Logger.Info("every music folder can be watched again")
		return
	}
	setting, err := "fs.inotify.max_user_watches", error(syscall.ENOSPC)
	if w.fw == nil {
		setting, err = "fs.inotify.max_user_instances", w.fwErr
	}
	w.svc.Logger.Warn("not enough inotify watches for every music folder, checking the rest for changes now and then",
		"folders", folders, "raise", setting, "err", err)
}

// runChecks checks the unwatched directories for as long as there are any.
func (w *Watcher) runChecks(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.needsChecks:
		}
		var took time.Duration
		for {
			w.fwMu.Lock()
			left := len(w.unwatched)
			w.fwMu.Unlock()
			if left == 0 {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(w.checkInterval(took)):
			}
			safego.Run("unwatched folder check", func() { took = w.checkUnwatched(ctx) })
		}
	}
}

// checkInterval keeps the checks of a large library or a slow disk from
// taking more than a twentieth of the time.
func (w *Watcher) checkInterval(took time.Duration) time.Duration {
	return max(w.checkEvery, 20*took)
}

type fingerprintsFunc func() (map[string]library.IngestFingerprint, error)

// checkUnwatched looks for changes in the directories that have no watch, does
// what their events would have done, and watches those it now can. It returns
// how long that took.
func (w *Watcher) checkUnwatched(ctx context.Context) time.Duration {
	w.refreshMu.Lock()
	defer w.refreshMu.Unlock()
	start := time.Now()
	defer w.reportLimit()

	w.openWatcher(ctx)
	w.fwMu.Lock()
	dirs := slices.Sorted(maps.Keys(w.unwatched))
	roots := w.roots
	w.fwMu.Unlock()

	fingerprints := sync.OnceValues(func() (map[string]library.IngestFingerprint, error) {
		if w.svc.Library == nil {
			return nil, nil
		}
		known, err := w.svc.Library.IngestFingerprints(ctx, roots)
		if err != nil {
			w.svc.Logger.Warn("loading ingest fingerprints failed, the next check will retry", "err", err)
		}
		return known, err
	})

	// What is new waits until everything that is gone is handled: a file moved
	// from one directory to another must lose its old path first.
	var files, folders []string
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return time.Since(start)
		}
		newFiles, newFolders := w.checkFolder(ctx, dir, fingerprints)
		files, folders = append(files, newFiles...), append(folders, newFolders...)
	}
	for _, path := range files {
		w.schedule(ctx, path)
	}
	if len(folders) > 0 {
		if known, err := fingerprints(); err == nil {
			for _, dir := range folders {
				if isNonSymlinkDir(dir) {
					w.absorbDir(ctx, dir, known)
				}
			}
		}
	}
	return time.Since(start)
}

// checkFolder compares one directory with the last look at it. It handles what
// is gone and returns the files to read and the new directories.
func (w *Watcher) checkFolder(ctx context.Context, dir string, fingerprints fingerprintsFunc) (files, folders []string) {
	// Watched first and looked at after, so no change falls in between.
	w.fwMu.Lock()
	old, held := w.unwatched[dir]
	if !held {
		w.fwMu.Unlock()
		return nil, nil
	}
	reason := w.watch(dir)
	w.fwMu.Unlock()
	watched := reason == nil
	now, files := w.lookAgain(dir, old, watched, fingerprints)

	w.fwMu.Lock()
	switch {
	case w.unwatched[dir] != old: // it was removed or renamed
		w.fwMu.Unlock()
		return nil, nil
	case now == nil:
		if watched {
			_ = w.fw.Remove(dir)
			delete(w.watchSet, dir)
		}
		w.fwMu.Unlock()
		return nil, nil
	case watched:
		delete(w.unwatched, dir)
	default:
		now.limit = w.outOfWatches(reason)
		w.unwatched[dir] = now
	}
	replaced := map[string]fileID{}
	for name := range now.dirs {
		path := filepath.Join(dir, name)
		if id, watched := w.watchSet[path]; watched && id != currentID(path) {
			// That is another one. No event may tell: the one before went
			// along with dir, or was removed and has its event left out by
			// fsnotify, which counts on dir's now that dir is watched.
			replaced[path] = id
			folders = append(folders, path)
		} else if !w.isTracked(path) {
			folders = append(folders, path)
		}
	}
	w.fwMu.Unlock()
	for path, id := range replaced {
		if look, err := lookAt(path); err == nil && id.dev == look.id.dev && !look.empty() {
			w.handle(ctx, fsnotify.Event{Name: path, Op: fsnotify.Remove})
		} else {
			w.forget(ctx, path) // a disk that was mounted or unmounted there
		}
	}

	remove := func(name string) string {
		path := filepath.Join(dir, name)
		w.handle(ctx, fsnotify.Event{Name: path, Op: fsnotify.Remove})
		return path
	}
	// With the watch in place, one that came back since the look had its
	// event, but what that did was just undone.
	// Another folder on the same disk has files of its own: one that differs
	// isn't the old one changed, whose track an ingest would leave alone.
	another := old.files != nil && old.id != now.id && old.id.dev == now.id.dev
	for name, last := range old.files {
		if f, ok := now.files[name]; !ok || another && !f.looksLike(last) {
			if path := remove(name); watched {
				files = append(files, path)
			}
		}
	}
	for name := range old.dirs {
		if _, ok := now.dirs[name]; !ok {
			if path := remove(name); watched {
				folders = append(folders, path)
			}
		}
	}
	return files, folders
}

// lookAgain returns what dir holds now and which of its files to read. It
// returns nil if that can't be compared with old, which then stays as it is.
func (w *Watcher) lookAgain(dir string, old *folderLook, watched bool, fingerprints fingerprintsFunc) (now *folderLook, read []string) {
	now, err := lookAt(dir)
	if err != nil {
		return nil, nil // away or unreadable, which says nothing about its files
	}
	first := old.files == nil
	elsewhere := !first && old.id.dev != now.id.dev
	if elsewhere && !now.has(old) || !first && old.id != now.id && now.empty() {
		// The disk is unmounted and this is its mount point, which is empty or
		// holds what was put there by mistake.
		return nil, nil
	}
	for name, f := range now.files {
		path := filepath.Join(dir, name)
		if last, ok := old.files[name]; ok && f.looksLike(last) {
			f.since = last.since
			f.done = last.done || time.Since(last.since) >= w.settle
			if f.done && !last.done {
				read = append(read, path)
			}
		} else if first || elsewhere {
			known, err := fingerprints()
			if err != nil {
				return nil, nil
			}
			f.done = isKnown(known)(path, f)
		}
		if watched && !f.done { // its next change has an event
			read = append(read, path)
		}
		now.files[name] = f
	}
	return now, read
}
