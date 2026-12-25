package ingest

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/pathsafe"
)

// ownFile is what became of a track's own file by the time another one with
// the same audio turns up.
type ownFile int

const (
	ownFileThere   ownFile = iota // still holds the track's audio
	ownFileMoved                  // gone, taken over by another song, or outside every root
	ownFileUnknown                // unreadable, or its folder may only be unmounted
)

// findOwnFile looks for a track's own file at path. audio is the track's audio
// hash; roots are the music roots, passed in because loading them may need a
// database connection and q holds one.
func (s *Service) findOwnFile(ctx context.Context, q pgx.Tx, roots []string, trackID uuid.UUID, path, audio string) (ownFile, error) {
	if !pathsafe.WithinAnyRoot(roots, path) {
		// The root was removed or is reachable by another name now. Nothing is
		// played from there, whether the file still exists or not.
		return ownFileMoved, nil
	}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		if s.gone.has(path) || !mayBeUnmounted(roots, path) {
			return ownFileMoved, nil
		}
		return ownFileUnknown, nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ownFileUnknown, nil
	}
	// A path that still exists isn't enough: when files swap names, or an
	// album is renumbered, it holds the audio of another track.
	fingerprint, err := library.TrackFingerprint(ctx, q, trackID)
	if err != nil {
		return ownFileUnknown, err
	}
	if fingerprint != nil && info.Size() == fingerprint.Size && info.ModTime().UnixNano() == fingerprint.MTimeNS {
		return ownFileThere, nil
	}
	switch sum, err := AudioSHA256(ctx, path); {
	case err != nil:
		return ownFileUnknown, nil
	case sum == audio:
		return ownFileThere, nil
	}
	return ownFileMoved, nil
}

// mayBeUnmounted reports whether a missing file may be there again once its
// drive is: its music root is missing, can't be read, or is as empty as the
// folder a drive gets mounted on. A rescan settles the last one when it prunes.
func mayBeUnmounted(roots []string, path string) bool {
	root := ""
	for _, r := range roots {
		if in, err := pathsafe.WithinRoot(r, path); err != nil || !in {
			continue
		}
		if inner, err := pathsafe.WithinRoot(root, r); root == "" || (err == nil && inner) {
			root = r
		}
	}
	dir, err := os.Open(root)
	if err != nil {
		return true
	}
	defer dir.Close()
	_, err = dir.Readdirnames(1)
	return err != nil
}

// goneFiles are files and folders known to be gone, not merely out of reach:
// the watcher saw them go, or a rescan is pruning them.
type goneFiles struct {
	mu    sync.RWMutex
	paths map[string]int
}

func (g *goneFiles) add(path string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paths == nil {
		g.paths = map[string]int{}
	}
	g.paths[filepath.Clean(path)]++
}

func (g *goneFiles) remove(path string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	path = filepath.Clean(path)
	if g.paths[path]--; g.paths[path] <= 0 {
		delete(g.paths, path)
	}
}

// has reports whether path or a folder it was in is known to be gone.
func (g *goneFiles) has(path string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for path = filepath.Clean(path); len(g.paths) > 0; path = filepath.Dir(path) {
		if g.paths[path] > 0 {
			return true
		}
		if path == filepath.Dir(path) {
			break
		}
	}
	return false
}

// playOtherCopies gives the tracks whose own file is one of paths, or in one
// of folders, another copy of it as their file where there is one on disk. A
// file moved to another drive is copied first: by the time the original goes,
// the new file is already known, as a duplicate. The caller has marked them
// all gone.
func (s *Service) playOtherCopies(ctx context.Context, paths, folders []string) {
	copies, err := s.Library.OtherCopies(ctx, paths, folders)
	if err != nil {
		s.log().Warn("looking for other copies of missing files failed", "err", err)
		return
	}
	roots := s.AllRoots(ctx)
	var done uuid.UUID
	for _, c := range copies {
		if ctx.Err() != nil {
			return
		}
		if c.TrackID == done || !isSupportedRegularFile(c.Path) || !pathsafe.WithinAnyRoot(roots, c.Path) {
			continue
		}
		s.IngestFile(ctx, c.Path)
		if ok, err := s.Library.TrackHasFilePath(ctx, c.TrackID, c.Path); err == nil && ok {
			done = c.TrackID
		}
	}
}

// dropMissing is what the watcher does about paths it saw go once the files
// that appeared since are ingested. Tracks whose file was moved follow it by
// then and are no longer at these paths; the others are soft-deleted.
func (s *Service) dropMissing(ctx context.Context, paths []string) {
	var gone, back, files, folders []string
	hadDrive := s.hadDrive(ctx)
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			back = append(back, p)
			continue
		}
		if !IsSupported(p) && hadDrive(p) {
			continue // that went first, with its songs
		}
		gone = append(gone, p)
		if IsSupported(p) {
			files = append(files, p)
		} else if prefix := deletedTreePrefix(p); prefix != "" {
			folders = append(folders, prefix)
		}
	}
	if len(gone) > 0 {
		s.playOtherCopies(ctx, files, folders)
	}
	for _, p := range gone {
		if ctx.Err() != nil {
			return
		}
		if IsSupported(p) {
			if err := s.Library.SoftDeleteByPath(ctx, p); err != nil {
				s.log().Warn("fsnotify soft delete failed", "path", p, "err", err)
			}
		}
		if prefix := deletedTreePrefix(p); prefix != "" {
			if _, err := s.Library.SoftDeleteTracksUnderPath(ctx, prefix); err != nil {
				s.log().Warn("fsnotify subtree soft delete failed", "path", p, "err", err)
			}
		}
	}
	for _, p := range back {
		s.dropReplaced(ctx, p)
	}
}

// dropReplaced soft-deletes the tracks at or in path, which went and came
// back, whose file did not come back with it: it is missing, or other audio
// is there now.
func (s *Service) dropReplaced(ctx context.Context, path string) {
	files, err := s.Library.TrackFilesAt(ctx, path, deletedTreePrefix(path))
	if err != nil {
		s.log().Warn("checking a replaced file failed", "path", path, "err", err)
		return
	}
	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		var audio []byte
		if info, err := os.Stat(f.Path); err == nil {
			if f.Fingerprint != nil && info.Size() == f.Fingerprint.Size && info.ModTime().UnixNano() == f.Fingerprint.MTimeNS {
				continue
			}
			if sum, err := AudioSHA256(ctx, f.Path); err == nil {
				audio, _ = hex.DecodeString(sum)
			}
		}
		if err := s.Library.SoftDeleteReplaced(ctx, f.Path, audio); err != nil {
			s.log().Warn("soft delete of a replaced file failed", "path", f.Path, "err", err)
		}
	}
}
