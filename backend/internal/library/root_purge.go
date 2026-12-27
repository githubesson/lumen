package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/audiofile"
	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/dbutil"
)

var (
	ErrRootPurgeChanged = errors.New("music folders or tracks changed during verification. Try removing the folder again")
	ErrUnverifiedCopies = errors.New("could not verify these files. Check file access and FFmpeg, then try again")
)

type rootCopy struct {
	ID                    uuid.UUID
	Path, Original, Audio string
	OriginalSize          int64
	WholeFile             bool
}

type verifiedCopy struct {
	rootCopy
	recording audiofile.Identity
}

// RootPurge holds the results of reading copies before locking the roots or
// tracks. Keep the observations for rejected copies too: a missing file can
// come back, or a stale alias can be replaced by a good copy during the read.
type RootPurge struct {
	prefix      string
	inner, live []string
	copies      []rootCopy
	files       map[string]os.FileInfo
	promotions  []rootCopy
	upgrades    []verifiedCopy
}

// Inside the removed root, only a watched root nested within it counts.
// A surrounding root that reached this folder would have prevented the purge.
func watchedPath(column string) string {
	return `(EXISTS (SELECT 1 FROM unnest($2::text[]) k WHERE starts_with(` + column + `, k))
		OR (NOT starts_with(` + column + `, $1)
		    AND EXISTS (SELECT 1 FROM unnest($3::text[]) k WHERE starts_with(` + column + `, k))))`
}

var purgeCandidates = `
	t.deleted_at IS NULL AND t.source = 'local'
	AND (starts_with(t.file_path, $1) OR EXISTS (
		SELECT 1 FROM track_aliases a
		WHERE a.track_id = t.id AND starts_with(a.file_path, $1)
	))
	AND NOT ` + watchedPath("t.file_path")

var purgeCopies = `
	SELECT a.track_id, a.file_path, t.file_path, COALESCE(encode(t.audio_sha256, 'hex'), ''), t.file_size,
	       EXISTS (SELECT 1 FROM track_audio_files f
	               WHERE f.track_id = t.id AND f.file_sha256 = t.audio_sha256 AND f.audio_sha256 = t.audio_sha256)
	FROM track_aliases a JOIN tracks t ON t.id = a.track_id
	WHERE ` + purgeCandidates + ` AND ` + watchedPath("a.file_path") + `
	ORDER BY a.track_id, a.id`

// PrepareRootPurge checks watched copies before a track loses its original.
// An exact byte match settles that track. All prefixes end in a separator.
func (s *Store) PrepareRootPurge(ctx context.Context, prefix string, inner, live []string) (*RootPurge, error) {
	p := &RootPurge{
		prefix: dbtext.Clean(prefix), inner: cleanPrefixes(inner), live: cleanPrefixes(live),
		files: make(map[string]os.FileInfo),
	}
	rows, err := s.db.Query(ctx, purgeCopies, p.prefix, p.inner, p.live)
	if err != nil {
		return nil, err
	}
	// Release the connection before hashing. Some formats also need to look
	// up a previously recorded identity in the database.
	p.copies, err = pgx.CollectRows(rows, pgx.RowToStructByPos[rootCopy])
	if err != nil {
		return nil, err
	}
	var failed []string
	for copies := p.copies; len(copies) > 0; {
		// purgeCopies orders all aliases of a track together.
		n := 1
		for n < len(copies) && copies[n].ID == copies[0].ID {
			n++
		}
		chosen, bad := p.chooseCopy(ctx, s.db, copies[:n])
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		failed = append(failed, bad...)
		if chosen != nil {
			p.promotions = append(p.promotions, chosen.rootCopy)
			if chosen.WholeFile && !chosen.recording.Fallback {
				p.upgrades = append(p.upgrades, *chosen)
			}
		}
		copies = copies[n:]
	}
	if len(failed) != 0 {
		return nil, unverifiedCopies(failed)
	}
	return p, nil
}

func (p *RootPurge) chooseCopy(ctx context.Context, q audioQuery, copies []rootCopy) (*verifiedCopy, []string) {
	var first *verifiedCopy
	var failed []string
	for _, c := range copies {
		if ctx.Err() != nil {
			break
		}
		info, err := p.observe(c.Path)
		if err != nil || (info == nil && !p.rootAvailable(c.Path)) {
			failed = append(failed, c.Path)
			continue
		}
		// Ingest can keep a metadata-only alias after unlinking a duplicate.
		if info == nil || info.Size() == 0 {
			continue
		}
		id, err := audiofile.Identify(ctx, c.Path)
		if err != nil {
			failed = append(failed, c.Path)
			continue
		}
		// The stored bytes are conclusive even if another copy was edited
		// and neither the original drive nor FFmpeg is available anymore.
		if c.WholeFile && id.File != "" && id.File == c.Audio {
			return &verifiedCopy{c, id}, nil
		}
		match, err := p.aliasMatchesAudio(ctx, q, c, id)
		if err != nil {
			failed = append(failed, c.Path)
		} else if match && first == nil {
			first = &verifiedCopy{c, id}
		}
	}
	return first, failed
}

func unverifiedCopies(paths []string) error {
	slices.Sort(paths)
	return fmt.Errorf("%w\n%s", ErrUnverifiedCopies, strings.Join(slices.Compact(paths), "\n"))
}

func (p *RootPurge) observe(path string) (os.FileInfo, error) {
	if info, ok := p.files[path]; ok {
		return info, nil
	}
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if info != nil && !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	p.files[path] = info
	return info, nil
}

// An offline drive can make every copy on it look missing.
func (p *RootPurge) rootAvailable(path string) bool {
	var root string
	for _, prefix := range p.live {
		if len(prefix) > len(root) && strings.HasPrefix(path, prefix) {
			root = prefix
		}
	}
	info, err := os.Stat(root)
	return err == nil && info.IsDir()
}

func unchangedFile(path string, before os.FileInfo) bool {
	now, err := os.Lstat(path)
	if before == nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return err == nil && now.Mode().IsRegular() && os.SameFile(before, now) &&
		before.Size() == now.Size() && before.ModTime().Equal(now.ModTime()) && audiofile.SameChangeTime(before, now)
}

// Apply runs alongside the root deletion, once the caller has confirmed the
// watched roots are unchanged. Only stat files here, never read their audio.
func (p *RootPurge) Apply(ctx context.Context, tx pgx.Tx) (int64, error) {
	// Lock the affected tracks before re-reading aliases. An alias insert
	// takes a key-share lock on its track, so the second query also sees any
	// copies committed while we waited. Purge only IDs we locked.
	rows, err := tx.Query(ctx, `SELECT t.id FROM tracks t WHERE `+purgeCandidates+`
		ORDER BY t.id FOR UPDATE`, p.prefix, p.inner, p.live)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, err
	}
	rows, err = tx.Query(ctx, purgeCopies+` FOR UPDATE OF a`, p.prefix, p.inner, p.live)
	if err != nil {
		return 0, err
	}
	current, err := pgx.CollectRows(rows, pgx.RowToStructByPos[rootCopy])
	if err != nil {
		return 0, err
	}
	if !slices.Equal(p.copies, current) {
		return 0, ErrRootPurgeChanged
	}
	var changed []string
	for path, before := range p.files {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if !unchangedFile(path, before) {
			changed = append(changed, path)
		}
	}
	if len(changed) != 0 {
		return 0, unverifiedCopies(changed)
	}

	if len(p.upgrades) > 0 {
		if err := p.upgradeRecordings(ctx, tx); err != nil {
			return 0, err
		}
	}

	// Promote all verified copies together so the time under lock doesn't
	// include two round trips per track on a large drive.
	keep := make([]uuid.UUID, 0, len(p.promotions))
	var paths, formats []string
	var sizes, mtimes []int64
	for _, c := range p.promotions {
		format := ""
		if ext := filepath.Ext(c.Path); !strings.EqualFold(ext, filepath.Ext(c.Original)) {
			format = strings.TrimPrefix(strings.ToUpper(ext), ".")
		}
		info := p.files[c.Path]
		keep = append(keep, c.ID)
		paths = append(paths, c.Path)
		formats = append(formats, format)
		sizes = append(sizes, info.Size())
		mtimes = append(mtimes, info.ModTime().UnixNano())
	}
	if len(keep) > 0 {
		// For legacy identities keep proof of the verified file for its
		// upgrade. A NULL ingested_file_path still forces a fresh read.
		tag, err := tx.Exec(ctx, `
			WITH promoted AS (
				UPDATE tracks t SET file_path = c.path, file_size = c.size,
				    ingested_file_path = NULL,
				    ingested_file_size = CASE WHEN octet_length(t.audio_sha256) = 20 THEN c.size END,
				    ingested_mtime_ns = CASE WHEN octet_length(t.audio_sha256) = 20 THEN c.mtime END,
				    format = COALESCE(NULLIF(c.format, ''), t.format), updated_at = NOW()
				FROM unnest($1::uuid[], $2::text[], $3::bigint[], $4::bigint[], $5::text[])
				    AS c(id, path, size, mtime, format)
				WHERE t.id = c.id
				RETURNING t.id, t.file_path
			)
			DELETE FROM track_aliases a USING promoted p
			WHERE a.track_id = p.id AND a.file_path = p.file_path`, keep, paths, sizes, mtimes, formats)
		if err != nil {
			return 0, err
		}
		if tag.RowsAffected() != int64(len(keep)) {
			return 0, ErrRootPurgeChanged
		}
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tracks SET deleted_at = NOW()
		WHERE id = ANY($1) AND NOT (id = ANY($2::uuid[]))`, ids, keep)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// Save the verified stream for the original bytes and any retagged copy,
// so either resolves to this track if FFmpeg goes away again.
func (p *RootPurge) upgradeRecordings(ctx context.Context, tx pgx.Tx) error {
	var ids []uuid.UUID
	var paths, streams, originals, files, media []string
	for _, c := range p.upgrades {
		ids = append(ids, c.ID)
		paths = append(paths, c.Path)
		streams = append(streams, c.recording.Audio)
		originals = append(originals, c.Audio)
		files = append(files, c.recording.File)
		media = append(media, c.recording.Media)
	}
	tag, err := tx.Exec(ctx, `
		WITH upgraded AS (
			UPDATE tracks t SET audio_sha256 = decode(c.stream, 'hex')
			FROM unnest($1::uuid[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[])
			    AS c(id, path, stream, original, file_hash, media)
			WHERE t.id = c.id AND NOT EXISTS (
				SELECT 1 FROM tracks other
				WHERE other.audio_sha256 = decode(c.stream, 'hex')
				  AND other.id <> t.id AND other.owner_id IS NOT DISTINCT FROM t.owner_id
			) AND NOT EXISTS (
				SELECT 1 FROM tracks other
				WHERE other.file_path = c.path AND other.deleted_at IS NULL
				  AND other.id <> t.id AND other.owner_id IS NOT DISTINCT FROM t.owner_id
			)
			RETURNING t.id, t.audio_sha256, c.original, c.file_hash, c.media
		), copies AS (
			INSERT INTO track_audio_files(track_id, file_sha256, media_sha256, audio_sha256)
			SELECT id, decode(file_hash, 'hex'), decode(NULLIF(media, ''), 'hex'), audio_sha256
			FROM upgraded WHERE file_hash <> '' AND file_hash <> original
			ON CONFLICT (track_id, file_sha256) DO UPDATE
			SET audio_sha256 = excluded.audio_sha256, media_sha256 = excluded.media_sha256
		)
		UPDATE track_audio_files f SET audio_sha256 = u.audio_sha256
		FROM upgraded u WHERE f.track_id = u.id AND f.file_sha256 = decode(u.original, 'hex')`,
		ids, paths, streams, originals, files, media)
	if err != nil && !dbutil.IsUniqueViolation(err) {
		return err
	}
	if err != nil || tag.RowsAffected() != int64(len(ids)) {
		return unverifiedCopies(paths)
	}
	return nil
}
