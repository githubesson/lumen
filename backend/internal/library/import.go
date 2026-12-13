package library

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type ImportCandidate struct {
	ID                         uuid.UUID
	Title, Artist, Album, ISRC string
	DurationMS                 int
	path                       string
}

// ImportCandidates scans the visible local catalogue once per playlist,
// narrowing by recording code or title before looking up artist credits.
// Apply the same title folding to source and library in PostgreSQL.
func (s *Store) ImportCandidates(ctx context.Context, viewer uuid.UUID, titles, codes []string) ([]ImportCandidate, error) {
	rows, err := s.db.Query(ctx, `
		SELECT t.id, t.title, COALESCE(t.isrc,''), t.duration_ms, t.file_path, COALESCE(a.title,''),
		       COALESCE((SELECT string_agg(ar.name, ', ' ORDER BY ta.position)
		                 FROM track_artists ta JOIN artists ar ON ar.id=ta.artist_id
		                 WHERE ta.track_id=t.id AND ta.role='primary'),'')
		FROM tracks t LEFT JOIN albums a ON a.id=t.album_id
		WHERE `+artistPageTrackP1+` AND t.source='local'
		  AND (upper(t.isrc)=ANY($3::text[]) OR
		       lower(regexp_replace(t.title,'[[:space:][:punct:]]+','','g')) IN
		       (SELECT lower(regexp_replace(title,'[[:space:][:punct:]]+','','g'))
		        FROM unnest($2::text[]) AS title))
		ORDER BY t.id LIMIT 20000`, viewer, titles, codes)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ImportCandidate, error) {
		var c ImportCandidate
		err := row.Scan(&c.ID, &c.Title, &c.ISRC, &c.DurationMS, &c.path, &c.Album, &c.Artist)
		return c, err
	})
	if err != nil || s.PlayableRoots == nil {
		return items, err
	}
	roots := s.PlayableRoots(ctx)
	out := items[:0]
	for _, c := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if FilePlayable(roots, c.path) {
			out = append(out, c)
		}
	}
	return out, nil
}
