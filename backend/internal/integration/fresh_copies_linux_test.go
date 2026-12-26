package integration

import (
	"path/filepath"
	"testing"
)

// mv of a folder between two drives inside the main folder copies all of it
// first, which can take hours, and only then deletes it.
func TestAFolderMovedToAnotherDriveInTheMainFolder(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	m := newMovedLibrary(t)
	from, to := filepath.Join(m.primary, "old drive"), filepath.Join(m.primary, "new drive")
	newDrive(t, from)
	newDrive(t, to)
	all := m.addSongs(from, "Song", 6)
	m.rescan()
	moved := map[string]string{}
	for path := range all {
		rel, err := filepath.Rel(from, path)
		if err != nil {
			t.Fatal(err)
		}
		moved[path] = filepath.Join(to, rel)
		m.copyFile(path, moved[path], false)
		if len(moved)%2 == 0 {
			m.rescan()
			m.wantAll(all)
		}
	}
	for path, copied := range moved {
		m.wantFiles(path, copied)
	}
	m.remove(filepath.Join(from, "Song 0"), filepath.Join(from, "Song 1"), filepath.Join(from, "Song 2"))
	now := songs{}
	for path, id := range all {
		now[moved[path]] = id
	}
	for range 2 {
		if p := m.rescan(); kept(p) != nil {
			t.Errorf("reported %v", kept(p))
		}
		m.wantAll(now)
	}
	if live := m.live(); len(live) != len(all) {
		t.Errorf("%d tracks, want %d", len(live), len(all))
	}
}
