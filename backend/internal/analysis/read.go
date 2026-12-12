package analysis

import (
	"context"
	"path/filepath"
)

// A hard-mounted path can strand a thread in an uninterruptible kernel
// syscall. Allow only one outstanding operation per root, and also bound
// the total in case many mounts fail or the root list keeps changing.
const maxInFlightRoots = 8

func (w *Worker) read(ctx context.Context, roots []string, track candidate) (features, error) {
	// Group by the most specific configured root using only lexical path
	// operations. The decoder does the actual containment check.
	var root string
	for _, r := range roots {
		r = filepath.Clean(r)
		if rel, err := filepath.Rel(r, track.Path); err == nil && filepath.IsLocal(rel) && len(r) > len(root) {
			root = r
		}
	}
	w.mu.Lock()
	if w.inflight[root] || len(w.inflight) >= maxInFlightRoots || ctx.Err() != nil {
		w.mu.Unlock()
		return features{}, errFileUnavailable
	}
	w.inflight[root] = true
	w.mu.Unlock()

	type result struct {
		f   features
		err error
	}
	// The buffered reply lets a late Stat or Wait finish on its own. Its
	// goroutine has no database access and cannot commit a stale result.
	done := make(chan result, 1)
	decode := w.decode
	go func() {
		f, err := decode(ctx, roots, track)
		w.mu.Lock()
		delete(w.inflight, root)
		w.mu.Unlock()
		done <- result{f, err}
	}()
	select {
	case <-ctx.Done():
		return features{}, ctx.Err()
	case r := <-done:
		return r.f, r.err
	}
}
