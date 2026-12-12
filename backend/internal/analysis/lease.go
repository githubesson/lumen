package analysis

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type candidate struct {
	ID          uuid.UUID
	Path        string
	Hash        []byte
	Duration    int
	Size, MTime *int64
}

type lease struct {
	id             uuid.UUID
	mode, revision string
	sampleLeft     int
}

var errSuperseded = errors.New("analysis job superseded")

// A worker reserves one bounded batch at a time. The 20s local deadline
// starts before this claim. A crashed worker's reservation expires after
// 30s on the database clock. No transaction or pooled connection remains
// open while probing the filesystem or running FFmpeg.
func (w *Worker) claim(ctx context.Context) (*lease, error) {
	job := &lease{id: uuid.New()}
	err := w.pool.QueryRow(ctx, `UPDATE audio_analysis_job
		SET lease_id=$1, lease_until=clock_timestamp()+interval '30 seconds'
		WHERE mode IN ('running','sample')
		  AND (lease_until IS NULL OR lease_until<=clock_timestamp())
		RETURNING mode,xmin::text,sample_left`, job.id).Scan(&job.mode, &job.revision, &job.sampleLeft)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		// The UPDATE can commit just before cancellation interrupts the
		// RETURNING response. Release only this attempt's token.
		w.release(job.id)
		return nil, err
	}
	return job, nil
}

// Also release after a pause or shutdown. Only the owner can release its
// claim; a delayed reply cannot clear the reservation of a new worker.
func (w *Worker) release(id uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := w.pool.Exec(ctx, "UPDATE audio_analysis_job SET lease_id=NULL, lease_until=NULL WHERE lease_id=$1", id); err != nil {
		slog.Warn("audio analysis lease will expire automatically", "err", err)
	}
}

func (w *Worker) stopSample(ctx context.Context, job *lease) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := w.pool.Exec(ctx, `UPDATE audio_analysis_job SET mode='off',sample_left=0
		WHERE lease_id=$1 AND xmin::text=$2 AND lease_until>clock_timestamp()`, job.id, job.revision)
	return err
}

// A re-ingested file can have different tags from file_size's original
// copy. Prefer the fingerprint captured at ingest when it belongs to this path.
const fileSize = `COALESCE(CASE WHEN t.ingested_file_path=t.file_path THEN t.ingested_file_size END,NULLIF(t.file_size,0))`
const fileMTime = `CASE WHEN t.ingested_file_path=t.file_path THEN t.ingested_mtime_ns END`

func (w *Worker) candidates(ctx context.Context, after uuid.UUID) ([]candidate, error) {
	rows, err := w.pool.Query(ctx, `SELECT t.id,t.file_path,t.audio_sha256,t.duration_ms,`+fileSize+`,`+fileMTime+`
		FROM tracks t WHERE `+eligible+` AND t.id > $1
		  AND NOT EXISTS (SELECT 1 FROM audio_analysis a WHERE `+finished+`)
		ORDER BY t.id LIMIT $2`, after, sampleLimit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
}

// A pause followed by an immediate restart can have the same mode, but
// never the same row version. The short transaction makes the result and
// its sample charge indivisible even if a rescan raced the decoder.
func (w *Worker) store(ctx context.Context, job *lease, results outcomes) error {
	return pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		var current bool
		err := tx.QueryRow(ctx, `SELECT true FROM audio_analysis_job
			WHERE lease_id=$1 AND xmin::text=$2 AND lease_until>clock_timestamp() FOR UPDATE`, job.id, job.revision).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return errSuperseded
		}
		if err != nil {
			return err
		}
		charged := 0
		for _, r := range results {
			saved, err := storeTrack(ctx, tx, r)
			if err != nil {
				return err
			}
			if saved {
				charged++
			}
		}
		if job.mode != "sample" {
			return nil
		}
		if results.timedOut() {
			// Keep completed peers and retry counts, but stop the short trial.
			_, err = tx.Exec(ctx, "UPDATE audio_analysis_job SET mode='off',sample_left=0")
		} else if charged > 0 {
			_, err = tx.Exec(ctx, `UPDATE audio_analysis_job SET sample_left=sample_left-$1,
				mode=CASE WHEN sample_left=$1 THEN 'off' ELSE 'sample' END`, charged)
		}
		return err
	})
}

func storeTrack(ctx context.Context, tx pgx.Tx, r outcome) (bool, error) {
	track, f, decodeErr := r.track, r.features, r.err
	var failure *string
	var energy, brightness *float64
	if decodeErr != nil {
		msg := decodeErr.Error()
		failure = &msg
	} else {
		energy, brightness = &f.energy, &f.brightness
	}
	timedOut := errors.Is(decodeErr, context.DeadlineExceeded)
	tag, err := tx.Exec(ctx, `INSERT INTO audio_analysis AS a(track_id,audio_sha256,bpm,energy,brightness,error,elapsed_ms,timeout_count)
			SELECT t.id,t.audio_sha256,$4,$5,$6,$7,$8,CASE WHEN $11 THEN 1 ELSE 0 END FROM tracks t
			WHERE `+eligible+` AND t.id=$1 AND t.file_path=$2 AND t.audio_sha256=$3
			  AND `+fileSize+` IS NOT DISTINCT FROM $9 AND (`+fileMTime+`) IS NOT DISTINCT FROM $10
			ON CONFLICT (track_id) DO UPDATE SET
				audio_sha256=excluded.audio_sha256, bpm=excluded.bpm, energy=excluded.energy,
				brightness=excluded.brightness, error=excluded.error, elapsed_ms=excluded.elapsed_ms,
				timeout_count=CASE WHEN $11 AND a.audio_sha256=excluded.audio_sha256
					THEN a.timeout_count+1 ELSE excluded.timeout_count END`,
		track.ID, track.Path, track.Hash, f.bpm, energy, brightness, failure, r.elapsed.Milliseconds(), track.Size, track.MTime, timedOut)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
