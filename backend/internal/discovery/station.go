package discovery

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
)

const stationsPerUser = 8

// Only the ordered IDs after the first page are needed. Serialize inserts per
// listener so even concurrent station starts respect the retention bound.
func saveStation(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, seed string, remaining []uuid.UUID) (string, error) {
	// pgx can encode binary UUIDs directly. Avoid round-tripping tens
	// of thousands of UUIDs through strings inside the transaction.
	ids := make([][16]byte, len(remaining))
	for i, track := range remaining {
		ids[i] = track
	}
	id := uuid.New()
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE`, viewer); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO radio_stations (station_id, user_id, seed, track_ids)
			VALUES ($1, $2, $3, $4)`, id, viewer, seed, ids); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			DELETE FROM radio_stations WHERE station_id IN (
				SELECT station_id FROM radio_stations WHERE user_id=$1
				ORDER BY created_at DESC, station_id DESC OFFSET $2
			)`, viewer, stationsPerUser)
		return err
	})
	return id.String(), err
}

// ContinueRadio never resolves the seed again. It can be deleted, downloaded
// or newly materialized since the first page. Keep positions fixed even when
// the viewer loses access to some songs, and skip completely hidden pages.
func ContinueRadio(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, seed string, station uuid.UUID, page int) (Mix, error) {
	if page < 1 {
		return Mix{}, library.ErrInvalidInput
	}
	var positions []int32
	var ids []uuid.UUID
	err := db.QueryRow(ctx, `
		SELECT ARRAY_AGG(p.ord ORDER BY p.ord) FILTER (WHERE p.ord IS NOT NULL),
		       ARRAY_AGG(p.id ORDER BY p.ord) FILTER (WHERE p.ord IS NOT NULL)
		  FROM radio_stations r
		  LEFT JOIN LATERAL (
		      SELECT u.ord::int, t.id
		        FROM unnest(r.track_ids) WITH ORDINALITY AS u(id,ord)
		        JOIN tracks t ON t.id=u.id
		        LEFT JOIN user_track_stats s ON s.track_id=t.id AND s.user_id=$1
		       WHERE u.ord>$4 AND t.deleted_at IS NULL AND (t.owner_id IS NULL OR t.owner_id=$1)
		         AND (t.library_visible OR (t.source='tidal' AND (s.favorited OR s.play_count>0)))
		       ORDER BY u.ord LIMIT $5
		  ) p ON true
		 WHERE r.user_id=$1 AND r.seed=$2 AND r.station_id=$3
		 GROUP BY r.station_id`, viewer, seed, station, int64(page-1)*pageSize, pageSize+1).Scan(&positions, &ids)
	if errors.Is(err, pgx.ErrNoRows) {
		return Mix{}, library.ErrNotFound
	}
	if err != nil {
		return Mix{}, err
	}
	list := selection{id: "radio", title: "Song Radio"}
	for i, pos := range positions {
		current := int(pos-1)/pageSize + 1
		if i == 0 {
			page = current
		} else if current != page {
			list.next = current
			break
		}
		list.ids = append(list.ids, ids[i])
	}
	byID, err := tracks(ctx, db, viewer, uuid.Nil, list)
	if err != nil {
		return Mix{}, err
	}
	mix := list.mix(byID)
	mix.Station = station.String()
	return mix, nil
}
