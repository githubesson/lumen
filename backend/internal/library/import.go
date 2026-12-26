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

// ImportCandidates looks up visible local tracks by recording code or title.
// Build distinct arrays in PostgreSQL so both sides of the OR can use the
// tracks_import_* indexes. Passing a long code array directly to ANY can make
// PostgreSQL overestimate the matches and scan the catalogue in ID order.
func (s *Store) ImportCandidates(ctx context.Context, viewer uuid.UUID, titles, codes []string) ([]ImportCandidate, error) {
	rows, err := s.db.Query(ctx, `
		SELECT t.id, t.title, COALESCE(t.isrc,''), t.duration_ms, t.file_path, COALESCE(a.title,''),
		       COALESCE((SELECT string_agg(ar.name, ', ' ORDER BY ta.position)
		                 FROM track_artists ta JOIN artists ar ON ar.id=ta.artist_id
		                 WHERE ta.track_id=t.id AND ta.role='primary'),'')
		FROM tracks t LEFT JOIN albums a ON a.id=t.album_id
		WHERE `+artistPageTrackP1+` AND t.source='local'
		  AND (upper(t.isrc) = ANY(ARRAY(SELECT DISTINCT code FROM unnest($3::text[]) AS code))
		       OR lower(regexp_replace(t.title,'[[:space:][:punct:]]+','','g')) = ANY(ARRAY(
		           SELECT DISTINCT lower(regexp_replace(title,'[[:space:][:punct:]]+','','g'))
		           FROM unnest($2::text[]) AS title)))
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
