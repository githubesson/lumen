package library

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/dbtext"
)

// fileTag is one of the tags of a file that its track can show.
type fileTag int

const (
	tagTitle   fileTag = iota
	tagCredits         // performers and composer
	tagAlbum           // title and album artist
	tagTrackNo
	tagDiscNo
	tagYear
	tagGenre
	tagComments
	tagISRC
	tagCount
)

// tagHash stands for the value of a tag.
type tagHash [4]byte

// FileTags are the tags a track last followed its file with: normally those
// the file had when it was last read. Comparing them with the ones it has now
// tells what someone corrected in the file. What the track shows can't: that
// may differ because the file does, or because the track or its album was
// edited in the app, or has a TIDAL album attached.
//
// A track keeps those of its own file, and those of the duplicate whose tags
// it shows (tags_swapped), in external_meta under these keys.
type FileTags [tagCount]tagHash

const (
	ownTagsKey  = "file_tags"
	copyTagsKey = "copy_tags"
)

func hashTag(parts ...string) tagHash {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return tagHash(sum[:4])
}

// tags returns t's tags. Artists are one regardless of case, as in the
// artists table.
func (t *TrackInsert) tags() FileTags {
	credits := []string{dbtext.Clean(t.Composer)}
	for i, name := range t.ArtistNames {
		credits = append(credits, t.ArtistRoles[i], strings.ToLower(dbtext.Clean(name)))
	}
	return FileTags{
		tagTitle:    hashTag(dbtext.Clean(t.Title)),
		tagCredits:  hashTag(credits...),
		tagAlbum:    hashTag(dbtext.Clean(t.AlbumTitle), strings.ToLower(dbtext.Clean(t.AlbumArtist))),
		tagTrackNo:  hashTag(fmt.Sprint(t.TrackNo)),
		tagDiscNo:   hashTag(fmt.Sprint(t.DiscNo)),
		tagYear:     hashTag(fmt.Sprint(t.Year)),
		tagGenre:    hashTag(dbtext.Clean(t.Genre)),
		tagComments: hashTag(dbtext.Clean(t.Comments)),
		tagISRC:     hashTag(dbtext.Clean(t.ISRC)),
	}
}

// encode returns tags as they are stored, along with the path of their file: a
// track can get another file without anyone reading its tags. The leading
// digit is to change with what the hashes are made of.
func (tags FileTags) encode(path string) string {
	of := hashTag(path)
	b := of[:]
	for _, h := range tags {
		b = append(b, h[:]...)
	}
	return "1" + base64.RawStdEncoding.EncodeToString(b)
}

// decodeFileTags returns the tags stored for the file at path.
func decodeFileTags(s, path string) (tags FileTags, ok bool) {
	b, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(s, "1"))
	if err != nil || !strings.HasPrefix(s, "1") || len(b) != 4*(1+len(tags)) || tagHash(b[:4]) != hashTag(path) {
		return tags, false
	}
	for i := range tags {
		tags[i] = tagHash(b[4*(1+i):])
	}
	return tags, true
}

// shownTrack is what a track shows, and what is known about where that's from.
type shownTrack struct {
	id          uuid.UUID
	path        string // its own file's
	createdAt   time.Time
	edited      bool   // in the app
	saved       bool   // from TIDAL, and filed under its release
	own         string // FileTags of its own file
	copyPath    string // the duplicate whose tags it shows, if any
	copy        string // FileTags of that one
	TrackInsert        // the tags, as if a file had them, and its own file
}

// loadShown reads a local track's shownTrack and locks the track.
func loadShown(ctx context.Context, q pgx.Tx, trackID uuid.UUID) (*shownTrack, error) {
	st := &shownTrack{id: trackID}
	err := q.QueryRow(ctx, `
		SELECT t.file_path, t.file_size, t.format, t.created_at, t.metadata_edited_at IS NOT NULL,
		       EXISTS (SELECT 1 FROM tidal_downloads d WHERE d.local_track_id = t.id AND d.status = 'downloaded'),
		       COALESCE(t.external_meta->>'`+ownTagsKey+`', ''), COALESCE(t.external_meta->>'`+copyTagsKey+`', ''),
		       COALESCE((SELECT al.file_path FROM track_aliases al WHERE al.track_id = t.id AND al.tags_swapped), ''),
		       t.title, t.album_id, COALESCE(a.title, ''), COALESCE(aa.name, ''),
		       COALESCE(t.track_no, 0), COALESCE(t.disc_no, 0), COALESCE(t.year, 0), COALESCE(t.genre, ''),
		       COALESCE(t.composer, ''), COALESCE(t.comments, ''), COALESCE(t.isrc, '')
		FROM tracks t LEFT JOIN albums a ON a.id = t.album_id LEFT JOIN artists aa ON aa.id = a.album_artist_id
		WHERE t.id = $1 AND t.source = 'local'
		FOR NO KEY UPDATE OF t`, trackID).
		Scan(&st.path, &st.FileSize, &st.Format, &st.createdAt, &st.edited, &st.saved, &st.own, &st.copy, &st.copyPath,
			&st.Title, &st.AlbumID, &st.AlbumTitle, &st.AlbumArtist,
			&st.TrackNo, &st.DiscNo, &st.Year, &st.Genre, &st.Composer, &st.Comments, &st.ISRC)
	if err != nil {
		return nil, err
	}
	st.FilePath = st.path
	rows, err := q.Query(ctx, `
		SELECT ta.artist_id, ar.name, ta.role
		FROM track_artists ta JOIN artists ar ON ar.id = ta.artist_id
		WHERE ta.track_id = $1 ORDER BY ta.position, ar.name`, trackID)
	if err != nil {
		return nil, err
	}
	var id uuid.UUID
	var name, role string
	_, err = pgx.ForEachRow(rows, []any{&id, &name, &role}, func() error {
		st.ArtistIDs = append(st.ArtistIDs, id)
		st.ArtistNames = append(st.ArtistNames, name)
		st.ArtistRoles = append(st.ArtistRoles, role)
		return nil
	})
	return st, err
}

// follow gives the track the tags that changed in t's file since it last
// followed it. That is the track's own file, which was at st.path then, or,
// with own false, the duplicate whose tags the track shows. Tags that were set
// on purpose or that are fuller stay, as in AdoptDuplicate, and so does an
// album that isn't the one the file named: someone renamed it in the app, or
// it is from TIDAL.
func (st *shownTrack) follow(ctx context.Context, q pgx.Tx, t TrackInsert, own bool) (taken bool, err error) {
	key, stored := ownTagsKey, st.own
	last, ok := decodeFileTags(st.own, st.path)
	copied, copyOK := decodeFileTags(st.copy, st.copyPath)
	swapped := own && st.copyPath != ""
	if !own {
		key, stored, last, ok = copyTagsKey, st.copy, copied, copyOK
	}
	if !ok {
		if last, err = st.firstTags(ctx, q, t); err != nil {
			return false, err
		}
	}
	now, shown := t.tags(), st.tags()
	var changed [tagCount]bool
	for tag := range tagCount {
		// What a track shows of its duplicate can't be mixed with what its own
		// file says, so once that is corrected it brings all of its tags.
		changed[tag] = now[tag] != last[tag] || swapped && now != last
	}
	keepAlbum := st.saved || last[tagAlbum] != shown[tagAlbum]
	if swapped {
		keepAlbum = st.saved || copyOK && copied[tagAlbum] != shown[tagAlbum]
	}

	merged := st.merge(t, &changed, keepAlbum)
	if merged.tags() != shown {
		merged.retagged = true
		if _, taken, err = AdoptDuplicate(ctx, q, st.id, merged.Full, merged, merged.ArtistIDs, merged.ArtistRoles, !own); err != nil {
			return false, err
		}
		if !taken {
			now = last // to take them once the file says as much as the track shows, unless that was edited
		} else if err := st.updateAlbums(ctx, q, merged, t.AlbumID); err != nil {
			return false, err
		}
	}
	if tags := now.encode(t.FilePath); tags != stored {
		err = storeFileTags(ctx, q, st.id, key, tags)
	}
	return taken, err
}

// fileTagsMeta returns the external_meta of a track added from t's file. A
// personal upload is read once, so there is nothing to compare its tags with.
func (t *TrackInsert) fileTagsMeta() map[string]string {
	if t.OwnerID != nil {
		return map[string]string{}
	}
	return map[string]string{ownTagsKey: t.tags().encode(t.FilePath)}
}

func storeFileTags(ctx context.Context, q pgx.Tx, trackID uuid.UUID, key, tags string) error {
	_, err := q.Exec(ctx, `
		UPDATE tracks SET external_meta = external_meta || jsonb_build_object($2::text, $3::text) WHERE id = $1`,
		trackID, key, tags)
	return err
}

// firstTags returns the FileTags of a file that Lumen read before it kept
// them. Normally the track followed the file as it is now, and what it shows
// instead is from elsewhere. But earlier versions ignored corrections too. Tags
// that must be such corrections are returned as the track shows them, so that
// it takes them when the file is next read.
//
// They are where the file was written to since the track was added, and the
// track is from a time when edits in the app left a mark: metadata_edited_at
// is newer than the first edits. Renaming an album still leaves none, but if
// adding or reading one of its songs is the last thing that happened to the
// album, both have the same time. A tag the file lacks proves nothing: the
// track may have it from a duplicate that had less to say otherwise.
func (st *shownTrack) firstTags(ctx context.Context, q pgx.Tx, t TrackInsert) (FileTags, error) {
	tags, shown, none := t.tags(), st.tags(), new(TrackInsert).tags()
	if tags == shown || t.Fingerprint == nil || t.Fingerprint.MTimeNS <= st.createdAt.UnixNano() {
		return tags, nil
	}
	var marked, albumAsRead bool
	if err := q.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM tracks WHERE metadata_edited_at <= $1),
		       EXISTS (SELECT 1 FROM albums a JOIN tracks t ON t.album_id = a.id
		               WHERE a.id = $2 AND a.updated_at IN (t.created_at, t.updated_at))`, st.createdAt, st.AlbumID).
		Scan(&marked, &albumAsRead); err != nil || !marked {
		return tags, err
	}
	for tag := range tagCount {
		if tags[tag] != none[tag] && (tag != tagAlbum || albumAsRead || st.AlbumID == nil) {
			tags[tag] = shown[tag]
		}
	}
	return tags, nil
}

// merge returns t with only the tags that changed, and the others as the track
// shows them. Track and disc number belong to the album, and come with it.
// When the track is on another album than the file says, they are about the
// wrong one, and so is the year. changed is updated to what t brings.
func (st *shownTrack) merge(t TrackInsert, changed *[tagCount]bool, keepAlbum bool) TrackInsert {
	if keepAlbum {
		changed[tagAlbum] = false
		same := dbtext.Clean(t.AlbumTitle) == st.AlbumTitle
		changed[tagTrackNo] = changed[tagTrackNo] && same && t.TrackNo != 0
		changed[tagDiscNo] = changed[tagDiscNo] && same && t.DiscNo != 0
		changed[tagYear] = changed[tagYear] && same && t.Year != 0
	} else if changed[tagAlbum] {
		changed[tagTrackNo], changed[tagDiscNo] = true, true
	}
	if !changed[tagTitle] {
		t.Title = st.Title
	}
	if !changed[tagCredits] {
		t.ArtistIDs, t.ArtistNames, t.ArtistRoles, t.Composer = st.ArtistIDs, st.ArtistNames, st.ArtistRoles, st.Composer
	}
	if !changed[tagAlbum] {
		t.AlbumID, t.AlbumTitle, t.AlbumArtist = st.AlbumID, st.AlbumTitle, st.AlbumArtist
	}
	if !changed[tagTrackNo] {
		t.TrackNo = st.TrackNo
	}
	if !changed[tagDiscNo] {
		t.DiscNo = st.DiscNo
	}
	if !changed[tagYear] {
		t.Year = st.Year
	}
	if !changed[tagGenre] {
		t.Genre = st.Genre
	}
	if !changed[tagComments] {
		t.Comments = st.Comments
	}
	if !changed[tagISRC] {
		t.ISRC = st.ISRC
	}
	performers := 0
	for _, role := range t.ArtistRoles {
		if role != "composer" {
			performers++
		}
	}
	t.Full = Fullness{
		HasArtists: performers > 0,
		HasAlbum:   t.AlbumID != nil && !(t.AlbumTitle == CatchAllAlbum && t.AlbumArtist == "" && performers == 0),
	}
	return t
}

// updateAlbums keeps the albums in line with a track that took tags from its
// file. An album whose last song went to another one was renamed: its cover
// comes along if there is none. And its year is corrected once no song has the
// old one, if it was from the songs.
//
// It leaves albums alone that aren't fileAlbum, the one the file names: only
// that one is locked, and others could be by ingests waiting for this one.
func (st *shownTrack) updateAlbums(ctx context.Context, q pgx.Tx, t TrackInsert, fileAlbum *uuid.UUID) error {
	if t.AlbumID == nil || st.AlbumID == nil || fileAlbum == nil || *t.AlbumID != *fileAlbum {
		return nil
	}
	if *t.AlbumID != *st.AlbumID {
		_, err := q.Exec(ctx, `
			UPDATE albums n SET cover_art_path = o.cover_art_path, updated_at = NOW()
			FROM albums o
			WHERE n.id = $1 AND o.id = $2 AND COALESCE(n.cover_art_path, '') = '' AND o.cover_art_path <> ''
			  AND NOT EXISTS (SELECT 1 FROM tracks t WHERE t.album_id = o.id AND t.deleted_at IS NULL)`, *t.AlbumID, *st.AlbumID)
		return err
	}
	if t.Year == st.Year {
		return nil
	}
	_, err := q.Exec(ctx, `
		UPDATE albums a SET release_year = NULLIF($2, 0), updated_at = NOW()
		WHERE a.id = $1 AND a.release_year = $3 AND a.tidal_album_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM tracks t WHERE t.album_id = a.id AND t.deleted_at IS NULL
		                  AND t.owner_id IS NULL AND t.year = $3)`, *t.AlbumID, t.Year, st.Year)
	return err
}

// FollowCopy gives a track the tags corrected in a duplicate, if it shows the
// tags of that one (tags_swapped).
func FollowCopy(ctx context.Context, q pgx.Tx, trackID uuid.UUID, t TrackInsert) (taken bool, err error) {
	if err := validateTrackFilePath(t.FilePath); err != nil {
		return false, err
	}
	var shows bool
	if err := q.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM track_aliases WHERE track_id = $1 AND file_path = $2 AND tags_swapped)`,
		trackID, t.FilePath).Scan(&shows); err != nil || !shows {
		return false, err
	}
	st, err := loadShown(ctx, q, trackID)
	if err != nil {
		return false, err
	}
	return st.follow(ctx, q, t, false)
}

// UntaggedFile is the file of a track from before Lumen kept FileTags.
type UntaggedFile struct {
	TrackID uuid.UUID
	Path    string
	IngestFingerprint
}

// UntaggedFiles lists up to limit of the shared tracks after that id without
// FileTags, along with what their file was like when it was last read.
func (s *Store) UntaggedFiles(ctx context.Context, after uuid.UUID, limit int) ([]UntaggedFile, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id, file_path, ingested_file_size, ingested_mtime_ns FROM tracks
		WHERE id > $1 AND source = 'local' AND owner_id IS NULL AND deleted_at IS NULL
		  AND NOT external_meta ? '`+ownTagsKey+`'
		  AND ingested_file_path = file_path AND ingested_file_size IS NOT NULL AND ingested_mtime_ns IS NOT NULL
		ORDER BY id LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (f UntaggedFile, err error) {
		err = row.Scan(&f.TrackID, &f.Path, &f.Size, &f.MTimeNS)
		return f, err
	})
}

// KeepFileTags stores the FileTags of f, whose tags are t's, unless its track
// has some by now or another file.
func (s *Store) KeepFileTags(ctx context.Context, f UntaggedFile, t TrackInsert) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		st, err := loadShown(ctx, tx, f.TrackID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || st.path != f.Path || st.own != "" {
			return err
		}
		tags, err := st.firstTags(ctx, tx, t)
		if err != nil {
			return err
		}
		return storeFileTags(ctx, tx, st.id, ownTagsKey, tags.encode(f.Path))
	})
}
