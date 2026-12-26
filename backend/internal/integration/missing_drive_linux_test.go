package integration

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
)

// inMountNamespace reports whether the test can mount drives. If not, it runs
// the test again in a user and mount namespace of its own, where it can and
// nobody else sees them.
func inMountNamespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv(mountTest) != "" {
		return true
	}
	if os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL") == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), mountTest+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if strings.Contains(string(out), noMounts) || cmd.ProcessState == nil {
		t.Skipf("can't mount anything here: %v", err)
	}
	if err != nil {
		t.Error(err)
	} else if strings.Contains("\n"+string(out), "\n--- SKIP: "+t.Name()+" ") {
		t.Skip("skipped in the namespace")
	}
	return false
}

const noMounts = "mounting isn't allowed"

// drive is a file system of its own that gets mounted at a folder.
type drive struct {
	t      *testing.T
	fs, at string
}

func newDrive(t *testing.T, at string) *drive {
	t.Helper()
	d := &drive{t: t, fs: t.TempDir(), at: at}
	if err := syscall.Mount("none", d.fs, "tmpfs", 0, ""); err != nil {
		t.Skip(noMounts, err)
	}
	t.Cleanup(func() {
		syscall.Unmount(d.at, syscall.MNT_DETACH)
		syscall.Unmount(d.fs, syscall.MNT_DETACH)
	})
	d.mount()
	return d
}

func (d *drive) mount() {
	d.t.Helper()
	if err := os.MkdirAll(d.at, 0o700); err != nil {
		d.t.Fatal(err)
	}
	if err := syscall.Mount(d.fs, d.at, "", syscall.MS_BIND, ""); err != nil {
		d.t.Fatal(err)
	}
}

func (d *drive) unmount() {
	d.t.Helper()
	if err := syscall.Unmount(d.at, 0); err != nil {
		d.t.Fatal(err)
	}
}

// Where a drive can be: it is a root, the primary one included, or below one.
var driveFolders = map[string]func(m *movedLibrary) string{
	"the primary root": func(m *movedLibrary) string { return m.primary },
	"another root":     func(m *movedLibrary) string { return m.extra },
	"a subfolder":      func(m *movedLibrary) string { return filepath.Join(m.primary, "nas") },
}

// However often the library is rescanned while a drive is away, and whatever
// its folder holds in the meantime, its tracks stay and nothing is lost.
func TestRescanKeepsTracksWhileTheirDriveIsAway(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	for where, at := range driveFolders {
		for _, tc := range []struct {
			name string
			// before runs with the drive not yet mounted for the first time,
			// away once it is unmounted.
			before, away func(m *movedLibrary, dir string)
			// unseen: no rescan has seen the drive when it goes away.
			unseen bool
		}{
			{name: "its folder is empty"},
			{name: "its folder is empty, and no rescan saw it before", unseen: true},
			{name: "its folder is gone too", away: func(m *movedLibrary, dir string) { m.remove(dir) }},
			{name: "its folder holds other files", away: func(m *movedLibrary, dir string) {
				m.write(dir, "new.flac", "New")
				if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("Not mounted!"), 0o600); err != nil {
					m.t.Fatal(err)
				}
			}},
			{name: "more songs than it had are saved to its folder", away: func(m *movedLibrary, dir string) { m.addSongs(dir, "New", 12) }},
			{name: "its folder holds old copies of some of its songs", before: func(m *movedLibrary, dir string) {
				for i := range 2 {
					m.write(dir, fmt.Sprintf("Away 0/%d.flac", i), fmt.Sprintf("Away %d", i))
				}
			}},
			{name: "its folder can't be read", away: func(m *movedLibrary, dir string) { m.breakDrive(dir) }},
		} {
			t.Run(where+"/"+tc.name, func(t *testing.T) {
				m := newMovedLibrary(t)
				dir := at(m)
				if tc.before != nil {
					tc.before(m, dir)
				}
				d := newDrive(t, dir)
				other := m.primary
				if dir == m.primary {
					other = m.extra
				}
				there, away := m.addSongs(other, "There", 3), m.addSongs(dir, "Away", 10)
				if !tc.unseen {
					m.rescan()
				}
				d.unmount()
				if tc.away != nil {
					tc.away(m, dir)
				}
				for range 3 {
					p := m.rescan()
					m.wantAll(there)
					m.wantAll(away)
					n := 0
					for _, k := range kept(p) {
						n += k.Tracks
					}
					if n < 8 || n > 10 { // two may have an old copy
						t.Errorf("reported %v", kept(p))
					}
				}
				syscall.Unmount(dir, 0) // a broken drive
				d.mount()
				if got := kept(m.rescan()); got != nil {
					t.Errorf("reported %v with everything there", got)
				}
				m.wantAll(there)
				m.wantAll(away)
				for path := range away {
					if _, err := os.Stat(path); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
}

// breakDrive mounts something at dir that fails to be read, like a network
// share whose server went away.
func (m *movedLibrary) breakDrive(dir string) {
	m.t.Helper()
	dev, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		m.t.Skip(err)
	}
	defer dev.Close()
	if err := syscall.Mount("broken", dir, "fuse", 0, fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0", dev.Fd())); errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENODEV) {
		m.t.Skip(err) // EPERM, or EACCES on GitHub's runners
	} else if err != nil {
		m.t.Fatal(err)
	}
}

// A drive that goes away while the library is being scanned.
func TestRescanKeepsTracksWhenTheirDriveGoesAwayMeanwhile(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	for where, at := range driveFolders {
		t.Run(where+"/before its folder is read", func(t *testing.T) {
			m := newMovedLibrary(t)
			dir := at(m)
			d := newDrive(t, dir)
			away := m.addSongs(dir, "Away", 4)
			m.rescan()
			if dir == m.primary { // read it last
				m.roots = []string{m.extra, m.primary}
				m.write(m.extra, "new.flac", "New")
			} else {
				m.write(m.primary, "a new one.flac", "New")
			}
			m.unmountAt(d, 2) // the first new file
			m.rescan()
			m.wantAll(away)
			d.mount()
			m.rescan()
			m.wantAll(away)
		})
		t.Run(where+"/before a deleted song is dropped", func(t *testing.T) {
			m := newMovedLibrary(t)
			dir := at(m)
			m.write(dir, "Away 0/1.flac", "Away 1") // an old copy, in the folder below the drive
			d := newDrive(t, dir)
			away := m.addSongs(dir, "Away", 4)
			m.rescan()
			deleted := filepath.Join(dir, "Away 0", "0.flac")
			m.remove(deleted)
			m.unmountAt(d, 2) // looking for other copies of it
			p := m.rescan()
			m.wantAll(away)
			if got := kept(p); len(got) != 1 || got[0].Folder != dir {
				t.Errorf("reported %v", got)
			}
			d.mount()
			m.rescan()
			m.wantHidden(songs{deleted: away[deleted]})
			delete(away, deleted)
			m.wantAll(away)
		})
	}
}

// A drive that fails for a moment while its folders are read, and then seems
// to have lost some of its files.
func TestRescanKeepsTracksWhenReadingAFolderFailed(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	m := newMovedLibrary(t)
	all := m.addSongs(m.primary, "Song", 6)
	m.rescan()
	folder, away := filepath.Join(m.primary, "Song 1"), filepath.Join(t.TempDir(), "away")
	failed := false
	m.svc.Logger = slog.New(onLog{slog.DiscardHandler, func(message string) {
		switch {
		case message == "rescan walking" && !failed:
			m.breakDrive(folder)
		case message == "rescan walk error":
			failed = true
			if err := syscall.Unmount(folder, 0); err != nil {
				t.Fatal(err)
			}
			m.move(folder, away)
		}
	}})
	p := m.rescan()
	if got := kept(p); !failed || len(got) != 1 || got[0] != (ingest.KeptFolder{Folder: m.primary, Tracks: 6, Reason: ingest.KeptUnreadable}) {
		t.Errorf("reported %v; reading failed: %v", got, failed)
	}
	m.move(away, folder)
	m.wantAll(all)
}

// onLog calls a function with each message.
type onLog struct {
	slog.Handler
	call func(message string)
}

func (l onLog) Enabled(context.Context, slog.Level) bool { return true }

func (l onLog) Handle(_ context.Context, r slog.Record) error {
	l.call(r.Message)
	return nil
}

// unmountAt has the drive go away when a rescan asks for the roots for the nth
// time.
func (m *movedLibrary) unmountAt(d *drive, n int) {
	calls := 0
	m.svc.Roots = func(context.Context) []string {
		if calls++; calls == n {
			d.unmount()
		}
		return m.roots
	}
}

// An earlier version hid the tracks of a drive that was away.
func TestTracksOfAnAbsentDriveComeBackWithIt(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	for where, at := range driveFolders {
		t.Run(where, func(t *testing.T) {
			m := newMovedLibrary(t)
			dir := at(m)
			d := newDrive(t, dir)
			away := m.addSongs(dir, "Away", 4)
			d.unmount()
			m.exec(`UPDATE tracks SET deleted_at = NOW() - INTERVAL '1 day' WHERE file_path LIKE $1`, dir+"/Away%")
			for i := range 3 {
				if got := kept(m.rescan()); got != nil {
					t.Errorf("reported %v, which the library doesn't show", got)
				}
				m.addSongs(dir, fmt.Sprintf("New %d", i), 6) // not on the drive
			}
			d.mount()
			m.rescan()
			m.wantAll(away)
		})
	}
}

// Where a rescan can't know that a drive is away: it is below a root, no
// rescan has seen it there, and songs were saved to its folder. Its tracks
// are gone from the library then, but not for good.
func TestAWrongGuessAboutADriveIsUndoneByItsReturn(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	m := newMovedLibrary(t)
	dir := filepath.Join(m.primary, "nas")
	d := newDrive(t, dir)
	there, away := m.addSongs(m.primary, "There", 3), m.addSongs(dir, "Away", 4)
	d.unmount()
	m.addSongs(dir, "New", 1)
	for range 3 {
		m.rescan()
		m.wantAll(there)
		m.wantHidden(away)
	}
	d.mount()
	m.rescan()
	m.wantAll(away)
}

// The ID of a drive is the same each time it is mounted, but not that of the
// folder it is mounted on or of another drive.
func TestNotedDrivesFollowWhatIsMounted(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	m := newMovedLibrary(t)
	nas := filepath.Join(m.primary, "my nas")
	noted := func() map[string]library.MusicDrive {
		t.Helper()
		m.rescan()
		drives, err := m.lib.MusicDrives(m.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return drives
	}
	d := newDrive(t, nas)
	first := noted()
	if !first[nas].Mount || first[nas].ID == "" || first[m.primary].Mount || first[m.primary].ID == first[nas].ID {
		t.Fatalf("noted %v", first)
	}
	d.unmount()
	if got, ok := noted()[nas]; ok {
		t.Errorf("an empty drive that is gone is noted as %v", got)
	}
	d.mount()
	if got := noted()[nas]; got.ID != first[nas].ID || !got.Seen.After(first[nas].Seen) {
		t.Errorf("mounted again, it is noted as %v, was %v", got, first[nas])
	}
}

// A drive that is mounted during a rescan isn't taken for the empty folder
// that was there when it started.
func TestADriveThatComesBackDuringARescanIsNotedAsItWas(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	m := newMovedLibrary(t)
	d := newDrive(t, m.extra)
	all := m.addSongs(m.extra, "Song", 2)
	noted := func() library.MusicDrive {
		t.Helper()
		m.rescan()
		drives, err := m.lib.MusicDrives(m.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return drives[m.extra]
	}
	first := noted()
	d.unmount()
	m.write(m.primary, "new.flac", "New")
	calls := 0
	m.svc.Roots = func(context.Context) []string {
		if calls++; calls == 2 { // the new file
			d.mount()
		}
		return m.roots
	}
	if got := noted(); calls < 2 || got.ID != first.ID {
		t.Errorf("noted as %v, was %v", got, first)
	}
	m.wantAll(all)
}
