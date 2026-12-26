package ingest

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/pathsafe"
)

// Without its drive, a folder looks like one whose songs were all deleted: it
// is gone, empty, or holds only what was saved there since. So a rescan takes
// missing files out of the library only when their drive is there, which it
// tells by what the drive looked like the last time and by the songs left.

// KeptFolder is a folder whose missing files a rescan left in the library.
type KeptFolder struct {
	Folder string `json:"folder"`
	Tracks int    `json:"tracks"`
	Reason string `json:"reason"`
}

const (
	KeptAway       = "away"       // the drive at the folder doesn't seem to be there
	KeptEmpty      = "empty"      // the folder has none of its songs left, so a drive may be missing from it
	KeptUnreadable = "unreadable" // the folder couldn't be read, so its files may well be there
)

// scanDrive is a music root, or a folder below one that something is or was
// mounted on, as a rescan sees it.
type scanDrive struct {
	dir, prefix   string
	root, mounted bool
	id            string // driveID when the rescan started
	last          library.MusicDrive
	out           string // why nothing on it can be said to be gone
	// The songs known to have been on it, and how many of them are there.
	songs, left int
}

// scanDrives are a rescan's drives, inner ones before those around them.
type scanDrives []*scanDrive

// findDrives lists the drives of roots. noted is what earlier rescans have
// noted down.
func findDrives(roots []string, noted map[string]library.MusicDrive) scanDrives {
	found := map[string]*scanDrive{}
	drive := func(dir string) *scanDrive {
		if found[dir] == nil {
			found[dir] = &scanDrive{dir: dir, prefix: folderPrefix(dir), last: noted[dir]}
		}
		return found[dir]
	}
	for _, root := range roots {
		drive(filepath.Clean(root)).root = true
		for _, dir := range mountsBelow(root) {
			drive(dir).mounted = true
		}
	}
	for dir, d := range noted {
		if d.Mount && pathsafe.WithinAnyRoot(roots, dir) {
			drive(dir)
		}
	}
	out := make(scanDrives, 0, len(found))
	for _, d := range found {
		var err error
		if d.id, err = driveID(d.dir); errors.Is(err, fs.ErrNotExist) {
			d.out = KeptAway
		} else if err != nil {
			d.out = KeptUnreadable
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b *scanDrive) int { return cmp.Compare(len(b.dir), len(a.dir)) })
	return out
}

// of returns the drive that path, which is in one of the roots, is on.
func (drives scanDrives) of(path string) *scanDrive {
	for _, d := range drives {
		if path == d.dir || strings.HasPrefix(path, d.prefix) {
			return d
		}
	}
	return &scanDrive{out: KeptAway}
}

// failed notes that reading path failed. Unless that is about path alone, the
// same may be why other files on its drive seem to be missing.
func (drives scanDrives) failed(path string, err error) {
	d := drives.of(path)
	switch {
	case errors.Is(err, fs.ErrPermission), errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR),
		errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENAMETOOLONG):
	default:
		d.out = KeptUnreadable
	}
}

// unchanged reports whether the drive is the one the rescan started with.
func (d *scanDrive) unchanged() bool {
	id, err := driveID(d.dir)
	return err == nil && id == d.id
}

// isOut reports whether missing files say nothing about what is on the drive,
// for the reason in d.out.
func (d *scanDrive) isOut() bool {
	if d.out == "" && !d.recognized() {
		d.out = KeptAway
	}
	return d.out != ""
}

// recognized reports whether what is there is the drive of the last time: it
// has the same ID or, as that of some changes with a restart and a new drive
// can take over its songs, at least half of those known to have been on it.
func (d *scanDrive) recognized() bool {
	return d.id != "" && d.id == d.last.ID || d.left > 0 && 2*d.left >= d.songs
}

// countSongs counts the songs on each drive, where files are the library's and
// those in absent are missing. It returns one that is there for each folder
// that has any left, in itself or below it on the same drive. Files added
// since the rescan started are left out, and for what was on a drive also
// those added since it was last there: they may have been saved to its folder
// while it was away.
func (drives scanDrives) countSongs(files []library.LiveFile, absent map[string]bool, started time.Time) (left map[string]string) {
	left = map[string]string{}
	for _, f := range files {
		if f.Added.After(started) {
			continue
		}
		d := drives.of(f.Path)
		if d.last.Seen.IsZero() || !f.Added.After(d.last.Seen) {
			d.songs++
			if !absent[f.Path] {
				d.left++
			}
		}
		if absent[f.Path] {
			continue
		}
		for dir := filepath.Dir(f.Path); left[dir] == ""; dir = filepath.Dir(dir) {
			left[dir] = f.Path
			if dir == d.dir {
				break
			}
		}
	}
	return left
}

// emptied returns the outermost folder on d that a missing file was in and
// that has none of its songs left, though it is still there itself. If there
// is none, song is one that is left in the innermost folder still there.
func (d *scanDrive) emptied(file string, left map[string]string) (folder, song string) {
	dir := filepath.Dir(file)
	for dir != d.dir {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		dir = filepath.Dir(dir)
	}
	if song = left[dir]; song != "" {
		return "", song
	}
	for dir != d.dir && left[filepath.Dir(dir)] == "" {
		dir = filepath.Dir(dir)
	}
	return dir, ""
}

// lockedFolder returns the folder whose permissions keep file from being found.
func lockedFolder(file string) string {
	dir := filepath.Dir(file)
	for dir != filepath.Dir(dir) {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrPermission) {
			break
		}
		dir = filepath.Dir(dir)
	}
	return dir
}

// noteDown updates noted for the next rescan with the drives that are there.
func (drives scanDrives) noteDown(noted map[string]library.MusicDrive, now time.Time) {
	for _, d := range drives {
		switch {
		case d.out != "" || !d.unchanged():
		case d.root || d.mounted:
			noted[d.dir] = library.MusicDrive{ID: d.id, Seen: now, Mount: d.mounted}
		default:
			delete(noted, d.dir) // an ordinary folder by now
		}
	}
}

// hadDrive returns a function that reports whether a drive was mounted at or
// below a folder that is gone when the library was last rescanned.
func (s *Service) hadDrive(ctx context.Context) func(folder string) bool {
	noted := sync.OnceValue(func() map[string]library.MusicDrive {
		noted, err := s.Library.MusicDrives(ctx)
		if err != nil {
			s.log().Warn("loading the music drives failed", "err", err)
		}
		return noted
	})
	return func(folder string) bool {
		for dir, d := range noted() {
			if in, err := pathsafe.WithinRoot(folder, dir); d.Mount && in && err == nil {
				return true
			}
		}
		return false
	}
}

// folderPrefix is what the paths of everything in dir start with.
func folderPrefix(dir string) string {
	return strings.TrimSuffix(filepath.Clean(dir), string(os.PathSeparator)) + string(os.PathSeparator)
}
