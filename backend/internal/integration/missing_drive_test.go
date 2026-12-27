package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/httpapi/handlers"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/playlists"
)

// mountTest is set for a test that runs again where it can mount drives.
const mountTest = "LUMEN_MOUNT_TEST"

// songs are tracks, each with everything a listener can attach to one, by the
// file they play.
type songs map[string]uuid.UUID

// addSongs puts n songs in dir, two to a folder, and scans them one by one.
func (m *movedLibrary) addSongs(dir, name string, n int) songs {
	m.t.Helper()
	out := songs{}
	for i := range n {
		path := m.write(dir, fmt.Sprintf("%s %d/%d.flac", name, i/2, i), fmt.Sprintf("%s %d", name, i))
		out[path] = m.ingest(path)
		m.love(out[path])
	}
	return out
}

// wantAll checks that songs are in the library with all that was attached to
// them, and playing the files they always did.
func (m *movedLibrary) wantAll(songs songs) {
	m.t.Helper()
	live := m.live()
	for path, id := range songs {
		if live[id] != path {
			m.t.Fatalf("the song at %s plays %q", path, live[id])
		}
		if got := m.refs(id); got != loved {
			m.t.Fatalf("the song at %s has %s; want %s", path, got, loved)
		}
	}
}

// wantHidden checks that songs left the library but can still come back.
func (m *movedLibrary) wantHidden(songs songs) {
	m.t.Helper()
	live := m.live()
	for path, id := range songs {
		if at, ok := live[id]; ok {
			m.t.Fatalf("the song at %s is still there, playing %s", path, at)
		}
		if got := m.refs(id); got != loved {
			m.t.Fatalf("the hidden song at %s has %s; want %s", path, got, loved)
		}
	}
}

func (m *movedLibrary) remove(paths ...string) {
	m.t.Helper()
	for _, p := range paths {
		if err := os.RemoveAll(p); err != nil {
			m.t.Fatal(err)
		}
	}
}

// addRoot adds a music root at dir, which need not exist.
func (m *movedLibrary) addRoot(dir string) {
	m.roots = append(m.roots, dir)
	m.t.Cleanup(func() {
		m.pool.Exec(context.Background(), `DELETE FROM tracks WHERE starts_with(file_path,$1)`, dir)
		m.pool.Exec(context.Background(), `DELETE FROM ingest_errors WHERE starts_with(file_path,$1)`, dir)
	})
}

// kept returns what a rescan said about files it left in the library.
func kept(p *ingest.RescanProgress) []ingest.KeptFolder {
	if k := p.Kept.Load(); k != nil {
		return *k
	}
	return nil
}

// A root that isn't there leaves its tracks alone, however its path relates to
// those of the roots that are.
func TestRescanKeepsTracksOfAMissingRootNextToOthers(t *testing.T) {
	for name, at := range map[string]func(m *movedLibrary) string{
		"named like another one": func(m *movedLibrary) string { return m.primary + "-nas" },
		"inside another one":     func(m *movedLibrary) string { return filepath.Join(m.primary, "nas") },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovedLibrary(t)
			nas := at(m)
			m.addRoot(nas)
			here, there := m.addSongs(m.primary, "Here", 3), m.addSongs(nas, "There", 3)
			broken := filepath.Join(nas, "broken.flac")
			if err := os.WriteFile(broken, []byte("not a song"), 0o600); err != nil {
				t.Fatal(err)
			}
			m.rescan()
			away := t.TempDir()
			m.move(nas, filepath.Join(away, "nas"))
			for range 3 {
				p := m.rescan()
				m.wantAll(here)
				m.wantAll(there)
				var listed bool
				if err := m.pool.QueryRow(m.ctx, `SELECT EXISTS (SELECT 1 FROM ingest_errors WHERE file_path = $1)`, broken).Scan(&listed); err != nil || !listed || p.Pruned.Load() != 0 {
					t.Errorf("the broken file is listed: %v, dropped %d, %v", listed, p.Pruned.Load(), err)
				}
				if got := kept(p); len(got) != 1 || got[0] != (ingest.KeptFolder{Folder: nas, Tracks: 3, Reason: ingest.KeptAway}) {
					t.Errorf("reported %v", got)
				}
			}
			m.move(filepath.Join(away, "nas"), nas)
			if got := kept(m.rescan()); got != nil {
				t.Errorf("reported %v with everything there", got)
			}
			m.wantAll(there)
		})
	}
}

// A song that is hidden for now keeps its place in a playlist, also if someone
// moves the others around.
func TestAHiddenSongStaysInAPlaylistThatIsReordered(t *testing.T) {
	m := newMovedLibrary(t)
	var ids []uuid.UUID
	var paths []string
	for _, name := range []string{"A", "B", "C"} {
		paths = append(paths, m.write(m.primary, "album/"+name+".flac", name))
		ids = append(ids, m.ingest(paths[len(paths)-1]))
	}
	store := playlists.NewStore(m.pool)
	list, err := store.CreateWithTracks(m.ctx, m.user, "List", ids)
	if err != nil {
		t.Fatal(err)
	}
	m.remove(paths[1])
	m.rescan()
	for _, order := range [][]uuid.UUID{{ids[2], ids[0]}, {ids[0], ids[2]}, {ids[2], ids[0]}} {
		if err := store.ReplaceOrder(m.ctx, list.ID, m.user, order); err != nil {
			t.Fatal(err)
		}
	}
	m.write(m.primary, "album/B.flac", "B")
	m.rescan()
	tracks, err := store.TrackPage(m.ctx, list.ID, m.user, 10, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []uuid.UUID
	for _, track := range tracks {
		got = append(got, track.TrackID)
	}
	if want := []uuid.UUID{ids[2], ids[1], ids[0]}; !slices.Equal(got, want) {
		t.Errorf("the playlist has %v, want %v", got, want)
	}
}

// Personal uploads aren't walked, but come back too, for their owner only.
func TestHiddenUploadsComeBack(t *testing.T) {
	m := newMovedLibrary(t)
	other := redteamUser(t, m.ctx, m.pool)
	upload := func(user uuid.UUID, name string) (string, uuid.UUID) {
		t.Helper()
		path := m.write(m.primary, ".users/"+user.String()+"/"+name+".flac", name)
		out := m.svc.IngestFileAs(m.ctx, path, &user, true)
		if out.Err != nil || !out.Inserted {
			t.Fatalf("upload = %+v", out)
		}
		return path, out.TrackID
	}
	upload(m.user, "Kept")
	path, id := upload(m.user, "Song")
	m.love(id)
	shared, sharedID := upload(m.user, "Shared")
	upload(other, "Also kept")
	theirs, _ := upload(other, "Theirs")
	m.rescan()
	m.remove(path, shared, theirs)
	m.rescan()
	m.wantHidden(songs{path: id})
	m.ingest(m.write(m.primary, "shared.flac", "Shared")) // everyone has that now
	m.write(m.primary, ".users/"+m.user.String()+"/Song.flac", "Song")
	m.write(m.primary, ".users/"+m.user.String()+"/Shared.flac", "Shared")
	// Apps reload the library if a rescan went through any file.
	m.remove(filepath.Join(m.primary, "shared.flac"))
	m.write(m.primary, "shared.flac", "Shared")
	if p := m.rescan(); p.Total.Load() != 2 || p.Processed.Load() != 2 || p.Errored.Load() != 0 {
		t.Errorf("went through %d of %d files, %d failed; want the shared one and the upload", p.Processed.Load(), p.Total.Load(), p.Errored.Load())
	}
	m.wantAll(songs{path: id})
	if _, err := os.Stat(shared); err != nil {
		t.Error(err)
	}
	var owner uuid.UUID
	if err := m.pool.QueryRow(m.ctx, `SELECT owner_id FROM tracks WHERE id = $1`, id).Scan(&owner); err != nil || owner != m.user {
		t.Errorf("it is %s's now, not %s's (%v)", owner, m.user, err)
	}
	if live := m.live(); len(live) != 4 || live[sharedID] != "" {
		t.Errorf("library = %v", live)
	}
}

// Songs can also be links to files on a drive that goes away. One whose link is
// deleted is gone.
func TestRescanKeepsTracksOfLinksToADriveThatIsAway(t *testing.T) {
	m := newMovedLibrary(t)
	here := m.addSongs(m.primary, "Here", 4)
	drive := filepath.Join(t.TempDir(), "drive")
	links, folder := songs{}, ""
	for path := range here {
		folder = filepath.Dir(path)
		name := filepath.Base(path)
		link := filepath.Join(folder, "linked "+name)
		if err := os.Symlink(m.write(drive, name, "Linked "+name), link); err != nil {
			t.Fatal(err)
		}
		links[link] = m.ingest(link)
		m.love(links[link])
	}
	m.rescan()
	m.move(drive, drive+" away")
	for range 3 {
		if got := kept(m.rescan()); len(got) != 2 || got[0].Tracks != 2 || got[0].Reason != ingest.KeptAway || got[0].Folder != folder && got[1].Folder != folder {
			t.Errorf("reported %v", got)
		}
		m.wantAll(links)
		m.wantAll(here)
	}
	for link, id := range links {
		m.remove(link)
		m.rescan()
		m.wantHidden(songs{link: id})
		delete(links, link)
		m.wantAll(links)
	}
}

// A folder that is no longer a music root can keep its tracks. A rescan leaves
// them alone, even if a root has the start of its name.
func TestRescanLeavesFoldersOutsideTheRootsAlone(t *testing.T) {
	m := newMovedLibrary(t)
	here, there := m.addSongs(m.primary, "Here", 1), m.addSongs(m.primary+"-old", "There", 2)
	t.Cleanup(func() {
		m.pool.Exec(context.Background(), `DELETE FROM tracks WHERE starts_with(file_path,$1)`, m.primary)
	})
	m.remove(m.primary + "-old")
	for range 2 {
		if p := m.rescan(); p.Pruned.Load() != 0 || kept(p) != nil {
			t.Errorf("dropped %d, reported %v", p.Pruned.Load(), kept(p))
		}
		m.wantAll(here)
		m.wantAll(there)
	}
}

// A drive that nothing shows to be one, like a disk of a server whose share is
// mounted here, can go away in the middle of a rescan as well.
func TestRescanKeepsTracksWhenAllOfThemGoMeanwhile(t *testing.T) {
	m := newMovedLibrary(t)
	all := m.addSongs(m.extra, "Song", 4)
	m.rescan()
	deleted, away := filepath.Join(m.extra, "Song 0", "0.flac"), t.TempDir()
	m.remove(deleted)
	calls := 0
	m.svc.Roots = func(context.Context) []string {
		if calls++; calls == 2 { // looking for other copies of it
			m.move(filepath.Join(m.extra, "Song 0"), filepath.Join(away, "0"))
			m.move(filepath.Join(m.extra, "Song 1"), filepath.Join(away, "1"))
		}
		return m.roots
	}
	p := m.rescan()
	m.wantAll(all)
	if got := kept(p); calls < 2 || len(got) != 1 || got[0].Folder != m.extra {
		t.Errorf("reported %v", got)
	}
}

// A folder that may no longer be read could hold anything.
func TestRescanKeepsTracksOfALockedFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may read everything")
	}
	for name, at := range map[string]func(m *movedLibrary) string{
		"a root":  func(m *movedLibrary) string { return m.extra },
		"another": func(m *movedLibrary) string { return filepath.Join(m.extra, "Locked") },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovedLibrary(t)
			locked := at(m)
			all := m.addSongs(m.extra, "There", 1)
			maps.Copy(all, m.addSongs(filepath.Join(m.extra, "Locked"), "Song", 4))
			m.rescan()
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(locked, 0o700) })
			for range 2 {
				p := m.rescan()
				want := ingest.KeptFolder{Folder: locked, Tracks: 4, Reason: ingest.KeptUnreadable}
				if locked == m.extra {
					want.Tracks = 5
				}
				if got := kept(p); len(got) != 1 || got[0] != want || p.Pruned.Load() != 0 {
					t.Errorf("reported %v and dropped %d", got, p.Pruned.Load())
				}
				m.wantAll(all)
			}
		})
	}
}

// split tells apart the songs whose file is there from the others.
func (s songs) split() (there, missing songs) {
	there, missing = songs{}, songs{}
	for path, id := range s {
		if _, err := os.Stat(path); err == nil {
			there[path] = id
		} else {
			missing[path] = id
		}
	}
	return there, missing
}

// Songs deleted while nothing watched leave the library with the next rescan,
// as long as their folder is gone too or has others left.
func TestRescanDropsWhatWasDeleted(t *testing.T) {
	folder := func(root string, i int) string { return filepath.Join(root, fmt.Sprintf("Song %d", i)) }
	for _, tc := range []struct {
		name   string
		remove func(m *movedLibrary, root string) // of ten songs, two to a folder
	}{
		{"a song", func(m *movedLibrary, root string) { m.remove(filepath.Join(folder(root, 1), "2.flac")) }},
		{"a folder", func(m *movedLibrary, root string) { m.remove(folder(root, 1)) }},
		{"most of them", func(m *movedLibrary, root string) {
			m.remove(folder(root, 0), folder(root, 1), folder(root, 2), folder(root, 3))
		}},
		{"some, and the rest is on a new drive", func(m *movedLibrary, root string) {
			m.remove(folder(root, 0), folder(root, 1))
			m.move(root, root+" old")
			m.t.Cleanup(func() { m.remove(root + " old") })
			if err := os.CopyFS(root, os.DirFS(root+" old")); err != nil {
				m.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			all := m.addSongs(m.extra, "Song", 10)
			m.rescan()
			tc.remove(m, m.extra)
			there, missing := all.split()
			for i := range 3 {
				p := m.rescan()
				if want := int64(len(missing)); i == 0 && p.Pruned.Load() != want || i > 0 && p.Pruned.Load() != 0 {
					t.Errorf("rescan %d dropped %d of %d", i+1, p.Pruned.Load(), want)
				}
				if got := kept(p); got != nil {
					t.Errorf("rescan %d reported %v", i+1, got)
				}
				m.wantAll(there)
				m.wantHidden(missing)
			}
		})
	}
}

// A file name can have had several recordings. When the last one is deleted, an
// earlier one can still come back.
func TestRescanForgetsNoneOfTheRecordingsAFileHad(t *testing.T) {
	m := newMovedLibrary(t)
	there := m.addSongs(m.primary, "Song", 2)
	path := filepath.Join(m.primary, "Song 0", "take.flac")
	var takes []uuid.UUID
	for _, title := range []string{"First take", "Second take"} {
		m.write(m.primary, "Song 0/take.flac", title)
		id := m.ingest(path)
		m.love(id)
		m.exec(`UPDATE tracks SET deleted_at = NOW() - INTERVAL '1 day' WHERE file_path = $1 AND id <> $2`, path, id)
		takes = append(takes, id)
	}
	m.remove(path)
	for i, id := range takes {
		for range 2 {
			m.rescan()
			m.wantAll(there)
			m.wantHidden(songs{path: id})
		}
		m.write(m.primary, "Song 0/take.flac", []string{"First take", "Second take"}[i])
		m.rescan()
		m.wantAll(songs{path: id})
		m.remove(path)
	}
}

// A folder that is there without any of its songs may be where a drive is
// mounted, which only someone who knows can tell.
func TestRescanAsksAboutAnEmptiedFolder(t *testing.T) {
	want := func(t *testing.T, m *movedLibrary, all songs, folder string, n int, reason string) {
		t.Helper()
		for range 3 {
			p := m.rescan()
			m.wantAll(all)
			if got := kept(p); len(got) != 1 || got[0] != (ingest.KeptFolder{Folder: folder, Tracks: n, Reason: reason}) || p.Pruned.Load() != 0 {
				t.Errorf("reported %v and dropped %d", got, p.Pruned.Load())
			}
		}
	}
	t.Run("deleted afterwards", func(t *testing.T) {
		m := newMovedLibrary(t)
		all := m.addSongs(m.primary, "Song", 4)
		artist := filepath.Join(m.primary, "Artist")
		gone := m.addSongs(artist, "Gone", 4)
		m.rescan()
		m.remove(filepath.Join(artist, "Gone 0"), filepath.Join(artist, "Gone 1", "2.flac"), filepath.Join(artist, "Gone 1", "3.flac"))
		maps.Copy(gone, all)
		want(t, m, gone, artist, 4, ingest.KeptEmpty)
		m.remove(artist)
		if p := m.rescan(); p.Pruned.Load() != 4 || kept(p) != nil {
			t.Errorf("dropped %d, reported %v", p.Pruned.Load(), kept(p))
		}
		there, missing := gone.split()
		m.wantAll(there)
		m.wantHidden(missing)
	})
	t.Run("filled with other songs", func(t *testing.T) {
		m := newMovedLibrary(t)
		m.addSongs(m.primary, "Song", 1)
		album := filepath.Join(m.primary, "Gone 0")
		gone := m.addSongs(m.primary, "Gone", 2)
		m.rescan()
		m.remove(album)
		m.write(m.primary, "Gone 0/new.flac", "New") // the same album, ripped again
		if got := kept(m.rescan()); len(got) != 1 || got[0].Folder != album {
			t.Errorf("reported %v", got)
		}
		m.wantAll(gone)
		if got := kept(m.rescan()); got != nil {
			t.Errorf("reported %v", got)
		}
		m.wantHidden(gone)
	})
	t.Run("a whole root", func(t *testing.T) {
		m := newMovedLibrary(t)
		all, gone := m.addSongs(m.primary, "Song", 2), m.addSongs(m.extra, "Gone", 4)
		m.rescan()
		m.remove(filepath.Join(m.extra, "Gone 0"), filepath.Join(m.extra, "Gone 1"))
		maps.Copy(all, gone)
		want(t, m, all, m.extra, 4, ingest.KeptAway)
		p := &ingest.RescanProgress{}
		if err := m.svc.RescanWithOptions(m.ctx, p, ingest.RescanOptions{Gone: []string{m.extra}}); err != nil {
			t.Fatal(err)
		}
		if p.Pruned.Load() != 4 || kept(p) != nil {
			t.Errorf("dropped %d, reported %v", p.Pruned.Load(), kept(p))
		}
		m.wantHidden(gone)
	})
	t.Run("a new drive with few of the songs", func(t *testing.T) {
		m := newMovedLibrary(t)
		all := m.addSongs(m.extra, "Song", 10)
		m.rescan()
		old := m.extra + " old"
		m.move(m.extra, old)
		t.Cleanup(func() { m.remove(old) })
		m.move(filepath.Join(old, "Song 0"), filepath.Join(m.extra, "Song 0"))
		m.move(filepath.Join(old, "Song 1"), filepath.Join(m.extra, "Song 1"))
		want(t, m, all, m.extra, 6, ingest.KeptAway)
	})
}

func TestRescanOnlyRootMissing(t *testing.T) {
	m := newMovedLibrary(t)
	m.roots = []string{m.primary}
	all := m.addSongs(m.primary, "Song", 2)
	m.rescan()
	m.remove(m.primary)

	p := &ingest.RescanProgress{}
	if err := m.svc.Rescan(m.ctx, p); err == nil || p.FailureMessage() == "" {
		t.Fatal("missing root did not fail the scan")
	}
	if got := kept(p); len(got) != 1 || got[0].Folder != m.primary || got[0].Tracks != len(all) {
		t.Fatalf("kept = %+v", got)
	}
	m.wantAll(all)
	p = &ingest.RescanProgress{}
	if err := m.svc.RescanWithOptions(m.ctx, p, ingest.RescanOptions{Gone: m.roots}); err == nil {
		t.Fatal("gone confirmation hid the unavailable root")
	}
	if p.Pruned.Load() != int64(len(all)) || len(kept(p)) != 0 {
		t.Fatalf("pruned %d, kept %+v", p.Pruned.Load(), kept(p))
	}
	m.wantHidden(all)
}

// Saying that a folder's files are gone for good doesn't drop those that are
// there after all.
func TestRescanKeepsWhatIsThereOfAFolderSaidToBeGone(t *testing.T) {
	m := newMovedLibrary(t)
	all := m.addSongs(m.primary, "Song", 4)
	p := &ingest.RescanProgress{}
	if err := m.svc.RescanWithOptions(m.ctx, p, ingest.RescanOptions{Gone: []string{m.primary}}); err != nil {
		t.Fatal(err)
	}
	m.wantAll(all)
}

// The whole library moved to another folder.
func TestRescanFollowsAllSongsOfARootToAnother(t *testing.T) {
	m := newMovedLibrary(t)
	all := m.addSongs(m.primary, "Song", 4)
	m.rescan()
	moved := songs{}
	for path, id := range all {
		to := filepath.Join(m.extra, strings.TrimPrefix(path, m.primary))
		m.move(path, to)
		moved[to] = id
	}
	for range 2 {
		if p := m.rescan(); p.Pruned.Load() != 0 || kept(p) != nil {
			t.Errorf("dropped %d, reported %v", p.Pruned.Load(), kept(p))
		}
		m.wantAll(moved)
	}
}

// The admin page and the API: what was kept, and saying that it's gone.
func TestRescanStatusTellsWhatWasKept(t *testing.T) {
	m := newMovedLibrary(t)
	m.addSongs(m.primary, "Song", 1)
	gone := m.addSongs(m.extra, "Gone", 2)
	m.remove(filepath.Join(m.extra, "Gone 0"))
	h := &handlers.Library{Library: m.lib, Ingest: m.svc, Background: m.ctx}
	rescan := func(query string) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		if h.Rescan(w, httptest.NewRequest("POST", "/rescan"+query, nil)); w.Code != 202 {
			t.Fatalf("rescan%s: %d %s", query, w.Code, w.Body)
		}
		for {
			w := httptest.NewRecorder()
			h.RescanStatus(w, httptest.NewRequest("GET", "/rescan", nil))
			var status map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
				t.Fatal(err)
			}
			if status["running"] == false {
				return status
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	want := []any{map[string]any{"folder": m.extra, "tracks": 2.0, "reason": "away"}}
	if got := rescan(""); !reflect.DeepEqual(got["kept"], want) || got["pruned"] != 0.0 {
		t.Errorf("status = %v", got)
	}
	m.wantAll(gone)

	for _, folder := range []string{"", "/", filepath.Dir(m.extra), m.extra + "-other"} {
		w := httptest.NewRecorder()
		if h.Rescan(w, httptest.NewRequest("POST", "/rescan?gone="+url.QueryEscape(folder), nil)); w.Code != 400 {
			t.Errorf("gone=%s: %d", folder, w.Code)
		}
	}
	if got := rescan("?gone=" + url.QueryEscape(m.extra)); got["kept"] != nil || got["pruned"] != 2.0 {
		t.Errorf("status = %v", got)
	}
	m.wantHidden(gone)
}
