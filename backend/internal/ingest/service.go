package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/githubesson/lumen/internal/audiofile"
	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/imagesafe"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/pathsafe"
	"github.com/githubesson/lumen/internal/storage"
)

const (
	maxStoredCoverDimension = 1024
	storedCoverJPEGQuality  = 82
)

// RootsProvider returns every configured music root: the primary MUSIC_PATH
// followed by any enabled runtime-added roots. The primary root is always
// first and is the destination for uploads and cover storage.
type RootsProvider func(ctx context.Context) []string

// Service ingests audio files into the DB.
type Service struct {
	DB        *pgxpool.Pool
	Library   *library.Store
	Storage   storage.Storage
	MusicRoot string        // primary root (env MUSIC_PATH) — used for uploads + storage
	Roots     RootsProvider // all roots including MusicRoot, in order; used for scan/watch/path validation
	Logger    *slog.Logger

	gone    goneFiles
	deleted atomic.Pointer[library.DeletedTracks] // set during a rescan

	// coverMu orders cover writes against the orphan sweep: StoreCoverImage
	// writes under the read lock, and the sweep re-checks an object's age and
	// deletes it under the write lock, so a rewrite can't land between them.
	coverMu sync.RWMutex
	covers  coverCache
	aliases aliasCache
}

// log returns the service logger, falling back to the slog default so call
// sites never need a nil check (rescan.go already assumed a non-nil logger;
// this makes the whole package consistent).
func (s *Service) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// AllRoots is a convenience wrapper around Roots that falls back to
// [MusicRoot] only when no provider is configured.
func (s *Service) AllRoots(ctx context.Context) []string {
	if s.Roots != nil {
		if rs := s.Roots(ctx); len(rs) > 0 {
			return rs
		}
	}
	return []string{s.MusicRoot}
}

// Outcome reports what happened to a single file.
type Outcome struct {
	Path     string
	TrackID  uuid.UUID
	Inserted bool // true = new track, false = dedup hit
	// Promoted: Inserted by taking over a user's personal upload of the same
	// audio (an admin's shared upload). The row and its id predate this
	// ingest, so whoever undoes "what this upload added" must leave it.
	Promoted bool
	Skipped  bool // true = not a supported audio file, or source file gone
	Err      error
}

// dropIfVanished undoes a fresh insert whose file is gone. A file can go
// while it's being read: an upload cancelled under the watcher's re-ingest of
// it deletes its track and file, and an insert committed after that would
// leave a track with nothing to play. A removal before this check is caught
// here; one after it fires a Remove event that finds the committed row. Only
// for a new row: a promoted one was a user's track before this ingest, and
// undoing that would take restoring its owner and file, so callers must not
// remove a file a promotion may be reading (see the upload handler).
func (s *Service) dropIfVanished(ctx context.Context, path string) bool {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) || s.Library == nil {
		return false
	}
	if err := s.Library.HardDeleteByPath(context.WithoutCancel(ctx), path); err != nil {
		s.log().Warn("removing the track of a file deleted during its ingest failed", "path", path, "err", err)
		return false
	}
	s.log().Info("file deleted during its ingest; its new track removed", "path", path)
	return true
}

// IngestFile parses a single audio file and upserts everything as a global
// (admin) entry — the fsnotify watcher and admin rescan use this path.
// Use IngestFileAs for per-user ingestion.
func (s *Service) IngestFile(ctx context.Context, path string) Outcome {
	return s.IngestFileAs(ctx, path, nil, false)
}

// IngestDownload returns the track link and insertion status for a pin's
// download history. A missing service or failed ingest leaves the file
// unlinked for the next scan. Pass written only for a newly saved file.
func (s *Service) IngestDownload(ctx context.Context, path string, written bool) (*uuid.UUID, bool) {
	if s == nil {
		return nil, false
	}
	out := s.IngestFileAs(ctx, path, nil, written)
	if out.Err != nil || out.TrackID == uuid.Nil {
		return nil, false
	}
	return &out.TrackID, out.Inserted
}

// IngestFileAs ingests a file owned by the given user. Pass nil for global
// (admin-added) ingestion. Safe to call concurrently on different paths.
//
// written says that the server has just written the file itself, such as an
// upload or a download. If the library has its audio already, it is deleted
// again. No other file ever is: a duplicate that turned up on disk may be the
// one that is left once a move to another drive is over, and nothing tells how
// long that takes.
func (s *Service) IngestFileAs(ctx context.Context, path string, ownerID *uuid.UUID, written bool) Outcome {
	return s.ingestFile(ctx, path, ownerID, written, nil)
}

// ingestFile ingests a file. src is what a rescan already read from it, used
// only if the file is still the same one and turns out to be a new track; nil
// reads it here.
func (s *Service) ingestFile(ctx context.Context, path string, ownerID *uuid.UUID, written bool, src *source) Outcome {
	out := Outcome{Path: path}
	if !IsSupported(path) {
		out.Skipped = true
		return out
	}
	if fixed := s.fixInvalidUTF8Path(ctx, path); fixed != path {
		path = fixed
		out.Path = path
	}
	var tx pgx.Tx
	fail := func(err error) Outcome {
		// Recording the error needs its own connection. Release ours first
		// so concurrent failures cannot exhaust the pool.
		if tx != nil {
			_ = tx.Rollback(ctx)
		}
		out.Err = err
		s.recordErr(ctx, path, err)
		return out
	}

	// A failed retry, including an incomplete probe or cover, invalidates a
	// previous success even if the file still looks the same.
	s.aliases.set(path, nil)
	if !dbtext.Valid(path) {
		return fail(fmt.Errorf("file path is not valid UTF-8, rename file %q", dbtext.Clean(path)))
	}
	roots := s.AllRoots(ctx) // before the transaction: it may need a connection too
	stat, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// File is gone (deleted between enumeration and ingest, or a
			// stale debounced event) — don't surface as an error. Its track
			// stays for now: the file may have been moved, and the new one
			// not seen yet. The watcher or the rescan's prune, whichever
			// this came from, removes the track if it doesn't turn up.
			if s.Library != nil {
				if cerr := s.Library.ClearIngestErrorsForPath(ctx, path); cerr != nil {
					s.log().Warn("clearing ingest errors failed", "path", path, "err", cerr)
				}
			}
			out.Skipped = true
			return out
		}
		return fail(err)
	}
	readAhead := src != nil && src.path == path && sameFile(src.stat, stat) && audiofile.SameChangeTime(src.stat, stat)
	if !readAhead {
		src = readSource(ctx, path, stat)
		// Write the cover to storage *before* opening the transaction. A storage
		// Put can be a network or S3 round-trip; doing it mid-transaction pinned a
		// pool connection plus row locks for its duration, so a bulk upload of N
		// files with covers serialized on the pool and could exhaust it.
		src.coverPath, src.coverErr = s.saveCover(ctx, src, normalizeCoverBytes)
	}
	if src.err != nil {
		return fail(src.err)
	}
	md, shaHex := src.md, src.identity.Audio
	info, perr := src.info, src.probeErr
	coverPath, coverErr := src.coverPath, src.coverErr
	if perr != nil && !errors.Is(perr, ErrProbeUnsupported) {
		s.log().Debug("probe failed", "path", path, "err", perr)
	}
	if coverErr != nil {
		s.log().Warn("cover save failed", "path", path, "err", coverErr)
	}
	shaBytes, err := hex.DecodeString(shaHex)
	if err != nil {
		return fail(err)
	}
	var legacy []byte
	if src.identity.File != "" {
		sum := src.identity.LegacyM4A
		if sum == "" {
			if old, err := s.Library.LegacyAudioAt(ctx, path); err != nil {
				return fail(err)
			} else if old {
				if sum, err = legacyAudioSum(ctx, path); err != nil {
					return fail(err)
				}
			}
		}
		if sum != "" {
			if legacy, err = hex.DecodeString(sum); err != nil {
				return fail(err)
			}
		}
		// The stream and complete file were read separately. Never associate
		// two identities if a file changed between reads.
		now, err := os.Stat(path)
		if err != nil || !sameFile(stat, now) || !audiofile.SameChangeTime(stat, now) {
			return fail(errors.New("file changed while reading its audio"))
		}
	}

	tx, err = s.DB.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback(ctx)

	artistIDs := make([]uuid.UUID, 0, len(md.Artists))
	artistRoles := make([]string, 0, len(md.Artists))
	for _, a := range md.Artists {
		id, err := library.UpsertArtist(ctx, tx, a.Name)
		if err != nil {
			return fail(fmt.Errorf("upsert artist %q: %w", a.Name, err))
		}
		artistIDs = append(artistIDs, id)
		artistRoles = append(artistRoles, a.Role)
	}

	var albumID, albumArtistID *uuid.UUID
	if md.Album != "" {
		albumArtistName := md.AlbumArtist
		isCompilation := strings.EqualFold(albumArtistName, "Various Artists")
		if albumArtistName != "" && !isCompilation {
			aid, err := library.UpsertArtist(ctx, tx, albumArtistName)
			if err != nil {
				return fail(fmt.Errorf("upsert album artist: %w", err))
			}
			albumArtistID = &aid
		}
		// If a track's primary artist differs from the album artist, still
		// link the album to the album artist; only flag compilation when
		// the album artist is missing or literally "Various Artists".
		if albumArtistName == "" && len(artistIDs) > 0 {
			isCompilation = true
		}

		aid, err := library.UpsertAlbum(ctx, tx, md.Album, albumArtistID, md.Year, isCompilation, coverPath, ownerID)
		if err != nil {
			return fail(fmt.Errorf("upsert album: %w", err))
		}
		albumID = &aid
	}

	// Performers only, as the stored ranking counts them.
	performers := 0
	for _, role := range artistRoles {
		if role != "composer" {
			performers++
		}
	}
	trackInsert := library.TrackInsert{
		OwnerID:     ownerID,
		AlbumID:     albumID,
		DurationMS:  info.DurationMS,
		FilePath:    path,
		FileSize:    stat.Size(),
		Format:      md.Format,
		Bitrate:     info.Bitrate,
		BitDepth:    info.BitDepth,
		SampleRate:  info.SampleRate,
		Channels:    info.Channels,
		AudioSHA256: shaBytes,
		Fingerprint: &library.IngestFingerprint{Size: stat.Size(), MTimeNS: stat.ModTime().UnixNano()},
		Full: library.Fullness{
			HasArtists: performers > 0,
			HasAlbum:   albumID != nil && !library.IsCatchAll(md.Album, albumArtistID, performers),
		},
		ArtistIDs: artistIDs,
	}
	setTags(&trackInsert, md)
	if ownerID == nil {
		trackInsert.Deleted = s.deleted.Load()
		trackInsert.TakeOver = written
	}
	if src.identity.File != "" {
		if err := trackInsert.ResolveAudio(ctx, tx, src.identity, legacy); err != nil {
			return fail(err)
		}
		shaBytes = trackInsert.AudioSHA256
		shaHex = hex.EncodeToString(shaBytes)
	}
	trackID, inserted, replacedPath, err := library.InsertTrack(ctx, tx, trackInsert)
	if err != nil {
		return fail(fmt.Errorf("insert track: %w", err))
	}

	// When the library already has this audio, one of the two files is removed
	// below. That must not rest on what a rescan read a while ago: where change
	// times aren't kept, the file may have been overwritten since unnoticed.
	reread := func() Outcome {
		tx.Rollback(ctx)
		return s.ingestFile(ctx, path, ownerID, written, nil)
	}

	// dropPath is the copy the track doesn't need: normally the incoming
	// duplicate, but the old canonical file when the duplicate replaces it,
	// and none when the duplicate only lends its tags.
	canonicalPath, dropPath := "", path
	adopted := false
	retagged := false // took tags that changed in a file it had already
	movedFrom, ownFile := "", ownFileThere
	var original os.FileInfo
	if inserted && len(artistIDs) > 0 {
		if err := library.LinkTrackArtists(ctx, tx, trackID, artistIDs, artistRoles); err != nil {
			return fail(fmt.Errorf("link artists: %w", err))
		}
	}

	if !inserted {
		var canonicalOwner *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT file_path, owner_id FROM tracks WHERE id = $1`, trackID).Scan(&canonicalPath, &canonicalOwner); err != nil {
			return fail(fmt.Errorf("lookup canonical track path: %w", err))
		}
		if readAhead && !sameCleanPath(canonicalPath, path) {
			return reread()
		}
		// A dedup hit folded this file into an existing track. If its tags
		// identify the track better (an untagged original arrived first),
		// it becomes the canonical file and the old metadata the alias.
		// Otherwise keep the dupe's filename / title / artists / album
		// searchable by recording them as an alias. Aliases are shown to
		// everyone who can see the track, so a personal upload only touches
		// its owner's own track — never a global one.
		own := ownerID == nil || (canonicalOwner != nil && *canonicalOwner == *ownerID)
		var ferr error
		if !sameCleanPath(canonicalPath, path) {
			ownFile, original, ferr = s.findOwnFile(ctx, tx, roots, trackID, canonicalPath, shaHex)
			if ferr == nil && own && ownFile == ownFileMoved && unchangedSince(path, stat) {
				// This is the track's file under its new name. From here on
				// it is handled as the track's own file, ingested again.
				retagged, ferr = library.MoveTrack(ctx, tx, trackID, trackInsert)
				movedFrom, canonicalPath = canonicalPath, path
			}
		} else if own && unchangedSince(path, stat) {
			// The track's own file again, maybe with other tags.
			retagged, ferr = library.MoveTrack(ctx, tx, trackID, trackInsert)
		}
		if ferr != nil {
			return fail(fmt.Errorf("follow moved file: %w", ferr))
		}
		if own {
			// Only a file still as it was read may replace the canonical
			// one, whose copy is then removed. A managed copy under the
			// primary root isn't traded for one in a read-only root, which
			// may be unmounted or removed: that copy only lends its tags.
			oldPath := ""
			if unchangedSince(path, stat) {
				keepFile := s.inPrimaryRoot(canonicalPath) && !s.inPrimaryRoot(path)
				var aerr error
				oldPath, adopted, aerr = library.AdoptDuplicate(ctx, tx, trackID,
					trackInsert.Full, trackInsert, artistIDs, artistRoles, keepFile)
				if aerr != nil {
					return fail(fmt.Errorf("adopt duplicate: %w", aerr))
				}
			}
			// A duplicate's ISRC still identifies the track's audio, if the
			// file is still the one whose tags and audio were read.
			if unchangedSince(path, stat) {
				if err := library.FillTrackISRC(ctx, tx, trackID, md.ISRC); err != nil {
					return fail(fmt.Errorf("fill isrc: %w", err))
				}
			}
			if !adopted && !sameCleanPath(canonicalPath, path) && unchangedSince(path, stat) {
				var err error
				if retagged, err = library.FollowCopy(ctx, tx, trackID, trackInsert); err != nil {
					return fail(fmt.Errorf("follow duplicate: %w", err))
				}
			}
			if adopted {
				// oldPath is "" when the track kept its own file.
				canonicalPath, dropPath = path, oldPath
			} else if err := library.RecordAlias(ctx, tx, trackID, library.AliasInput{
				FilePath:    path,
				Title:       md.Title,
				ArtistNames: joinArtistNames(md.Artists),
				AlbumTitle:  md.Album,
			}); err != nil {
				return fail(fmt.Errorf("record alias: %w", err))
			}
		}
		// Backfill audio info on the canonical row if it's still missing
		// (e.g. the row was first written before native probing landed).
		if err := library.UpdateTrackAudioInfoIfMissing(ctx, tx, trackID,
			info.DurationMS, info.Bitrate, info.SampleRate, info.Channels, info.BitDepth); err != nil {
			return fail(fmt.Errorf("backfill audio info: %w", err))
		}
	}

	var fingerprint *library.IngestFingerprint
	if ownerID == nil {
		// Do not remember an incomplete probe/cover or a file replaced while
		// reading it. A later rescan must retry these even without a new mtime.
		if perr == nil && coverErr == nil && info.DurationMS > 0 && unchangedSince(path, stat) {
			fingerprint = trackInsert.Fingerprint
		}
		if err := library.SetIngestFingerprint(ctx, tx, trackID, path, fingerprint); err != nil {
			return fail(fmt.Errorf("record ingest fingerprint: %w", err))
		}
	}

	if src.identity.File != "" {
		if err := library.RememberFileAudio(ctx, tx, trackID, src.identity, shaBytes); err != nil {
			return fail(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	if inserted && replacedPath == "" && s.dropIfVanished(ctx, path) {
		out.Skipped = true
		return out
	}

	switch {
	case !written:
		// Only remember copies where we can also check for in-place edits
		// that preserved the size and mtime (audiofile.SameChangeTime).
		if runtime.GOOS == "linux" && fingerprint != nil && original != nil && !adopted {
			s.aliases.set(path, &knownAlias{
				IngestedAlias: library.IngestedAlias{
					TrackID: trackID, OriginalPath: canonicalPath, AudioSHA256: shaBytes,
					Full: trackInsert.Full, HasISRC: md.ISRC != "",
				},
				original: original, copy: stat,
			})
		}
	case inserted:
		// A personal upload was promoted to global and now points at this
		// file; its old copy under .users/ is redundant.
		s.removeDuplicate(ctx, replacedPath, path, trackID, shaHex)
	case adopted && ownerID == nil:
		// The replaced copy stays, as an alias: it may not be the server's.
	case movedFrom != "", !adopted && ownFile != ownFileThere:
		// Kept: it's the track's only file, as far as can be told.
	case !adopted && ownerID == nil && !s.inPrimaryRoot(canonicalPath):
		// Kept, though the track plays another copy: that one is in a
		// read-only root, which may be unmounted or removed.
	default:
		s.removeDuplicate(ctx, dropPath, canonicalPath, trackID, shaHex)
	}

	out.TrackID = trackID
	out.Inserted = inserted
	out.Promoted = replacedPath != ""
	// Successful ingest clears any stale failure rows for this path so the
	// errors list doesn't stay inflated after a fix (or a retry after a
	// transient glitch).
	if s.Library != nil {
		if cerr := s.Library.ClearIngestErrorsForPath(ctx, path); cerr != nil {
			s.log().Warn("clearing ingest errors failed", "path", path, "err", cerr)
		}
	}
	switch {
	case inserted:
		s.log().Info("ingested", "path", path, "track", trackID, "title", md.Title)
	case retagged && movedFrom == "":
		s.log().Info("tags changed in the file, now shown", "path", path, "track", trackID, "title", md.Title)
	case movedFrom != "":
		s.log().Info("file moved, its track follows", "path", path, "from", movedFrom, "track", trackID)
	case adopted && dropPath == "":
		s.log().Info("dedup hit has fuller metadata, now shown; both files kept", "path", path, "track", trackID, "title", md.Title)
	case adopted:
		s.log().Info("dedup hit has fuller metadata, now canonical", "path", path, "replaced", dropPath, "track", trackID, "title", md.Title)
	default:
		s.log().Debug("dedup hit", "path", path, "track", trackID)
	}
	return out
}

// removeDuplicate unlinks one of two files with the same audio, which the
// server wrote itself, once the transaction that lets the track play the other
// one is through. That one, kept, is read again right before: it may have
// been replaced or gone away since.
func (s *Service) removeDuplicate(ctx context.Context, duplicate, kept string, trackID uuid.UUID, audio string) {
	// Only the primary root is ours to delete from. Admin-added roots are
	// read-only scan locations and may point at backups or other trees the
	// operator never meant Lumen to modify, so duplicates there stay on disk.
	if duplicate == "" || sameCleanPath(duplicate, kept) || !s.inPrimaryRoot(duplicate) {
		return
	}
	log := s.log().With("path", duplicate, "kept", kept, "track", trackID)
	dup, err := os.Lstat(duplicate)
	if err != nil || !dup.Mode().IsRegular() {
		log.Warn("duplicate file left in place: it is no regular file", "err", err)
		return
	}
	other, err := os.Stat(kept)
	if err != nil || !other.Mode().IsRegular() {
		log.Warn("duplicate file left in place: the other one is no regular file", "err", err)
		return
	}
	for _, path := range []string{duplicate, kept} {
		if sum, err := library.FileAudio(ctx, s.DB, path); err != nil || sum != audio {
			log.Warn("duplicate file left in place: one of the two no longer holds the track's audio", "changed", path, "err", err)
			return
		}
	}
	if !unchangedSince(duplicate, dup) || !unchangedSince(kept, other) {
		log.Warn("duplicate file left in place: one of the two was replaced just now")
		return
	}
	// One file can have two names: a link, a folder mounted twice, a drive
	// that ignores case. When a network share is mounted twice, only the size
	// and the time tell.
	if os.SameFile(dup, other) || dup.Size() == other.Size() && dup.ModTime().Equal(other.ModTime()) {
		return
	}
	if err := os.Remove(duplicate); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warn("removing a duplicate file failed", "err", err)
		return
	}
	log.Info("duplicate file removed")
}

// inPrimaryRoot reports whether p lies under the primary music root, the only
// root ingest removes files from.
func (s *Service) inPrimaryRoot(p string) bool {
	if strings.TrimSpace(s.MusicRoot) == "" || p == "" {
		return false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	in, _ := pathsafe.WithinRoot(s.MusicRoot, abs)
	return in
}

// unchangedSince reports whether path is still the file before described: the
// same file, size and modification time, as the rescan fingerprint assumes.
func unchangedSince(path string, before os.FileInfo) bool {
	after, err := os.Stat(path)
	return err == nil && sameFile(before, after)
}

func sameFile(before, after os.FileInfo) bool {
	return os.SameFile(before, after) &&
		before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func sameCleanPath(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// saveCover writes embedded cover art to the storage backend under
// covers/<sha>.jpg. Returns a storage key suitable for streaming back.
func (s *Service) saveCover(ctx context.Context, src *source, normalize normalizeFunc) (string, error) {
	if src.err != nil || src.md.Album == "" {
		return "", nil
	}
	return s.storeCover(ctx, src.md.Picture, normalize)
}

// CoverDecodeError distinguishes an unreadable cover from a storage failure.
type CoverDecodeError struct{ Err error }

func (e *CoverDecodeError) Error() string { return e.Err.Error() }
func (e *CoverDecodeError) Unwrap() error { return e.Err }

// StoreCoverImage normalizes raw image bytes (decode → resize → re-encode as
// JPEG) and writes them to the storage backend under covers/<sha>.jpg,
// returning the storage key. Bytes that don't decode as an image are rejected:
// storing them verbatim let a personal upload park an arbitrarily large blob
// in covers/ that the upload quota never counts. Exported so HTTP handlers can
// let admins replace album artwork with an uploaded image. Returns "" for
// empty input.
func (s *Service) StoreCoverImage(ctx context.Context, data []byte) (string, error) {
	return s.storeCover(ctx, data, normalizeCoverBytes)
}

type normalizeFunc func(ctx context.Context, data []byte) ([]byte, error)

func (s *Service) storeCover(ctx context.Context, data []byte, normalize normalizeFunc) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	source := sha256.Sum256(data)
	release, err := s.covers.claim(ctx, source)
	if err != nil {
		return "", fmt.Errorf("cover image: %w", err)
	}
	defer release()
	if key, ok := s.covers.get(source); ok && s.refreshCover(ctx, key) {
		return key, nil
	}
	coverBytes, err := normalize(ctx, data)
	if err != nil {
		return "", fmt.Errorf("cover image: %w", err)
	}
	// Key by SHA of the cover bytes so identical art across an album is shared.
	sum := sha256.Sum256(coverBytes)
	key := coverKey(sum[:])
	// Rewrite even when the key exists: the write refreshes the object's
	// mtime, which is what keeps SweepOrphanCovers from deleting a cover an
	// in-flight ingest is about to reference.
	s.coverMu.RLock()
	_, err = s.Storage.Put(ctx, key, bytes.NewReader(coverBytes), int64(len(coverBytes)), "image/jpeg")
	s.coverMu.RUnlock()
	if err != nil {
		return "", err
	}
	s.covers.add(source, key)
	return key, nil
}

// storedCover is the key of a cover StoreCoverImage saved (see coverKey), some
// of which had other extensions in earlier versions.
var storedCover = regexp.MustCompile(`^covers/[0-9a-f]{32}\.[a-z]+$`)

// SweepOrphanCovers deletes objects under covers/ that no album or playlist
// row references and that were last written more than grace ago. Covers are
// written before the ingest transaction commits and are never removed when a
// track or album goes away, so without this sweep repeated upload/delete
// cycles grow covers/ without bound. It returns the number of objects removed.
// The storage is the music folder, where covers/ may well be someone's folder
// of songs or scans, so only what has the name of a cover is one.
func (s *Service) SweepOrphanCovers(ctx context.Context, grace time.Duration) (int, error) {
	walker, ok := s.Storage.(storage.Walker)
	if !ok || s.DB == nil {
		return 0, nil
	}
	// A personal cover row whose user has no live track left in the album
	// is dead. Deletes remove it, but a personal upload that deduplicates
	// into an existing track still commits the row for the album its tags
	// named, so re-uploading one file under new album tags and art would
	// otherwise pin unlimited covers. The row and its track are written in
	// one ingest transaction, so a committed row without a track is never
	// an in-flight ingest.
	if _, err := s.DB.Exec(ctx, `
		DELETE FROM album_personal_covers pc
		WHERE pc.created_at < $1
		  AND NOT EXISTS (
			SELECT 1 FROM tracks t
			WHERE t.album_id = pc.album_id AND t.owner_id = pc.user_id
			  AND t.deleted_at IS NULL
		)`, time.Now().Add(-grace)); err != nil {
		return 0, err
	}

	referenced := make(map[string]struct{})
	rows, err := s.DB.Query(ctx, `
		SELECT cover_art_path FROM albums WHERE NULLIF(cover_art_path, '') IS NOT NULL
		UNION
		SELECT cover_art_path FROM album_personal_covers
		UNION
		SELECT cover_art_path FROM playlists WHERE NULLIF(cover_art_path, '') IS NOT NULL`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return 0, err
		}
		referenced[key] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	// Thumbnails live at cover-thumbs/<size>/covers/<sha>.jpg whatever the
	// source extension, so they are matched on the extensionless source key.
	referencedThumbs := make(map[string]struct{}, len(referenced))
	for key := range referenced {
		referencedThumbs[strings.TrimSuffix(key, path.Ext(key))] = struct{}{}
	}

	cutoff := time.Now().Add(-grace)
	removed := 0
	// The walk's mtime is only a prefilter. The age is re-read under coverMu
	// so a StoreCoverImage rewrite that landed after the walk saw the file
	// keeps it alive.
	remove := func(key string) {
		s.coverMu.Lock()
		defer s.coverMu.Unlock()
		info, err := s.Storage.Stat(ctx, key)
		if err != nil || info.ModTime.IsZero() || info.ModTime.After(cutoff) {
			return
		}
		if err := s.Storage.Delete(ctx, key); err != nil {
			s.log().Warn("orphan cover removal failed", "key", key, "err", err)
			return
		}
		removed++
	}
	err = walker.Walk(ctx, "covers", func(key string, modTime time.Time) error {
		if _, ok := referenced[key]; !ok && storedCover.MatchString(key) && modTime.Before(cutoff) {
			remove(key)
		}
		return nil
	})
	if err != nil {
		return removed, err
	}
	err = walker.Walk(ctx, "cover-thumbs", func(key string, modTime time.Time) error {
		// cover-thumbs/<size>/<source key without extension>.jpg
		parts := strings.SplitN(key, "/", 3)
		if len(parts) != 3 {
			return nil
		}
		source := strings.TrimSuffix(parts[2], path.Ext(parts[2]))
		if _, ok := referencedThumbs[source]; !ok && storedCover.MatchString(source+".jpg") && modTime.Before(cutoff) {
			remove(key)
		}
		return nil
	})
	return removed, err
}

// normalizeCoverBytes re-encodes a cover as a JPEG scaled to fit
// maxStoredCoverDimension.
func normalizeCoverBytes(ctx context.Context, data []byte) ([]byte, error) {
	dst, err := scaleCover(ctx, data)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: storedCoverJPEGQuality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// scaleCover decodes a cover and scales it to fit maxStoredCoverDimension,
// holding the source raster's share of the decode budget only that long.
func scaleCover(ctx context.Context, data []byte) (*image.RGBA, error) {
	src, release, err := imagesafe.Decode(ctx, bytes.NewReader(data))
	if err != nil {
		return nil, &CoverDecodeError{Err: err}
	}
	defer release()
	bounds := src.Bounds()
	dstW, dstH, _ := imagesafe.FitDimensions(bounds.Dx(), bounds.Dy(), maxStoredCoverDimension)
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, bounds, xdraw.Over, nil)
	return dst, nil
}

func (s *Service) recordErr(ctx context.Context, path string, err error) {
	if s.Library != nil {
		// These rows are the only durable record of why a file failed. A
		// dropped write used to be invisible — the rescan counters reported
		// N errored files while the errors list stayed empty.
		if rerr := s.Library.RecordIngestError(ctx, path, err.Error()); rerr != nil {
			s.log().Error("recording ingest error failed", "path", path, "ingest_err", err, "err", rerr)
		}
	}
	s.log().Warn("ingest error", "path", path, "err", err)
}

// joinArtistNames renders the parsed performers as the display string an
// alias row keeps, first the primary. Composers are left out: the string has
// no roles, and the versions view and the merge repair read it as performers.
func joinArtistNames(refs []ArtistRef) string {
	names := make([]string, 0, len(refs))
	for _, r := range refs {
		if r.Name != "" && r.Role != "composer" {
			names = append(names, r.Name)
		}
	}
	return strings.Join(names, ", ")
}
