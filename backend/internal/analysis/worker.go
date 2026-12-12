package analysis

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/ffsafe"
)

const (
	sampleLimit = 16
	cooldown    = 250 * time.Millisecond
	idle        = time.Minute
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

// Control serializes state changes with the in-flight track. Pausing never
// discards completed results or grants a fresh sample budget on restart.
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
		next, err := w.step(ctx, cursor)
		if err != nil && ctx.Err() == nil {
			slog.Warn("audio analysis paused until next poll", "err", err)
		}
		cursor = next
		if next != uuid.Nil {
			// A control request must not bypass the per-file cooldown.
			select {
			case <-ctx.Done():
				return
			case <-time.After(cooldown):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-time.After(idle):
		}
	}
}

// Scan in primary key order. The cursor is only a performance hint. Starting
// over after a restart or at the end of a pass also finds new lower UUIDs.
// Only one process can own the job row, even across a rolling deployment.
func (w *Worker) step(ctx context.Context, after uuid.UUID) (uuid.UUID, error) {
	if !ffsafe.HasFFmpeg() {
		return uuid.Nil, nil
	}
	var active bool
	if err := w.pool.QueryRow(ctx, "SELECT mode IN ('running','sample') FROM audio_analysis_job").Scan(&active); err != nil || !active {
		return uuid.Nil, err
	}
	// Root lookup may need a pool connection; do it before the transaction.
	roots := w.roots(ctx)
	var next uuid.UUID
	err := pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		var mode string
		err := tx.QueryRow(ctx, `SELECT mode FROM audio_analysis_job WHERE mode IN ('running','sample')
            FOR UPDATE SKIP LOCKED`).Scan(&mode)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var path string
		var hash []byte
		var duration int
		err = tx.QueryRow(ctx, `SELECT t.id,t.file_path,t.audio_sha256,t.duration_ms FROM tracks t
            WHERE `+eligible+` AND t.id > $1
              AND NOT EXISTS (SELECT 1 FROM audio_analysis a WHERE `+identity+`)
            ORDER BY t.id LIMIT 1`, after).Scan(&next, &path, &hash, &duration)
		if errors.Is(err, pgx.ErrNoRows) {
			if mode == "sample" {
				_, err = tx.Exec(ctx, "UPDATE audio_analysis_job SET mode='off',sample_left=0")
				return err
			}
			return nil
		}
		if err != nil {
			return err
		}

		start := time.Now()
		f, decodeErr := w.decode(ctx, roots, path, duration)
		if ctx.Err() != nil {
			return ctx.Err()
		}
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
		return uuid.Nil, err
	}
	return next, nil
}
