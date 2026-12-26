package ingest

import (
	"cmp"
	"context"
	"sync"
	"time"

	"github.com/githubesson/lumen/internal/safego"
)

// removalHold is how long the watcher holds back a removal. The new name of a
// moved file is reported right after the old one, so this mostly leaves time
// for programs that move a file aside to write it anew.
const removalHold = 4 * time.Second

// removals are the files and folders the watcher saw go, held back before
// their tracks are deleted. A moved or renamed file is reported gone first and
// new right after, and by the time the new one is ingested its track would
// have lost what the deletion hands on: a linked file or the TIDAL original
// takes over its playlist entries, plays and favorites. Files it read are held
// as well: what was there before may turn up elsewhere. The zero value is ready
// to use.
type removals struct {
	hold time.Duration // removalHold if 0

	mu    sync.Mutex
	held  []removal   // oldest first
	timer *time.Timer // fires when the oldest of held is due

	dropping sync.Mutex // one batch at a time
}

type removal struct {
	path string
	read bool // it didn't go, but was read: other audio may be there now
	at   time.Time
}

// due returns the channel that signals removals to take.
func (r *removals) due() <-chan time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer == nil {
		r.hold = cmp.Or(r.hold, removalHold)
		r.timer = time.NewTimer(r.hold) // finds nothing to take, the first time
	}
	return r.timer.C
}

func (r *removals) add(path string, read bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = append(r.held, removal{path: path, read: read, at: time.Now()})
	if len(r.held) == 1 && r.timer != nil {
		r.timer.Reset(r.hold)
	}
}

// take returns what is due by now and sets the timer for the rest, leaving
// them a moment to be taken together.
func (r *removals) take() []removal {
	r.mu.Lock()
	defer r.mu.Unlock()
	var due []removal
	for len(r.held) > 0 && time.Since(r.held[0].at) >= r.hold {
		due = append(due, r.held[0])
		r.held = r.held[1:]
	}
	if len(r.held) > 0 {
		r.timer.Reset(max(r.hold-time.Since(r.held[0].at), r.hold/4))
	}
	return due
}

func (w *Watcher) holdRemoval(path string) {
	w.svc.gone.add(path)
	w.removals.add(path, false)
}

// dropRemovals deletes the tracks of the held removals that are due, and those
// of recordings that were written over, once the files that turned up meanwhile
// are ingested. Run calls it between events, so that the new files of a move,
// which come right after the old ones went, are all scheduled.
func (w *Watcher) dropRemovals(ctx context.Context) {
	due := w.removals.take()
	if len(due) == 0 {
		return
	}
	w.mu.Lock()
	ingests := make([]chan struct{}, 0, len(w.ingests))
	for _, done := range w.ingests {
		ingests = append(ingests, done)
	}
	w.mu.Unlock()
	safego.Go("watched file removal", func() {
		defer func() {
			for _, r := range due {
				if !r.read {
					w.svc.gone.remove(r.path)
				}
			}
		}()
		var gone, read []string
		for _, r := range due {
			if r.read {
				read = append(read, r.path)
			} else {
				gone = append(gone, r.path)
			}
		}
		if len(read) > 0 {
			read = w.svc.replacedFiles(ctx, read, nil)
		}
		if len(gone)+len(read) == 0 {
			return // as for most new files; don't wait for the others
		}
		for _, done := range ingests {
			select {
			case <-done:
			case <-ctx.Done():
				return
			}
		}
		w.removals.dropping.Lock()
		defer w.removals.dropping.Unlock()
		settled := make([]string, 0, len(gone))
		for _, p := range gone {
			if w.scheduled(p) {
				w.holdRemoval(p) // it is back, and still being written
			} else {
				settled = append(settled, p)
			}
		}
		if len(settled) > 0 {
			w.svc.dropMissing(ctx, settled)
		}
		w.svc.settleReplaced(ctx, read, false)
	})
}

func (w *Watcher) scheduled(path string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pending[path] != nil
}

// settled marks the ingest a timer was set for as over: it ran, or another
// one for the same file took its place. w.mu must be held.
func (w *Watcher) settled(timer *time.Timer) {
	if done, ok := w.ingests[timer]; ok {
		close(done)
		delete(w.ingests, timer)
	}
}
