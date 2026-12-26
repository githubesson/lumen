package discovery

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func savedPicks(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, day time.Time) ([][]uuid.UUID, error) {
	var picks [][]uuid.UUID
	err := db.QueryRow(ctx, `SELECT picks FROM daily_mixes WHERE user_id=$1 AND mix_day=$2`, viewer, day).Scan(&picks)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return picks, err
}

// Only the first visit of the UTC day ranks songs. A concurrent first visit
// might see newer listening stats; both callers use the database winner.
// Don't pin an empty library, or one whose entire selection has since gone.
func dailySnapshot(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID, day time.Time, songs []*song, artists, genres map[string]float64) ([][]uuid.UUID, error) {
	if len(songs) == 0 {
		return nil, nil
	}
	prior, err := savedPicks(ctx, db, viewer, day)
	if err != nil {
		return nil, err
	}
	if len(prior) > 0 {
		// Check only a bounded set of IDs against the already scoped catalog.
		wanted := make(map[uuid.UUID]bool)
		for _, mix := range prior {
			for _, id := range mix {
				wanted[id] = true
			}
		}
		for _, s := range songs {
			if wanted[s.id] {
				return prior, nil
			}
		}
		// The catalog was read before the snapshot. Another client may
		// have already saved a mix from a newly imported library.
		visible, err := tracks(ctx, db, viewer, uuid.Nil, dailySelections(prior)...)
		if err != nil || len(visible) > 0 {
			return prior, err
		}
	}

	fresh := dailyPicks(songs, viewer, day, artists, genres)
	// Replace a previous day, or exactly the unusable selection we read.
	// An older request finishing after midnight cannot undo the rollover.
	var winner [][]uuid.UUID
	err = db.QueryRow(ctx, `
		INSERT INTO daily_mixes AS d (user_id,mix_day,picks)
		VALUES ($1,$2,$3)
		ON CONFLICT (user_id) DO UPDATE SET
		  mix_day=GREATEST(d.mix_day,EXCLUDED.mix_day),
		  picks=CASE WHEN d.mix_day<EXCLUDED.mix_day OR (d.mix_day=EXCLUDED.mix_day AND d.picks=$4)
		             THEN EXCLUDED.picks ELSE d.picks END
		RETURNING CASE WHEN mix_day=$2 THEN picks ELSE $3 END`, viewer, day, fresh, prior).Scan(&winner)
	return winner, err
}
