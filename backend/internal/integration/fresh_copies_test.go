package integration

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi/handlers"
	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/library"
)

// copyFile copies a file like cp, or like cp -p unless fresh.
func (m *movedLibrary) copyFile(from, to string, fresh bool) {
	m.t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		m.t.Fatal(err)
	}
	info, err := os.Stat(from)
	if err != nil {
		m.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o600); err != nil {
		m.t.Fatal(err)
	}
	if !fresh {
		if err := os.Chtimes(to, info.ModTime(), info.ModTime()); err != nil {
			m.t.Fatal(err)
		}
	}
}

func (m *movedLibrary) wantFiles(paths ...string) {
	m.t.Helper()
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			m.t.Fatalf("a file was removed: %v", err)
		}
	}
}

func (m *movedLibrary) wantNoFile(path string) {
	m.t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		m.t.Fatalf("%s is still there (%v)", path, err)
	}
}

// wantCopies checks that id is the only track, plays path and lists the other
// files as copies.
func (m *movedLibrary) wantCopies(id uuid.UUID, path string, others ...string) {
	m.t.Helper()
	if live := m.live(); len(live) != 1 || live[id] != path {
		m.t.Fatalf("library = %v, want only %s at %s", live, id, path)
	}
	if got := m.refs(id); got != loved {
		m.t.Fatalf("track has %s; want %s", got, loved)
	}
	var got []string
	for _, a := range snapshotTrack(m.t, m.ctx, m.pool, id).Aliases {
		got = append(got, a[:strings.Index(a, "|")])
	}
	slices.Sort(got)
	slices.Sort(others)
	if !slices.Equal(got, others) {
		m.t.Fatalf("other copies: %v, want %v", got, others)
	}
}

// A song is copied within the main folder, and only then is the original
// deleted: with cp and rm, by a file manager, or by moving a folder to another
// drive. However many rescans happen in between, one of the two is left.
func TestACopyIsKeptForWhenTheOriginalIsDeleted(t *testing.T) {
	for name, fresh := range map[string]bool{"with a new date": true, "with the original's date": false} {
		t.Run(name, func(t *testing.T) {
			m := newMovedLibrary(t)
			old := m.write(m.primary, "old/song.flac", "Song")
			id := m.ingest(old)
			m.love(id)
			to := filepath.Join(m.primary, "new/song.flac")
			m.copyFile(old, to, fresh)
			for range 3 {
				m.rescan()
				m.wantFiles(old, to)
				m.wantCopies(id, old, to)
			}
			m.remove(filepath.Dir(old))
			for range 2 {
				m.rescan()
				m.wantOnly(id, to)
			}
		})
	}
}

// The same when the copy got better tags on the way: it takes over at once,
// and the original stays until whoever made the copy deletes it, or the copy.
func TestARetaggedCopyDoesNotRemoveTheOriginal(t *testing.T) {
	m := newMovedLibrary(t)
	old, to := filepath.Join(m.primary, "a.flac"), filepath.Join(m.primary, "b.flac")
	writeFLAC(t, old, "Song "+m.sfx, "TITLE=a")
	id := m.ingest(old)
	m.love(id)
	m.write(m.primary, "b.flac", "Song")
	for range 2 {
		m.rescan()
		m.wantFiles(old, to)
		m.wantCopies(id, to, old)
	}
	m.remove(to)
	m.rescan()
	m.wantOnly(id, old)
}

// What the server wrote itself is removed when the library has it already.
func TestADuplicateTheServerWroteIsRemoved(t *testing.T) {
	m := newMovedLibrary(t)
	song := m.write(m.primary, "song.flac", "Song")
	id := m.ingest(song)
	m.love(id)
	saved := m.write(m.primary, "uploads/song.flac", "Song")
	if out := m.svc.IngestFileAs(m.ctx, saved, nil, true); out.Err != nil || out.TrackID != id || out.Inserted {
		t.Fatalf("ingest = %+v", out)
	}
	m.wantNoFile(saved)
	m.wantFiles(song)
	m.wantCopies(id, song, saved)

	// Also if the watcher was faster.
	m.write(m.primary, "uploads/song.flac", "Song")
	m.ingest(saved)
	m.wantFiles(saved)
	if out := m.svc.IngestFileAs(m.ctx, saved, nil, true); out.Err != nil || out.TrackID != id {
		t.Fatalf("ingest = %+v", out)
	}
	m.wantNoFile(saved)

	// But not from a folder that isn't the server's own.
	outside := m.write(m.extra, "song.flac", "Song")
	if out := m.svc.IngestFileAs(m.ctx, outside, nil, true); out.Err != nil || out.TrackID != id {
		t.Fatalf("ingest = %+v", out)
	}
	m.wantFiles(song, outside)

	// Nor if the song's own file is in such a folder, which may be removed.
	extra := m.write(m.extra, "extra.flac", "Extra")
	away := m.ingest(extra)
	again := m.write(m.primary, "uploads/extra.flac", "Extra")
	if out := m.svc.IngestFileAs(m.ctx, again, nil, true); out.Err != nil || out.TrackID != away {
		t.Fatalf("ingest = %+v", out)
	}
	m.wantFiles(extra, again)

	// Nor a file it replaced as the song's: nobody knows whose that is.
	bare := filepath.Join(m.primary, "bare.flac")
	writeFLAC(t, bare, "Bare "+m.sfx, "TITLE=bare")
	other := m.ingest(bare)
	better := m.write(m.primary, "uploads/better.flac", "Bare")
	if out := m.svc.IngestFileAs(m.ctx, better, nil, true); out.Err != nil || out.TrackID != other {
		t.Fatalf("ingest = %+v", out)
	}
	m.wantFiles(bare, better)
	if live := m.live(); live[other] != better {
		t.Errorf("the track plays %s", live[other])
	}
}

// Through the upload handler, for everyone and for oneself.
func TestADuplicateUploadIsRemoved(t *testing.T) {
	m := newMovedLibrary(t)
	song := m.write(m.primary, "song.flac", "Song")
	id := m.ingest(song)
	m.exec(`UPDATE users SET role = 'admin' WHERE id = $1`, m.user)
	sessions := auth.NewSessionStore(m.pool, "session", false, time.Hour)
	token, _, err := sessions.Create(m.ctx, m.user, httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	h := &handlers.Library{Library: m.lib, Ingest: m.svc, Background: m.ctx}
	upload := middleware.Authenticate(sessions)(middleware.RequireUser(http.HandlerFunc(h.Upload)))
	data, err := os.ReadFile(song)
	if err != nil {
		t.Fatal(err)
	}
	for scope, dir := range map[string]string{"global": "uploads", "personal": filepath.Join(".users", m.user.String())} {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, err := form.CreateFormFile("files", "again.flac")
		if err != nil {
			t.Fatal(err)
		}
		part.Write(data)
		form.WriteField("scope", scope)
		form.Close()
		req := httptest.NewRequest(http.MethodPost, "/upload", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		w := httptest.NewRecorder()
		if upload.ServeHTTP(w, req); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"dedup":true`) {
			t.Fatalf("%s upload: %d %s", scope, w.Code, w.Body)
		}
		if _, err := os.Stat(filepath.Join(m.primary, dir)); err != nil {
			t.Fatal(err)
		}
		m.wantNoFile(filepath.Join(m.primary, dir, "again.flac"))
	}
	m.wantFiles(song)
	if live := m.live(); len(live) != 1 || live[id] != song {
		t.Errorf("library = %v", live)
	}
}

// The library's own file is looked at again before a duplicate goes, even if
// the server wrote that.
func TestADuplicateStaysWhileItMayBeTheOnlyCopy(t *testing.T) {
	for name, spoil := range map[string]func(m *movedLibrary, path string){
		"the other one has other audio now": func(m *movedLibrary, path string) {
			info, err := os.Stat(path)
			if err != nil {
				m.t.Fatal(err)
			}
			m.write(m.primary, "song.flac", "Else")
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				m.t.Fatal(err)
			}
			if now, err := os.Stat(path); err != nil || now.Size() != info.Size() {
				m.t.Fatalf("the replacement must have the same size: %v", err)
			}
		},
		"the other one can't be read": func(m *movedLibrary, path string) {
			if os.Getuid() == 0 {
				m.t.Skip("root may read everything")
			}
			if err := os.Chmod(path, 0); err != nil {
				m.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovedLibrary(t)
			song := m.write(m.primary, "song.flac", "Song")
			m.ingest(song)
			spoil(m, song)
			saved := m.write(m.primary, "uploads/song.flac", "Song")
			if out := m.svc.IngestFileAs(m.ctx, saved, nil, true); out.Err != nil {
				t.Fatal(out.Err)
			}
			m.wantFiles(saved)
		})
	}
}

// Nothing is played from a folder that was removed from the library, though its
// tracks may stay listed and its files are still there.
func TestAnUploadIsKeptWhenItsSongIsInNoMusicRoot(t *testing.T) {
	m := newMovedLibrary(t)
	song := m.write(m.extra, "song.flac", "Song")
	id := m.ingest(song)
	m.roots = []string{m.primary}
	upload := m.write(m.primary, ".users/"+m.user.String()+"/song.flac", "Song")
	if out := m.svc.IngestFileAs(m.ctx, upload, &m.user, true); out.Err != nil || out.TrackID != id {
		t.Fatalf("ingest = %+v", out)
	}
	m.wantFiles(song, upload)
}

// One file with two names isn't a duplicate of itself, not even if the server
// wrote it.
func TestAFileIsNoDuplicateOfItself(t *testing.T) {
	for name, again := range map[string]func(m *movedLibrary, dir, path string) string{
		"a linked folder": func(m *movedLibrary, dir, path string) string {
			link := filepath.Join(dir, "link")
			if err := os.Symlink(filepath.Dir(path), link); err != nil {
				m.t.Fatal(err)
			}
			return filepath.Join(link, filepath.Base(path))
		},
		"a hard link": func(m *movedLibrary, dir, path string) string {
			link := filepath.Join(dir, "link.flac")
			if err := os.Link(path, link); err != nil {
				m.t.Skip(err)
			}
			return link
		},
		// Two mounts of one network share look like two drives. Only a copy
		// with the same time can stand in for that here.
		"another mount": func(m *movedLibrary, dir, path string) string {
			to := filepath.Join(dir, "mount.flac")
			m.copyFile(path, to, false)
			return to
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovedLibrary(t)
			path := m.write(m.primary, "songs/song.flac", "Song")
			id := m.ingest(path)
			m.love(id)
			again := again(m, m.primary, path)
			if out := m.svc.IngestFileAs(m.ctx, again, nil, true); out.Err != nil || out.TrackID != id {
				t.Fatalf("ingest = %+v", out)
			}
			m.wantFiles(path, again)
			m.wantCopies(id, path, again)
		})
	}
}

// Someone's own upload stays theirs when the song turns up in the shared
// library: that file may only be there for a while, and nobody else is to see
// the upload's name and tags.
func TestAnUploadStaysItsUsers(t *testing.T) {
	m := newMovedLibrary(t)
	upload := filepath.Join(m.primary, ".users", m.user.String(), "secret name.flac")
	writeFLAC(t, upload, "Song "+m.sfx, "TITLE=Private words", "ARTIST=Private name "+m.sfx, "ALBUM=Private album "+m.sfx,
		"GENRE=Private", "COMMENT=Private", "TRACKNUMBER=7", "DATE=1999", "ISRC=GBAYE0601498")
	out := m.svc.IngestFileAs(m.ctx, upload, &m.user, true)
	if out.Err != nil || !out.Inserted {
		t.Fatalf("upload = %+v", out)
	}
	id, other := out.TrackID, redteamUser(t, m.ctx, m.pool)
	m.love(id)
	looks := m.shown(id)
	personal := func() {
		t.Helper()
		m.wantFiles(upload)
		if live := m.live(); live[id] != upload {
			t.Fatalf("library = %v, want %s at %s", live, id, upload)
		}
		if got := m.refs(id); got != loved {
			t.Errorf("the upload has %s; want %s", got, loved)
		}
		if got := m.shown(id); got != looks {
			t.Errorf("the upload shows %+v, want %+v", got, looks)
		}
		if _, err := m.lib.GetTrack(m.ctx, id, m.user); err != nil {
			t.Error(err)
		}
		if _, err := m.lib.GetTrack(m.ctx, id, other); !errors.Is(err, library.ErrNotFound) {
			t.Errorf("someone else gets the upload: %v", err)
		}
	}
	m.write(m.primary, "left.flac", "Left") // without it the drive may only be away
	shared := filepath.Join(m.primary, "song.flac")
	writeFLAC(t, shared, "Song "+m.sfx, "TITLE=Song")
	m.rescan()
	personal()
	var sharedID uuid.UUID
	if err := m.pool.QueryRow(m.ctx, `SELECT id FROM tracks WHERE file_path = $1 AND owner_id IS NULL`, shared).Scan(&sharedID); err != nil {
		t.Fatal(err)
	}
	versions, body := getTrackVersions(t, m.ctx, m.pool, m.lib, other, sharedID)
	if versions.AliasCount != 0 || strings.Contains(body, "secret") || strings.Contains(body, "Private") {
		t.Errorf("everyone sees the upload: %s", body)
	}
	for _, query := range []string{"secret name", ".users", "Private words"} {
		found, err := m.lib.ListTracks(m.ctx, library.ListTracksParams{ViewerID: other, Query: query, Limit: 10})
		if err != nil || len(found) != 0 {
			t.Errorf("someone else finds %d tracks for %q (%v)", len(found), query, err)
		}
	}

	m.remove(shared)
	m.rescan()
	personal()
	if live := m.live(); live[sharedID] != "" {
		t.Errorf("the shared track plays %s", live[sharedID])
	}
	writeFLAC(t, shared, "Song "+m.sfx, "TITLE=Song")
	m.rescan()
	personal()
	if live := m.live(); live[sharedID] != shared {
		t.Errorf("library = %v, want %s at %s", live, sharedID, shared)
	}
}

// A shared file the server wrote is there to stay, so it does replace an
// upload, as a better tagged upload does an earlier one.
func TestAnUploadIsReplacedByWhatTheServerWrote(t *testing.T) {
	m := newMovedLibrary(t)
	dir := filepath.Join(m.primary, ".users", m.user.String())
	bare, better := filepath.Join(dir, "bare.flac"), filepath.Join(dir, "better.flac")
	writeFLAC(t, bare, "Song "+m.sfx, "TITLE=bare")
	first := m.svc.IngestFileAs(m.ctx, bare, &m.user, true)
	writeFLAC(t, better, "Song "+m.sfx, "TITLE=Song", "ARTIST=Artist "+m.sfx)
	if out := m.svc.IngestFileAs(m.ctx, better, &m.user, true); out.Err != nil || first.Err != nil || out.TrackID != first.TrackID {
		t.Fatalf("uploads = %+v, %+v", first, out)
	}
	m.wantNoFile(bare)
	m.wantFiles(better)

	saved := m.write(m.primary, "uploads/song.flac", "Song")
	if out := m.svc.IngestFileAs(m.ctx, saved, nil, true); out.Err != nil || out.TrackID != first.TrackID || !out.Promoted {
		t.Fatalf("shared upload = %+v", out)
	}
	m.wantNoFile(better)
	m.wantFiles(saved)
}

// A duplicate that was removed leaves its name to the next upload. Deleting
// the song it was a copy of leaves that one's file alone.
func TestDeletingASongLeavesFilesOfOthers(t *testing.T) {
	m := newMovedLibrary(t)
	song := m.write(m.primary, "song.flac", "Song")
	id := m.ingest(song)
	saved := m.write(m.primary, "uploads/song.flac", "Song")
	copied := m.write(m.primary, "copy/song.flac", "Song")
	m.ingest(copied)
	if out := m.svc.IngestFileAs(m.ctx, saved, nil, true); out.Err != nil || out.TrackID != id {
		t.Fatalf("ingest = %+v", out)
	}
	m.wantNoFile(saved)
	next := m.svc.IngestFileAs(m.ctx, m.write(m.primary, "uploads/song.flac", "Another"), nil, true)
	if next.Err != nil || !next.Inserted {
		t.Fatalf("ingest = %+v", next)
	}
	paths, err := m.lib.DeleteGlobalTrack(m.ctx, id)
	if err != nil || !slices.Equal(paths, []string{song, copied}) {
		t.Fatalf("files to delete: %v, %v; want %s and %s", paths, err, song, copied)
	}
}
