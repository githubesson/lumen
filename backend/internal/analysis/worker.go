package analysis

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/ffsafe"
)

const (
	sampleLimit    = 16
	cooldown       = 250 * time.Millisecond
	idle           = time.Minute
	offlineBackoff = 5 * time.Second
)

var (
	ErrAction      = errors.New("unknown analysis action")
	ErrUnavailable = errors.New("audio analysis requires FFmpeg")
	ErrConflict    = errors.New("analysis state has changed, refresh to continue")
)

type Worker struct {
	pool        *pgxpool.Pool
	roots       func(context.Context) []string
	wake        chan struct{}
	mu          sync.Mutex
	cancel      context.CancelFunc // local in-flight batch, protected by mu
	pauses      int                // pending pause writes, protected by mu
	concurrency int
	inflight    map[string]*rootReads // held until a stalled syscall actually returns
	timeout     time.Duration
	decode      func(context.Context, []string, candidate) (features, error)
}

func NewWorker(pool *pgxpool.Pool, roots func(context.Context) []string, concurrency int) *Worker {
	return &Worker{
		pool:        pool,
		roots:       roots,
		wake:        make(chan struct{}, 1),
		concurrency: min(8, max(1, concurrency)),
		inflight:    make(map[string]*rootReads),
		timeout:     20 * time.Second,
		decode:      analyze,
	}
}

type Status struct {
	FFmpeg          bool   `json:"ffmpeg"`
	Mode            string `json:"mode"`
	Total           int    `json:"total"`
	Completed       int    `json:"completed"`
	Failed          int    `json:"failed"`
	Concurrency     int    `json:"concurrency"`
	SampleLimit     int    `json:"sample_limit"`
	SampleLeft      int    `json:"sample_left"`
	EstimateSeconds int    `json:"estimate_seconds"`
}

const eligible = "t.source = 'local' AND t.library_visible AND t.deleted_at IS NULL"

// Transient timeouts count as pending in both the admin totals and the scan.
const finished = "a.track_id = t.id AND a.audio_sha256 = t.audio_sha256 AND a.timeout_count NOT IN (1,2)"

func (w *Worker) Status(ctx context.Context) (Status, error) {
	status := Status{FFmpeg: ffsafe.HasFFmpeg(), SampleLimit: sampleLimit, Concurrency: w.concurrency}
	var avgMs float64
	err := w.pool.QueryRow(ctx, `
        SELECT mode, sample_left, stats.* FROM audio_analysis_job CROSS JOIN (
            SELECT count(*), count(a.energy), count(a.error),
                   COALESCE(avg(a.elapsed_ms) FILTER (WHERE a.error IS NULL), 0)::float8
            FROM tracks t LEFT JOIN audio_analysis a ON `+finished+`
            WHERE `+eligible+`
        ) stats`).Scan(&status.Mode, &status.SampleLeft, &status.Total, &status.Completed, &status.Failed, &avgMs)
	if status.Completed > 0 {
		remaining := status.Total - status.Completed - status.Failed
		batches := (remaining + w.concurrency - 1) / w.concurrency
		status.EstimateSeconds = int(math.Ceil(float64(batches) * (avgMs + float64(cooldown.Milliseconds())) / 1000))
	}
	return status, err
}

// Control does not wait on FFmpeg. The job revision in step fences off old
// results even when a different server receives the pause request.
func (w *Worker) Control(ctx context.Context, action string) error {
	var sql string
	var args []any
	switch action {
	case "sample":
		sql = "UPDATE audio_analysis_job SET mode='sample', sample_left=$1 WHERE mode IN ('off','paused')"
		args = append(args, sampleLimit)
	case "enable":
		sql = "UPDATE audio_analysis_job SET mode='running' WHERE mode IN ('off','paused')"
	case "pause":
		// Also interrupt local FFmpeg, even with a one-connection pool.
		w.mu.Lock()
		w.pauses++
		if w.cancel != nil {
			w.cancel()
		}
		w.mu.Unlock()
		sql = `UPDATE audio_analysis_job SET mode=CASE WHEN mode='sample' THEN 'off' ELSE 'paused' END,
            sample_left=0 WHERE mode IN ('sample','running')`
	case "retry":
		// Successful results stay cached. Retrying never enables analysis.
		sql = "DELETE FROM audio_analysis WHERE error IS NOT NULL AND timeout_count NOT IN (1,2)"
	default:
		return ErrAction
	}
	if (action == "sample" || action == "enable") && !ffsafe.HasFFmpeg() {
		return ErrUnavailable
	}
	tag, err := w.pool.Exec(ctx, sql, args...)
	if action == "pause" {
		w.mu.Lock()
		w.pauses--
		w.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 && action != "retry" {
		return ErrConflict
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
	return nil
}

func (w *Worker) Run(ctx context.Context) {
	var cursor uuid.UUID
	for ctx.Err() == nil {
		next, wait, err := w.step(ctx, cursor)
		if err != nil && ctx.Err() == nil {
			slog.Warn("audio analysis paused until next poll", "err", err)
		}
		cursor = next
		// A control request wakes an idle or offline worker, but must not
		// bypass the per-batch cooldown.
		var wake <-chan struct{}
		if wait != cooldown {
			wake = w.wake
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
			cursor = uuid.Nil
		case <-time.After(wait):
		}
	}
}

// Scan in primary key order. A fresh pass picks up newly indexed files and
// mounts that have come back. No SQL connection is held across file I/O.
func (w *Worker) step(ctx context.Context, after uuid.UUID) (uuid.UUID, time.Duration, error) {
	if !ffsafe.HasFFmpeg() {
		return uuid.Nil, idle, nil
	}
	w.mu.Lock()
	// A buffered wake can arrive after cancellation but before the pause
	// commits. Do not start a replacement decoder in that gap.
	if w.pauses > 0 || w.cancel != nil {
		w.mu.Unlock()
		return uuid.Nil, idle, nil
	}
	work, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	w.mu.Unlock()
	defer func() {
		cancel()
		w.mu.Lock()
		w.cancel = nil
		w.mu.Unlock()
	}()

	// Keep the read deadline separate from the short result write. Both
	// are canceled by Pause, and together fit inside the 30-second lease.
	readCtx, stopReading := context.WithTimeout(work, w.timeout)
	defer stopReading()
	job, err := w.claim(readCtx)
	if err != nil || job == nil {
		if work.Err() != nil {
			err = ctx.Err()
		}
		return uuid.Nil, idle, err
	}
	defer w.release(job.id)
	roots := w.roots(readCtx)
	batch, err := w.candidates(readCtx, after)
	if err != nil {
		if work.Err() != nil {
			err = ctx.Err()
		}
		return uuid.Nil, idle, err
	}
	limit := w.concurrency
	if job.mode == "sample" {
		limit = min(limit, job.sampleLeft)
	}
	results, cursor := w.readBatch(readCtx, roots, job, batch, limit)
	if work.Err() != nil {
		return uuid.Nil, idle, ctx.Err()
	}
	if len(results) > 0 {
		writeCtx, stopWriting := context.WithTimeout(work, 3*time.Second)
		err = w.store(writeCtx, job, results)
		stopWriting()
		if work.Err() != nil {
			return uuid.Nil, idle, ctx.Err()
		}
		if errors.Is(err, errSuperseded) {
			return uuid.Nil, 0, nil
		}
		if err != nil {
			return uuid.Nil, idle, err
		}
		if job.mode == "sample" && results.timedOut() {
			return uuid.Nil, idle, nil
		}
		return cursor, cooldown, nil
	}
	if readCtx.Err() != nil {
		return uuid.Nil, idle, readCtx.Err()
	}

	// Do not walk a whole offline NAS in a tight loop. A sample ends
	// after one unavailable batch. A continuous job resumes further along.
	if job.mode == "running" && len(batch) == sampleLimit {
		return batch[len(batch)-1].ID, offlineBackoff, nil
	}
	if job.mode == "sample" {
		err = w.stopSample(ctx, job)
	}
	return uuid.Nil, idle, err
}
