package analysis

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
	pool   *pgxpool.Pool
	roots  func(context.Context) []string
	wake   chan struct{}
	mu     sync.Mutex
	cancel context.CancelFunc // local in-flight decode, protected by mu
	pauses int                // pending pause writes, protected by mu
	decode func(context.Context, []string, string, int) (features, error)
}

func NewWorker(pool *pgxpool.Pool, roots func(context.Context) []string) *Worker {
	return &Worker{pool: pool, roots: roots, wake: make(chan struct{}, 1), decode: analyze}
}

type Status struct {
	FFmpeg          bool   `json:"ffmpeg"`
	Mode            string `json:"mode"`
	Total           int    `json:"total"`
	Completed       int    `json:"completed"`
	Failed          int    `json:"failed"`
	SampleLimit     int    `json:"sample_limit"`
	SampleLeft      int    `json:"sample_left"`
	EstimateSeconds int    `json:"estimate_seconds"`
}

const eligible = "t.source = 'local' AND t.library_visible AND t.deleted_at IS NULL"
const identity = "a.track_id = t.id AND a.audio_sha256 = t.audio_sha256"

func (w *Worker) Status(ctx context.Context) (Status, error) {
	status := Status{FFmpeg: ffsafe.HasFFmpeg(), SampleLimit: sampleLimit}
	var avgMs float64
	err := w.pool.QueryRow(ctx, `
        SELECT mode, sample_left, stats.* FROM audio_analysis_job CROSS JOIN (
            SELECT count(*), count(a.energy), count(a.error),
                   COALESCE(avg(a.elapsed_ms) FILTER (WHERE a.error IS NULL), 0)::float8
            FROM tracks t LEFT JOIN audio_analysis a ON `+identity+`
            WHERE `+eligible+`
        ) stats`).Scan(&status.Mode, &status.SampleLeft, &status.Total, &status.Completed, &status.Failed, &avgMs)
	if status.Completed > 0 {
		remaining := status.Total - status.Completed - status.Failed
		status.EstimateSeconds = int(math.Ceil(float64(remaining) * (avgMs + float64(cooldown.Milliseconds())) / 1000))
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
		sql = "DELETE FROM audio_analysis WHERE error IS NOT NULL"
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
		// bypass the per-file cooldown.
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

// Scan in primary key order. The cursor is only a performance hint. A fresh
// pass picks up newly indexed files and any mounts that have come back.
func (w *Worker) step(ctx context.Context, after uuid.UUID) (uuid.UUID, time.Duration, error) {
	if !ffsafe.HasFFmpeg() {
		return uuid.Nil, idle, nil
	}
	var active bool
	if err := w.pool.QueryRow(ctx, "SELECT mode IN ('running','sample') FROM audio_analysis_job").Scan(&active); err != nil || !active {
		return uuid.Nil, idle, err
	}
	// Root lookup may need a pool connection; do it before the transaction.
	roots := w.roots(ctx)
	var next uuid.UUID
	wait := idle
	err := pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		// A transaction-scoped lock excludes other decoders across processes.
		// It deliberately does not lock the control row while reading audio.
		var locked bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1,$2)", int32(0x6c756d6e), int32(2)).Scan(&locked); err != nil || !locked {
			return err
		}

		w.mu.Lock()
		// A buffered wake can start a step after cancellation but before
		// the pause commits. Don't launch a replacement decoder in that gap.
		if w.pauses > 0 {
			w.mu.Unlock()
			return nil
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

		var mode, revision string
		err := tx.QueryRow(ctx, `SELECT mode, xmin::text FROM audio_analysis_job
			WHERE mode IN ('running','sample')`).Scan(&mode, &revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		// Never walk a whole offline NAS in a tight loop. Stop a sample
		// after a full batch of unavailable files. A continuous job backs
		// off before resuming further along the index.
		rows, err := tx.Query(ctx, `SELECT t.id,t.file_path,t.audio_sha256,t.duration_ms FROM tracks t
			WHERE `+eligible+` AND t.id > $1
			  AND NOT EXISTS (SELECT 1 FROM audio_analysis a WHERE `+identity+`)
			ORDER BY t.id LIMIT $2`, after, sampleLimit)
		if err != nil {
			return err
		}
		defer rows.Close()
		var path string
		var hash []byte
		var duration, skipped int
		var f features
		var decodeErr error
		var start time.Time
		for rows.Next() {
			if err := rows.Scan(&next, &path, &hash, &duration); err != nil {
				return err
			}
			if work.Err() != nil {
				break
			}
			start = time.Now()
			f, decodeErr = w.decode(work, roots, path, duration)
			if !errors.Is(decodeErr, errFileUnavailable) {
				break
			}
			skipped++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if work.Err() != nil {
			next = uuid.Nil
			return ctx.Err()
		}
		if next == uuid.Nil || errors.Is(decodeErr, errFileUnavailable) {
			if mode == "running" && skipped == sampleLimit {
				wait = offlineBackoff
				return nil
			}
			next = uuid.Nil
			if mode == "sample" {
				_, err = tx.Exec(ctx, "UPDATE audio_analysis_job SET mode='off',sample_left=0 WHERE xmin::text=$1", revision)
			}
			return err
		}

		// A pause followed by an immediate restart can have the same mode,
		// but never the same row version. Serialize only the short writes:
		// a result and its sample charge either both commit or neither does.
		var current bool
		err = tx.QueryRow(ctx, "SELECT true FROM audio_analysis_job WHERE xmin::text=$1 FOR UPDATE", revision).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			next, wait = uuid.Nil, 0
			return nil
		}
		if err != nil {
			return err
		}
		wait = cooldown
		var failure *string
		var energy, brightness *float64
		if decodeErr != nil {
			msg := decodeErr.Error()
			failure = &msg
		} else {
			energy, brightness = &f.energy, &f.brightness
		}
		// A rescan may have replaced or removed this file while decoding.
		_, err = tx.Exec(ctx, `INSERT INTO audio_analysis(track_id,audio_sha256,bpm,energy,brightness,error,elapsed_ms)
			SELECT t.id,t.audio_sha256,$4,$5,$6,$7,$8 FROM tracks t
			WHERE `+eligible+` AND t.id=$1 AND t.file_path=$2 AND t.audio_sha256=$3
			ON CONFLICT (track_id) DO UPDATE SET
				audio_sha256=excluded.audio_sha256, bpm=excluded.bpm, energy=excluded.energy,
				brightness=excluded.brightness, error=excluded.error, elapsed_ms=excluded.elapsed_ms`,
			next, path, hash, f.bpm, energy, brightness, failure, time.Since(start).Milliseconds())
		if err != nil {
			return err
		}
		if mode == "sample" {
			_, err = tx.Exec(ctx, `UPDATE audio_analysis_job SET sample_left=sample_left-1,
				mode=CASE WHEN sample_left=1 THEN 'off' ELSE 'sample' END`)
		}
		return err
	})
	if err != nil {
		return uuid.Nil, idle, err
	}
	return next, wait, nil
}
