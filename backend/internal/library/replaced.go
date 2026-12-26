package library

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/songmatch"
)

// replacedByKey is where external_meta of a soft-deleted track names the one
// that took its place.
const replacedByKey = "replaced_by"

// liveOrReplaced is true for a track `t` that is in the library, or that was
// replaced by another: with deleted_at, a query for one track sees which.
const liveOrReplaced = "(t.deleted_at IS NULL OR t.external_meta ? '" + replacedByKey + "')"

// ContestedPaths lists the files that more than one shared track claims: each
// has it as its own file, or some have it as a duplicate. Only one of them can
// be right.
func (s *Store) ContestedPaths(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT file_path COLLATE "C" FROM tracks -- or grouping takes ten times as long
		WHERE deleted_at IS NULL AND source = 'local' AND owner_id IS NULL
		GROUP BY 1 HAVING COUNT(*) > 1
		UNION
		SELECT t.file_path
		FROM track_aliases a
		JOIN tracks t ON t.file_path = a.file_path AND t.id <> a.track_id
		JOIN tracks d ON d.id = a.track_id
		WHERE t.deleted_at IS NULL AND t.source = 'local' AND t.owner_id IS NULL
		  AND d.deleted_at IS NULL AND d.owner_id IS NULL
		ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Replace settles which tracks go on with a file that was written over. The
// file at path holds audio now, and t has the tags in it if they say which
// song it is. Shared tracks that had other audio there, but are the same song,
// make way for the audio's track: a better rip, say. See succeed. The others
// are left to the caller.
//
// known is false if the library doesn't have the audio, which leaves
// everything as it is.
func (s *Store) Replace(ctx context.Context, path string, audio []byte, t TrackInsert) (known bool, replaced []uuid.UUID, err error) {
	path = dbtext.Clean(path)
	err = s.retryLink(ctx, func(tx pgx.Tx) error {
		known, replaced = false, nil
		var id uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM tracks
			WHERE audio_sha256 = $1 AND owner_id IS NULL AND source = 'local' AND deleted_at IS NULL`, audio).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		known = true
		// If the file is only a duplicate of one the library plays elsewhere,
		// a track's linked files, which have its recording, go before that.
		const others = `
			SELECT t.id FROM tracks t JOIN tracks n ON n.id = $2
			WHERE t.file_path = $1 AND t.owner_id IS NULL AND t.source = 'local' AND t.deleted_at IS NULL AND t.id <> $2
			  AND (n.file_path = $1 OR t.linked_to IS NULL
			       AND NOT EXISTS (SELECT 1 FROM tracks l WHERE l.linked_to = t.id AND l.deleted_at IS NULL))
			ORDER BY t.created_at, t.id`
		rows, err := tx.Query(ctx, others, path, id)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil || len(ids) == 0 {
			return err
		}
		if err := lockTrackGroups(ctx, tx, append(ids, id)); err != nil {
			return err
		}
		for _, old := range ids {
			st, err := loadShown(ctx, tx, old)
			if err != nil {
				return err
			}
			if st.path != path || !st.sameSong(t) {
				continue
			}
			if err := st.succeed(ctx, tx, id); err != nil {
				return err
			}
			replaced = append(replaced, old)
		}
		return nil
	})
	return known, replaced, err
}

// sameSong reports whether a file with t's tags has the track's song. If the
// track was edited in the app, the tags its own file had count as well.
func (st *shownTrack) sameSong(t TrackInsert) bool {
	if songmatch.Same(st.Title, st.performers(), t.Title, t.performers()) {
		return true
	}
	last, ok := decodeFileTags(st.own, st.path)
	now := t.tags()
	return ok && last[tagTitle] == now[tagTitle] && last[tagCredits] == now[tagCredits]
}

// performers returns the names of t's artists other than composers.
func (t *TrackInsert) performers() string {
	var names []string
	for i, name := range t.ArtistNames {
		if t.ArtistRoles[i] != "composer" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

// succeed puts the track id, with a new recording of the same song, in the
// place of this one: in playlists, stats and history, among the files linked
// with it, and as the copy saved from TIDAL or a tracker. If it was added for
// the file, it also shows what this one did, apart from the tags that differ in
// the new file, as if they had been corrected.
//
// It is not the old track that gets the new audio, because much is stored by
// track id that was made from the old one: clips for shared links, copies on
// phones, whatever browsers keep. Under a new id none of that is ever used.
func (st *shownTrack) succeed(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	by, err := loadShown(ctx, tx, id)
	if err != nil {
		return err
	}
	inherits, err := by.inherit(ctx, tx, st)
	if err != nil {
		return err
	}
	ids := []uuid.UUID{st.id, id}
	groups, err := linkGroups(ctx, tx, ids)
	if err != nil {
		return err
	}
	members, err := lockLinkGroups(ctx, tx, groups, ids)
	if err != nil {
		return err
	}
	// A hidden track's place is behind the one that shows, whichever has one.
	shown := groups[1]
	if groups[0] != st.id {
		shown = groups[0]
	}
	if err := showLinked(ctx, tx, shown, members, groups); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		SELECT move_track_refs(m, $1) FROM unnest($2::uuid[]) AS m WHERE m <> $1`, shown, members); err != nil {
		return err
	}
	for _, sql := range []string{
		`UPDATE tidal_downloads SET local_track_id = $2 WHERE local_track_id = $1`,
		`UPDATE artistgrid_downloads SET track_id = $2 WHERE track_id = $1`,
		`UPDATE filen_downloads SET track_id = $2 WHERE track_id = $1`,
		`UPDATE api_tracker_downloads SET track_id = $2 WHERE track_id = $1`,
		`UPDATE tracks SET deleted_at = NOW(), external_meta = external_meta || jsonb_build_object('` + replacedByKey + `', $2::text)
		 WHERE id = $1`,
	} {
		if _, err := tx.Exec(ctx, sql, st.id, id); err != nil {
			return err
		}
	}
	// Should its recording turn up again, it is a track of its own.
	if _, err := tx.Exec(ctx, `UPDATE tracks SET linked_to = NULL, library_visible = TRUE WHERE id = $1`, st.id); err != nil {
		return err
	}
	if !inherits {
		return nil
	}
	file := by.TrackInsert // which by showed until now
	if by, err = loadShown(ctx, tx, id); err != nil {
		return err
	}
	_, err = by.follow(ctx, tx, file, true)
	return err
}

// inherit gives st what another track shows, whose file st's was written over,
// along with what is known of the tags that one had: st has yet to follow its
// own. A track that shows something else than its file says keeps it, as does
// one with its file elsewhere.
func (st *shownTrack) inherit(ctx context.Context, tx pgx.Tx, from *shownTrack) (bool, error) {
	if own, ok := decodeFileTags(st.own, st.path); !ok || own != st.tags() || st.edited || st.path != from.path {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE tracks SET created_at = LEAST(created_at, $2) WHERE id = $1`, st.id, from.createdAt); err != nil {
		return false, err
	}
	if _, known := decodeFileTags(from.own, from.path); !known && !from.edited && !from.saved {
		return false, nil // nothing says it is more than what the old file had
	}
	if _, err := tx.Exec(ctx, `
		UPDATE tracks n SET
			album_id = o.album_id, title = o.title, track_no = o.track_no, disc_no = o.disc_no,
			genre = o.genre, year = o.year, composer = o.composer, comments = o.comments,
			metadata_edited_at = o.metadata_edited_at, updated_at = NOW()
		FROM tracks o WHERE n.id = $1 AND o.id = $2`, st.id, from.id); err != nil {
		return false, err
	}
	if err := storeFileTags(ctx, tx, st.id, ownTagsKey, from.own); err != nil {
		return false, err
	}
	return true, relinkArtists(ctx, tx, st.id, from.ArtistIDs, from.ArtistRoles, true)
}

// CurrentTrack returns the track that took the place of id when its file was
// written over with another recording of the song. Shared links and open queues
// still have the old one. It is id itself if that is in the library, or if
// nothing took its place.
func (s *Store) CurrentTrack(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	now := id
	err := s.db.QueryRow(ctx, `
		WITH RECURSIVE now AS (
			SELECT id, deleted_at IS NOT NULL AS gone, external_meta->>'`+replacedByKey+`' AS by
			FROM tracks WHERE id = $1
			UNION
			SELECT t.id, t.deleted_at IS NOT NULL, t.external_meta->>'`+replacedByKey+`'
			FROM now JOIN tracks t ON t.id = now.by::uuid
			WHERE now.gone
		)
		SELECT id FROM now WHERE NOT gone`, id).Scan(&now)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, nil
	}
	return now, err
}

// successor is CurrentTrack for a track that isn't there: ErrNotFound if
// nothing took its place.
func (s *Store) successor(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	now, err := s.CurrentTrack(ctx, id)
	if err == nil && now == id {
		err = ErrNotFound
	}
	return now, err
}
