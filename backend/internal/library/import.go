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
// Probe each distinct key separately: the hash indexes recheck a hit against
// the key, which gets expensive against a whole playlist's worth of keys.
// OFFSET 0 keeps Postgres from turning the probes into full-table joins.
func (s *Store) ImportCandidates(ctx context.Context, viewer uuid.UUID, titles, codes []string) ([]ImportCandidate, error) {
	const visible = artistPageTrackP1 + ` AND t.source='local'`
	const folded = `lower(regexp_replace(t.title,'[[:space:][:punct:]]+','','g'))`
	const byCode = `upper(t.isrc) IN (SELECT code FROM codes)`
	// Keep at most one extra ID to detect overflow. A track matching both
	// keys counts only once. If there are more than 20,000, we need the first
	// 20,000 in ID order, so walk in that order using hashed key membership.
	// Use the same walk for tiny libraries, where Postgres can otherwise
	// choose a sequential scan for every single key.
	rows, err := s.db.Query(ctx, `
		WITH titles AS (
			SELECT DISTINCT `+folded+` AS name FROM unnest($2::text[]) AS t(title)
		), codes AS (
			SELECT DISTINCT code FROM unnest($3::text[]) AS code
		), hits AS MATERIALIZED (
			SELECT hit.id FROM codes c
			CROSS JOIN LATERAL (
				SELECT t.id FROM tracks t WHERE `+visible+` AND upper(t.isrc) = c.code OFFSET 0
			) hit
			UNION ALL
			SELECT hit.id FROM titles k
			CROSS JOIN LATERAL (
				SELECT t.id FROM tracks t WHERE `+visible+` AND `+folded+` = k.name
				  AND (`+byCode+`) IS NOT TRUE OFFSET 0
			) hit
			LIMIT 20000 + 1
		)
		SELECT t.id, t.title, COALESCE(t.isrc,''), t.duration_ms, t.file_path, COALESCE(a.title,''),
		       COALESCE((SELECT string_agg(ar.name, ', ' ORDER BY ta.position)
		                 FROM track_artists ta JOIN artists ar ON ar.id=ta.artist_id
		                 WHERE ta.track_id=t.id AND ta.role='primary'),'')
		FROM tracks t LEFT JOIN albums a ON a.id=t.album_id
		WHERE t.id = ANY(CASE
			WHEN NOT EXISTS (SELECT 1 FROM tracks OFFSET 511)
			  OR EXISTS (SELECT 1 FROM hits OFFSET 20000)
			THEN ARRAY(
				SELECT t.id FROM tracks t
				WHERE `+visible+` AND (`+byCode+` OR `+folded+` IN (SELECT name FROM titles))
				ORDER BY t.id LIMIT 20000
			)
			ELSE ARRAY(SELECT id FROM hits)
		END)
		ORDER BY t.id`, viewer, titles, codes)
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
