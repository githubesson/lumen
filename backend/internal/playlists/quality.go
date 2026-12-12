package playlists

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/dbutil"
)

var ErrAutoDownloadDisabled = errors.New("enable TIDAL auto-download first")

type QualityCheck struct {
	Total    int `json:"total"`
	Pending  int `json:"pending"`
	Upgraded int `json:"upgraded"`
	Failed   int `json:"failed"`
}

const qualityCounts = `
	SELECT COUNT(*) AS total,
		   COUNT(*) FILTER (WHERE status = 'pending') AS pending,
		   COUNT(*) FILTER (WHERE status = 'upgraded') AS upgraded,
		   COUNT(*) FILTER (WHERE status = 'failed') AS failed
	FROM tidal_quality_checks WHERE playlist_id = $1`

// CheckTIDALQuality queues each managed download once, even if a playlist
// repeats it. A second click while work is pending returns the current run.
func (s *Store) CheckTIDALQuality(ctx context.Context, id uuid.UUID) (QualityCheck, error) {
	var check QualityCheck
	err := dbutil.WithTx(ctx, s.db, func(tx pgx.Tx) error {
		var enabled bool
		err := tx.QueryRow(ctx, `SELECT tidal_auto_download FROM playlists WHERE id = $1 FOR UPDATE`, id).Scan(&enabled)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !enabled {
			return ErrAutoDownloadDisabled
		}
		err = tx.QueryRow(ctx, qualityCounts, id).Scan(&check.Total, &check.Pending, &check.Upgraded, &check.Failed)
		if err != nil || check.Pending > 0 {
			return err
		}
		if _, err = tx.Exec(ctx, `DELETE FROM tidal_quality_checks WHERE playlist_id = $1`, id); err != nil {
			return err
		}
		// Remote entries with failed initial downloads can retry immediately.
		if _, err = tx.Exec(ctx, `
			UPDATE tidal_downloads d SET next_attempt_at = NOW()
			FROM playlist_tracks pt JOIN tracks t ON t.id = pt.track_id
			WHERE pt.playlist_id = $1 AND t.source = 'tidal' AND t.deleted_at IS NULL
			  AND d.tidal_id = t.external_id AND d.status = 'failed'`, id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO tidal_quality_checks (playlist_id, tidal_id)
			SELECT DISTINCT pt.playlist_id, d.tidal_id
			FROM playlist_tracks pt JOIN tracks t ON t.id = pt.track_id
			JOIN tidal_downloads d ON d.local_track_id = t.id AND d.file_path = t.file_path
			WHERE pt.playlist_id = $1 AND d.status = 'downloaded'
			  AND t.source = 'local' AND t.owner_id IS NULL AND t.deleted_at IS NULL`, id)
		if err != nil {
			return err
		}
		check = QualityCheck{Total: int(tag.RowsAffected()), Pending: int(tag.RowsAffected())}
		return nil
	})
	return check, err
}
