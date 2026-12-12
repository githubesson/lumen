package analysis

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
)

// A hard-mounted path can strand a thread in an uninterruptible kernel
// syscall. Only one batch may touch a root until all of its reads return.
// Bound the number of such roots even if the configured mounts change.
const maxInFlightRoots = 8

type rootReads struct {
	job     *lease
	pending int
}

type outcome struct {
	track    candidate
	features features
	err      error
	elapsed  time.Duration
}

type outcomes []outcome

func (results outcomes) timedOut() bool {
	for _, r := range results {
		if errors.Is(r.err, context.DeadlineExceeded) {
			return true
		}
	}
	return false
}

// Replace unavailable files only within the bounded candidate window. Each
// wave fits the remaining sample budget even if every decode succeeds.
func (w *Worker) readBatch(ctx context.Context, roots []string, job *lease, batch []candidate, limit int) (outcomes, uuid.UUID) {
	var cursor uuid.UUID
	results := make(outcomes, 0, limit)
	for len(batch) > 0 && len(results) < limit && ctx.Err() == nil {
		n := min(len(batch), limit-len(results))
		wave := make(outcomes, n)
		var wg sync.WaitGroup
		for i, track := range batch[:n] {
			wg.Go(func() {
				start := time.Now()
				f, err := w.read(ctx, roots, job, track)
				wave[i] = outcome{track, f, err, time.Since(start)}
			})
		}
		wg.Wait()
		cursor, batch = batch[n-1].ID, batch[n:]
		for _, r := range wave {
			if !errors.Is(r.err, errFileUnavailable) && !errors.Is(r.err, context.Canceled) {
				results = append(results, r)
			}
		}
	}
	return results, cursor
}

func (w *Worker) read(ctx context.Context, roots []string, job *lease, track candidate) (features, error) {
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
	slot := w.inflight[root]
	if ctx.Err() != nil || (slot != nil && slot.job != job) || (slot == nil && len(w.inflight) >= maxInFlightRoots) {
		w.mu.Unlock()
		return features{}, errFileUnavailable
	}
	if slot == nil {
		slot = &rootReads{job: job}
		w.inflight[root] = slot
	}
	slot.pending++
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
		slot.pending--
		if slot.pending == 0 {
			delete(w.inflight, root)
		}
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
