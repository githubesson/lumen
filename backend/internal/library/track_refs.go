package library

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TrackRow retains both IDs because reordering matches the exact row while
// new playlist entries, plays and favorites follow live links.
type TrackRow struct {
	ID      uuid.UUID
	ShownID uuid.UUID
	TIDALID string
	Saved   bool // a playable saved copy was found for this TIDAL ID
}

// VisibleTrackRows omits missing, removed and other users' personal tracks.
// A hidden linked file or a TIDAL row can still be referenced by its UUID, and
// a replaced track stands for the one that took its place.
func (s *Store) VisibleTrackRows(ctx context.Context, viewer uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]TrackRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT t.id, COALESCE(h.id, t.id), CASE WHEN t.source = 'tidal' THEN t.external_id ELSE '' END, t.deleted_at IS NOT NULL
		FROM tracks t
		LEFT JOIN tracks h ON h.id = t.linked_to AND h.deleted_at IS NULL
		WHERE t.id = ANY($2::uuid[]) AND `+liveOrReplaced+` AND `+trackVisibleP1, viewer, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[uuid.UUID]TrackRow, len(ids))
	var replaced []uuid.UUID
	for rows.Next() {
		var row TrackRow
		var gone bool
		if err := rows.Scan(&row.ID, &row.ShownID, &row.TIDALID, &gone); err != nil {
			return nil, err
		}
		if gone {
			replaced = append(replaced, row.ID)
		} else {
			out[row.ID] = row
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range replaced {
		now, err := s.CurrentTrack(ctx, id)
		if err != nil {
			return nil, err
		}
		if now == id {
			continue
		}
		found, err := s.VisibleTrackRows(ctx, viewer, []uuid.UUID{now})
		if err != nil {
			return nil, err
		}
		if row, ok := found[now]; ok {
			out[id] = row
		}
	}
	return out, nil
}

// TIDALTrackRows looks up existing references without materializing tracks.
// As in DownloadedTIDALTrack, a playable saved copy takes precedence over
// the remote row, even if the remote row is gone.
func (s *Store) TIDALTrackRows(ctx context.Context, ids []string) (map[string]TrackRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT r.id, remote.id, COALESCE(rh.id, remote.id), saved.id, saved.file_path, COALESCE(shown.id, saved.id)
		FROM (SELECT DISTINCT unnest($1::text[]) AS id) r
		LEFT JOIN tracks remote ON remote.source = 'tidal' AND remote.external_id = r.id
			AND remote.external_id <> '' AND remote.deleted_at IS NULL
		LEFT JOIN tracks rh ON rh.id = remote.linked_to AND rh.deleted_at IS NULL
		LEFT JOIN tidal_downloads d ON d.tidal_id = r.id AND d.status IN ('downloaded', 'existing')
		LEFT JOIN tracks saved ON saved.id = d.local_track_id AND saved.deleted_at IS NULL
		LEFT JOIN tracks shown ON shown.id = saved.linked_to AND shown.deleted_at IS NULL`, ids)
	if err != nil {
		return nil, err
	}
	// Release the connection before consulting roots (which can use the
	// same pool) or doing filesystem I/O.
	type match struct {
		tidalID                    string
		remote, remoteShown, saved *uuid.UUID
		path                       *string
		shown                      *uuid.UUID
	}
	matches, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (match, error) {
		var m match
		err := row.Scan(&m.tidalID, &m.remote, &m.remoteShown, &m.saved, &m.path, &m.shown)
		return m, err
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]TrackRow, len(matches))
	roots := sync.OnceValue(func() []string { return s.PlayableRoots(ctx) })
	for _, m := range matches {
		if m.saved != nil && (s.PlayableRoots == nil || FilePlayable(roots(), *m.path)) {
			out[m.tidalID] = TrackRow{ID: *m.saved, ShownID: *m.shown, TIDALID: m.tidalID, Saved: true}
		} else if m.remote != nil {
			out[m.tidalID] = TrackRow{ID: *m.remote, ShownID: *m.remoteShown, TIDALID: m.tidalID}
		}
	}
	return out, nil
}
