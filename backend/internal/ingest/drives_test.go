package ingest

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
)

// unwatch has the watcher miss what happens in dirs.
func (l *watchedLibrary) unwatch(dirs ...string) {
	l.t.Helper()
	l.w.fwMu.Lock()
	defer l.w.fwMu.Unlock()
	for _, dir := range dirs {
		if err := l.w.fw.Remove(dir); err != nil {
			l.t.Fatal(err)
		}
	}
}

// A drive that was unmounted took its songs along, so removing the folder it
// was mounted on says nothing about them.
func TestWatcherKeepsTheSongsOfAnUnmountedDrive(t *testing.T) {
	l := watchLibrary(t)
	nas := filepath.Join(l.primary, "drives", "nas")
	path, id := l.add(l.primary, "drives/nas/song.flac", "Song")
	_, other := l.add(l.primary, "drives/other.flac", "Other")
	l.settle()
	noted, err := l.svc.Library.MusicDrives(l.ctx)
	if err != nil {
		t.Fatal(err)
	}
	noted[nas] = library.MusicDrive{ID: "a drive", Seen: time.Now(), Mount: true}
	if err := l.svc.Library.SaveMusicDrives(l.ctx, noted); err != nil {
		t.Fatal(err)
	}
	l.unwatch(nas) // unmounting takes the song away without an event
	for _, gone := range []string{path, nas, filepath.Dir(nas)} {
		if err := os.RemoveAll(gone); err != nil {
			t.Fatal(err)
		}
		l.settle()
		if got := l.live()[id]; got != path {
			t.Fatalf("without %s the track plays %q, want %q still", gone, got, path)
		}
	}
	if at, ok := l.live()[other]; ok {
		t.Errorf("a deleted song still plays %s", at)
	}
	l.wantLoved(id)
}

// Reading a drive that fails can make files on it seem to be missing.
func TestRescanKeepsTheSongsOfADriveThatFails(t *testing.T) {
	l := watchLibrary(t)
	path, id := l.add(l.extra, "a/song.flac", "Song")
	l.add(l.extra, "b/other.flac", "Other")
	kept, there := l.add(l.primary, "a/song.flac", "Third")
	l.add(l.primary, "b/other.flac", "Fourth")
	l.settle()
	for err, keeps := range map[error]bool{
		syscall.EIO: true, syscall.ESTALE: true, syscall.ENOTCONN: true, syscall.ETIMEDOUT: true,
		// These are about the one folder.
		&fs.PathError{Err: syscall.EACCES}: false, syscall.ENOTDIR: false, syscall.ENOENT: false,
	} {
		drives := findDrives([]string{l.primary, l.extra}, nil)
		drives.failed(filepath.Join(l.extra, "elsewhere"), err)
		if got := drives.of(path).out != ""; got != keeps {
			t.Errorf("%v: the drive counts as failing: %v, want %v", err, got, keeps)
		}
		if out := drives.of(kept).out; out != "" {
			t.Errorf("%v: another drive is %s", err, out)
		}
	}

	l.unwatch(l.primary, l.extra, filepath.Dir(path), filepath.Dir(kept))
	for _, p := range []string{path, kept} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	prune := func(fail error) *RescanProgress {
		t.Helper()
		drives := findDrives([]string{l.primary, l.extra}, nil)
		if fail != nil {
			drives.failed(filepath.Join(l.extra, "b"), fail)
		}
		var now time.Time
		if err := l.pool.QueryRow(l.ctx, `SELECT NOW()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		p := &RescanProgress{}
		if err := l.svc.pruneMissing(l.ctx, []string{l.primary, l.extra}, drives, nil, now, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// a/ is empty now in both roots, but was only looked at in the one.
	p := prune(syscall.EIO)
	live := l.live()
	if live[id] != path || live[there] != kept || p.Pruned.Load() != 0 {
		t.Errorf("library = %v, dropped %d", live, p.Pruned.Load())
	}
	if k := *p.Kept.Load(); len(k) != 2 {
		t.Errorf("reported %v", k)
	}
	for _, p := range []string{path, kept} {
		if err := os.Remove(filepath.Dir(p)); err != nil {
			t.Fatal(err)
		}
	}
	prune(syscall.EIO)
	if live := l.live(); live[id] != path || live[there] != "" {
		t.Errorf("library = %v, want only the song on the drive that works to be gone", live)
	}
	prune(nil)
	if live := l.live(); live[id] != "" {
		t.Errorf("library = %v, want the other one gone as well", live)
	}
	l.wantLoved(id)
}

// What takes the place of a drive that can't be told by its ID.
func TestRecognizingADriveByItsSongs(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	last := library.MusicDrive{ID: "another", Seen: now}
	for _, tc := range []struct {
		name    string
		last    library.MusicDrive
		noID    bool
		there   int // of ten songs
		added   int // since the drive was last seen
		started time.Duration
		want    bool
	}{
		{name: "never seen, half there", there: 5, want: true},
		{name: "never seen, less there", there: 4},
		{name: "never seen, less there but more added since the rescan started", there: 4, added: 20, started: time.Second},
		{name: "another ID, half there", last: last, there: 5, want: true},
		{name: "another ID, less there but more added", last: last, there: 4, added: 20},
		{name: "another ID, none known", last: library.MusicDrive{ID: "another", Seen: now.Add(-time.Hour)}, there: 10},
		{name: "no IDs, half there", last: library.MusicDrive{Seen: now}, noID: true, there: 5, want: true},
		{name: "no IDs, less there", last: library.MusicDrive{Seen: now}, noID: true, there: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drives := findDrives([]string{dir}, map[string]library.MusicDrive{dir: tc.last})
			if tc.noID {
				drives[0].id = ""
			}
			var files []library.LiveFile
			absent := map[string]bool{}
			for i := range 10 + tc.added {
				f := library.LiveFile{Path: filepath.Join(dir, uuid.NewString()), Added: now.Add(-time.Minute)}
				if i >= 10 {
					f.Added = now.Add(time.Minute)
				}
				absent[f.Path] = i >= tc.there && i < 10
				files = append(files, f)
			}
			if tc.started == 0 {
				tc.started = time.Hour
			}
			drives.countSongs(files, absent, now.Add(tc.started))
			if got := drives[0].recognized(); got != tc.want {
				t.Errorf("recognized: %v, want %v with %d of %d there", got, tc.want, drives[0].left, drives[0].songs)
			}
		})
	}
}

// Songs on a drive inside another one say nothing about the outer one.
func TestSongsCountForTheirOwnDriveOnly(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "a", "nas")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	drives := findDrives([]string{outer, inner}, nil)
	gone, there := filepath.Join(outer, "a", "gone.flac"), filepath.Join(inner, "b", "there.flac")
	left := drives.countSongs([]library.LiveFile{{Path: gone}, {Path: there}}, map[string]bool{gone: true}, time.Now())
	if len(left) != 2 || left[inner] != there || left[filepath.Dir(there)] != there {
		t.Errorf("folders with songs left: %v", left)
	}
	for _, d := range drives {
		if want := map[string]int{outer: 0, inner: 1}[d.dir]; d.songs != 1 || d.left != want {
			t.Errorf("%s has %d of %d songs, want %d of 1", d.dir, d.left, d.songs, want)
		}
	}
	if folder, song := drives.of(gone).emptied(gone, left); folder != outer || song != "" {
		t.Errorf("the emptied folder is %q, with %q left", folder, song)
	}
}
