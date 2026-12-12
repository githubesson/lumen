package tidaldl

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/downloadfile"
	"github.com/githubesson/lumen/internal/ffsafe"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/mediaembed"
)

type qualityJob struct {
	playlist  uuid.UUID
	tidalID   string
	requested time.Time
}

// A quality check is a one-shot request. Keep its outcome separate from
// initial-download retries so even a failed probe leaves the saved mapping live.
// Return true after a full batch, when more checks may be waiting.
func (w *Worker) drainQualityChecks(ctx context.Context) bool {
	for range batchSize {
		var job qualityJob
		err := w.Store.db.QueryRow(ctx, `
			SELECT playlist_id, tidal_id, requested_at FROM tidal_quality_checks
			WHERE status = 'pending' ORDER BY requested_at, tidal_id LIMIT 1`).Scan(&job.playlist, &job.tidalID, &job.requested)
		if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
			return false
		}
		if err != nil {
			w.log().Warn("load TIDAL quality check", "err", err)
			return false
		}
		upgraded, err := w.checkQuality(ctx, job)
		if ctx.Err() != nil {
			return false
		}
		status := "unchanged"
		if err != nil {
			w.log().Warn("TIDAL quality check failed", "tidal_track", job.tidalID, "err", err)
			status = "failed"
		} else if upgraded {
			status = "upgraded"
		}
		if _, err = w.Store.db.Exec(ctx, `
			UPDATE tidal_quality_checks SET status = $4
			WHERE playlist_id = $1 AND tidal_id = $2 AND requested_at = $3 AND status = 'pending'`,
			job.playlist, job.tidalID, job.requested, status); err != nil {
			w.log().Warn("record TIDAL quality check", "err", err)
			return false
		}
	}
	return true
}

// Separate the nominal 96 and 320 kbps AAC tiers without treating ordinary
// variations in the encoded bitrate as an upgrade.
const highAACBitrate = 200_000

func lossless(a *ingest.AudioInfo) bool { return a.Codec == "flac" || a.Codec == "alac" }

// Avoid downloading a whole file when the catalog and server cap already
// rule out an upgrade. Only the actual audio stream can confirm one.
func mightImprove(old *ingest.AudioInfo, tier string) bool {
	if lossless(old) {
		return (tier == "" || tier == "HI_RES_LOSSLESS") && (old.BitDepth < 24 || old.SampleRate < 192000)
	}
	return old.Codec == "aac" && tier != "LOW" && (tier != "HIGH" || old.Bitrate < highAACBitrate)
}

func higherQuality(old, next *ingest.AudioInfo) bool {
	if old.Channels <= 0 || next.Channels != old.Channels || old.SampleRate <= 0 || next.SampleRate <= 0 {
		return false
	}
	if old.Codec == "aac" {
		return (lossless(next) && next.BitDepth >= 16) ||
			(next.Codec == "aac" && old.Bitrate > 0 && old.Bitrate < highAACBitrate && next.Bitrate >= highAACBitrate && next.SampleRate >= old.SampleRate)
	}
	return lossless(old) && lossless(next) && old.BitDepth > 0 && next.BitDepth >= old.BitDepth &&
		next.SampleRate >= old.SampleRate && (next.BitDepth > old.BitDepth || next.SampleRate > old.SampleRate)
}

// Recheck eligibility just before installing too. Entries can be removed,
// the playlist disabled, or the library file replaced while TIDAL responds.
const qualityTarget = `
	SELECT t.id, t.file_path, t.audio_sha256
	FROM tidal_quality_checks q
	JOIN playlists p ON p.id = q.playlist_id AND p.tidal_auto_download
	JOIN tidal_downloads d ON d.tidal_id = q.tidal_id AND d.status = 'downloaded'
	JOIN tracks t ON t.id = d.local_track_id AND t.file_path = d.file_path
	WHERE q.playlist_id = $1 AND q.tidal_id = $2 AND q.requested_at = $3 AND q.status = 'pending'
	  AND t.source = 'local' AND t.owner_id IS NULL AND t.deleted_at IS NULL
	  AND EXISTS (SELECT 1 FROM playlist_tracks pt WHERE pt.playlist_id = p.id AND pt.track_id = t.id)`

func (w *Worker) checkQuality(ctx context.Context, job qualityJob) (bool, error) {
	var current LocalTrack
	var sha []byte
	err := w.Store.db.QueryRow(ctx, qualityTarget, job.playlist, job.tidalID, job.requested).Scan(&current.ID, &current.FilePath, &sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	path := current.FilePath
	if !w.playable(ctx, path) {
		return false, ErrLocalGone
	}
	original, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !original.Mode().IsRegular() {
		return false, ErrLocalGone
	}
	old, err := ingest.ProbeAudioStream(ctx, path)
	if err != nil {
		return false, err
	}
	if old.Codec == "" || (lossless(old) && old.BitDepth == 0) {
		return false, errors.New("unknown saved audio quality")
	}
	if !mightImprove(old, "") {
		return false, nil
	}
	meta, err := w.src().Track(ctx, job.tidalID)
	if err != nil {
		return false, err
	}
	if meta.ID != job.tidalID {
		return false, errors.New("unexpected TIDAL track id")
	}
	if !mightImprove(old, meta.MaxQuality) {
		return false, nil
	}
	if err := w.checkFreeSpace(filepath.Dir(path)); err != nil {
		return false, err
	}
	if w.TIDAL != nil {
		w.TIDAL.ForgetStreamURL(job.tidalID)
	}
	tagged, err := w.fetchTagged(ctx, w.withRelease(ctx, meta))
	if err != nil {
		return false, err
	}
	defer tagged.Cleanup()
	next, err := ingest.ProbeAudioStream(ctx, tagged.File.Name())
	if err != nil {
		return false, err
	}
	if next.Codec == "" || (lossless(next) && next.BitDepth == 0) {
		return false, errors.New("unknown replacement audio quality")
	}
	if !higherQuality(old, next) {
		return false, nil
	}
	if old.DurationMS <= 0 || next.DurationMS <= 0 || absDiff(old.DurationMS, next.DurationMS) > min(1500, old.DurationMS/20) {
		return false, errors.New("replacement duration does not match")
	}
	if err := verifyAudio(ctx, tagged.File.Name()); err != nil {
		return false, err
	}
	oldHash, err := ingest.AudioSHA256(ctx, path)
	if err != nil {
		return false, err
	}
	if oldHash != hex.EncodeToString(sha) {
		return false, errors.New("library audio changed since ingest")
	}
	return w.installUpgrade(ctx, job, current, original, sha, tagged, next)
}

func absDiff(a, b int) int { return max(a, b) - min(a, b) }

func verifyAudio(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := append([]string{"-nostdin", "-v", "error", "-xerror"}, ffsafe.InputArgs()...)
	args = append(args, "-i", "file:"+path, "-map", "0:a:0", "-f", "null", "-")
	if err := exec.CommandContext(ctx, "ffmpeg", args...).Run(); err != nil {
		return fmt.Errorf("decode replacement: %w", err)
	}
	return nil
}

func unchangedFile(path string, original os.FileInfo) bool {
	now, err := os.Lstat(path)
	return err == nil && os.SameFile(original, now) && now.Size() == original.Size() && now.ModTime().Equal(original.ModTime())
}

// Install beside the old file, then move the same track row to the new audio.
// This keeps playlist entries, edits, favorites, and play history intact.
// The old file is retired only after a successful commit.
func (w *Worker) installUpgrade(ctx context.Context, job qualityJob, current LocalTrack, original os.FileInfo, sha []byte, tagged *mediaembed.Result, next *ingest.AudioInfo) (bool, error) {
	sum, err := ingest.AudioSHA256(ctx, tagged.File.Name())
	if err != nil {
		return false, err
	}
	hash, err := hex.DecodeString(sum)
	if err != nil {
		return false, err
	}
	old := current.FilePath
	target := strings.TrimSuffix(old, filepath.Ext(old)) + tagged.Ext
	path, err := downloadfile.SaveNew(tagged.File, target)
	if err != nil {
		return false, err
	}
	keep := false
	defer func() {
		if !keep {
			// A watcher may already have ingested the new file.
			if inUse, err := w.Library.FilePathInUse(context.WithoutCancel(ctx), path); err == nil && !inUse {
				w.removeFile("", path)
			}
		}
	}()
	stat, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	tx, err := w.Store.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var locked LocalTrack
	var lockedSHA []byte
	err = tx.QueryRow(ctx, qualityTarget+" FOR UPDATE OF t,p,d,q", job.playlist, job.tidalID, job.requested).Scan(&locked.ID, &locked.FilePath, &lockedSHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if locked != current || !bytes.Equal(lockedSHA, sha) || !unchangedFile(old, original) {
		return false, ErrLocalGone
	}
	_, err = tx.Exec(ctx, `
		UPDATE tracks SET file_path = $2, file_size = $3, format = $4, audio_sha256 = $5,
			duration_ms = $6, bitrate = NULLIF($7, 0), sample_rate = $8, channels = $9, bit_depth = $11, updated_at = NOW(),
			ingested_file_path = $2, ingested_file_size = $3, ingested_mtime_ns = $10
		WHERE id = $1`,
		current.ID, path, stat.Size(), strings.TrimPrefix(tagged.Ext, "."), hash, next.DurationMS, next.Bitrate, next.SampleRate, next.Channels, stat.ModTime().UnixNano(), next.BitDepth)
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `
		UPDATE tidal_downloads SET file_path = $2, updated_at = NOW()
		WHERE local_track_id = $1 AND status = 'downloaded' AND file_path = $3`, current.ID, path, old); err != nil {
		return false, err
	}
	// A transport failure during COMMIT leaves its outcome unknown. Keep both
	// files in that case, since either could be the live one.
	keep = true
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	if inUse, err := w.Library.FilePathInUse(ctx, old); err == nil && !inUse && unchangedFile(old, original) {
		w.removeFile("", old)
	}
	return true, nil
}
