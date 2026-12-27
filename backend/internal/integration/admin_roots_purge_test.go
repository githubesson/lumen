package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/ffsafe"
	"github.com/githubesson/lumen/internal/httpapi/handlers"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/musicroots"
	"github.com/githubesson/lumen/internal/thirdparty/tag"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Removing a folder with purge only drops tracks nothing watches any more:
// not those under a watched folder inside it, and none at all when a folder
// around it is still watched.
func TestRemoveRootPurgeKeepsWatchedTracks(t *testing.T) {
	ctx, pool := openRedteamDB(t)

	primary, ext := t.TempDir(), t.TempDir()
	keepDir := filepath.Join(ext, "keep")
	nested := filepath.Join(primary, "artist")
	// The primary root's scan skips dot-directories, so this one is only
	// watched through its own root.
	hidden := filepath.Join(primary, ".archive")
	for _, d := range []string{keepDir, nested, hidden} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tracks := map[string]uuid.UUID{}
	for _, p := range []string{
		filepath.Join(ext, "gone.mp3"),
		filepath.Join(ext, "dupe.mp3"),
		filepath.Join(keepDir, "kept.mp3"),
		filepath.Join(nested, "covered.mp3"),
		filepath.Join(hidden, "hidden.mp3"),
		filepath.Join(primary, "loose.mp3"),
		filepath.Join(ext, "ghost.mp3"),
	} {
		id := uuid.New()
		tracks[p] = id
		if _, err := pool.Exec(ctx, `INSERT INTO tracks(id,title,duration_ms,file_path,file_size,format,audio_sha256) VALUES($1,'t',1000,$2,1,'mp3',$3)`, id, p, id[:]); err != nil {
			t.Fatal(err)
		}
	}
	// dupe.mp3 has an identical copy in the still-watched ext/keep, recorded
	// as an alias of the same track.
	dupeCopy := filepath.Join(keepDir, "dupe-copy.mp3")
	if err := os.WriteFile(dupeCopy, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := ingest.AudioSHA256(ctx, dupeCopy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tracks SET audio_sha256=decode($1,'hex') WHERE id=$2`, sum, tracks[filepath.Join(ext, "dupe.mp3")]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO track_aliases(track_id, file_path) VALUES($1, $2)`,
		tracks[filepath.Join(ext, "dupe.mp3")], dupeCopy); err != nil {
		t.Fatal(err)
	}
	// ghost.mp3's alias under the primary root is metadata only: ingest
	// unlinked that duplicate, so it doesn't keep the track.
	if _, err := pool.Exec(ctx, `INSERT INTO track_aliases(track_id, file_path) VALUES($1, $2)`,
		tracks[filepath.Join(ext, "ghost.mp3")], filepath.Join(primary, "ghost-copy.mp3")); err != nil {
		t.Fatal(err)
	}
	// loose.mp3 is watched by the primary root; its copy in .archive isn't
	// the only one.
	if _, err := pool.Exec(ctx, `INSERT INTO track_aliases(track_id, file_path) VALUES($1, $2)`,
		tracks[filepath.Join(primary, "loose.mp3")], filepath.Join(hidden, "loose-copy.mp3")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ids := make([]uuid.UUID, 0, len(tracks))
		for _, id := range tracks {
			ids = append(ids, id)
		}
		_, _ = pool.Exec(context.Background(), `DELETE FROM tracks WHERE id = ANY($1)`, ids)
	})

	store := musicroots.NewStore(pool)
	var ids []uuid.UUID
	for _, p := range []string{ext, keepDir, nested, hidden} {
		row, err := store.Add(ctx, p, "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.ID)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_ = store.Delete(context.Background(), id)
		}
	})

	h := &handlers.AdminRoots{Store: store, Library: library.NewStore(pool), PrimaryRoot: primary}
	router := chi.NewRouter()
	router.Delete("/roots/{id}", h.Delete)
	remove := func(id uuid.UUID) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/roots/"+id.String()+"?purge=true", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("remove status = %d: %s", w.Code, w.Body.String())
		}
	}
	remove(ids[0]) // ext, which contains the still-watched ext/keep
	remove(ids[2]) // primary/artist, covered by the primary root

	deleted := func(path string) bool {
		var gone bool
		if err := pool.QueryRow(ctx, `SELECT deleted_at IS NOT NULL FROM tracks WHERE id = $1`, tracks[path]).Scan(&gone); err != nil {
			t.Fatal(err)
		}
		return gone
	}
	if !deleted(filepath.Join(ext, "gone.mp3")) {
		t.Error("track only the removed folder watched was kept")
	}
	if deleted(filepath.Join(ext, "dupe.mp3")) {
		t.Error("track with a copy under a still-watched folder was purged")
	}
	// ...and that copy is now its file, since the old one isn't watched.
	var dupePath string
	var aliases int
	if err := pool.QueryRow(ctx, `SELECT file_path, (SELECT COUNT(*) FROM track_aliases WHERE track_id = t.id) FROM tracks t WHERE id = $1`,
		tracks[filepath.Join(ext, "dupe.mp3")]).Scan(&dupePath, &aliases); err != nil {
		t.Fatal(err)
	}
	if dupePath != dupeCopy || aliases != 0 {
		t.Errorf("kept track's file = %q with %d aliases; want the surviving copy %q promoted", dupePath, aliases, dupeCopy)
	}
	if !deleted(filepath.Join(ext, "ghost.mp3")) {
		t.Error("track kept for an alias whose file is gone")
	}
	if deleted(filepath.Join(keepDir, "kept.mp3")) {
		t.Error("track under a still-watched folder inside the removed one was purged")
	}
	if deleted(filepath.Join(nested, "covered.mp3")) {
		t.Error("track under a folder the primary root still covers was purged")
	}

	// A failed removal leaves both the root and its tracks as they were.
	boom := errors.New("boom")
	plan, err := h.Library.PrepareRootPurge(ctx, hidden+string(filepath.Separator), nil, []string{primary + string(filepath.Separator)})
	if err != nil {
		t.Fatal(err)
	}
	err = store.DeleteWith(ctx, ids[3], func(tx pgx.Tx, _ []musicroots.Root) error {
		if _, err := plan.Apply(ctx, tx); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("DeleteWith err = %v, want boom", err)
	}
	if _, err := store.Get(ctx, ids[3]); err != nil {
		t.Fatalf("root gone after a failed removal: %v", err)
	}
	if deleted(filepath.Join(hidden, "hidden.mp3")) {
		t.Fatal("purge survived a failed removal")
	}

	// .archive isn't covered by the primary root (its scan skips dot-dirs),
	// so its tracks go, except one whose other copy the primary still scans.
	remove(ids[3])
	if !deleted(filepath.Join(hidden, "hidden.mp3")) {
		t.Error("track only the removed dot-dir root watched was kept")
	}
	if deleted(filepath.Join(primary, "loose.mp3")) {
		t.Error("track watched by the primary root was purged for its copy in .archive")
	}

	// Now its last copy's folder goes too, so the track goes with it.
	remove(ids[1])
	if !deleted(filepath.Join(ext, "dupe.mp3")) {
		t.Error("track whose only remaining copy was in the removed folder was kept")
	}
}

func TestRemoveRootValidatesAliasAudio(t *testing.T) {
	m := newMovedLibrary(t)
	type original struct {
		id         uuid.UUID
		path, good string
	}
	var originals []original
	for _, name := range []string{"empty", "overwritten", "later valid copy"} {
		path := m.write(m.extra, name+".flac", name)
		id := m.ingest(path)
		m.love(id)
		first := m.write(m.primary, name+".flac", name)
		if got := m.ingest(first); got != id {
			t.Fatal("duplicate did not record an alias")
		}
		if name == "empty" {
			if err := os.Truncate(first, 0); err != nil {
				t.Fatal(err)
			}
		} else {
			m.write(m.primary, name+".flac", "different song")
		}
		var good string
		if name == "later valid copy" {
			good = m.write(m.primary, "good.flac", name)
			if got := m.ingest(good); got != id {
				t.Fatal("second copy did not record an alias")
			}
		}
		originals = append(originals, original{id, path, good})
	}
	sep := string(filepath.Separator)
	plan, err := m.lib.PrepareRootPurge(m.ctx, m.extra+sep, nil, []string{m.primary + sep})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := m.pool.Begin(m.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(m.ctx)
	n, err := plan.Apply(m.ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(m.ctx); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("purged %d tracks, want 2", n)
	}
	for _, old := range originals {
		var path string
		var deleted bool
		var aliases int
		err := m.pool.QueryRow(m.ctx, "SELECT file_path,deleted_at IS NOT NULL,(SELECT COUNT(*) FROM track_aliases WHERE track_id=t.id) FROM tracks t WHERE id=$1", old.id).Scan(&path, &deleted, &aliases)
		if err != nil {
			t.Fatal(err)
		}
		want := old.good
		if want == "" {
			want = old.path
		}
		if deleted != (old.good == "") || path != want || aliases != 1 {
			t.Errorf("%s became %q with deleted=%v and %d aliases", old.path, path, deleted, aliases)
		}
		m.wantRefs(old.id, loved)
	}
}

// Exercise the same transaction, error response and refresh as an admin.
func removalRequest(t *testing.T, m *movedLibrary) func(int) string {
	t.Helper()
	store := musicroots.NewStore(m.pool)
	root, err := store.Add(m.ctx, m.extra, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Delete(context.Background(), root.ID) })
	h := &handlers.AdminRoots{Store: store, Library: m.lib, PrimaryRoot: m.primary,
		Refresh: func() { m.roots = []string{m.primary} }}
	router := chi.NewRouter()
	router.Delete("/roots/{id}", h.Delete)
	return func(status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/roots/"+root.ID.String(), nil))
		if w.Code != status {
			t.Fatalf("remove status = %d, want %d: %s", w.Code, status, w.Body.String())
		}
		_, err := store.Get(m.ctx, root.ID)
		if status == http.StatusOK {
			if !errors.Is(err, musicroots.ErrNotFound) || len(m.roots) != 1 {
				t.Fatalf("folder still configured after removal: %v, %v", err, m.roots)
			}
		} else if err != nil || len(m.roots) != 2 {
			t.Fatalf("folder changed on failed removal: %v, %v", err, m.roots)
		}
		return w.Body.String()
	}
}

func TestRemoveRootListsUnverifiedCopiesAndKeepsAllTracks(t *testing.T) {
	m := newMovedLibrary(t)
	remove := removalRequest(t, m)
	original := m.write(m.extra, "song.flac", "Song")
	id := m.ingest(original)
	m.love(id)
	unrelated := m.ingest(m.write(m.extra, "other.flac", "Other"))
	// A good copy before the failures mustn't hide them.
	good := m.write(m.primary, "good.flac", "Song")
	if m.ingest(good) != id {
		t.Fatal("duplicate did not record an alias")
	}
	bad := []string{m.write(m.primary, "unreadable.flac", "Song"), m.write(m.primary, "broken.flac", "Song")}
	for _, path := range bad {
		m.exec("INSERT INTO track_aliases(track_id, file_path) VALUES($1,$2)", id, path)
	}
	if os.Getuid() == 0 || runtime.GOOS == "windows" {
		// chmod cannot deny root access.
		if err := os.WriteFile(bad[0], []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Chmod(bad[0], 0); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad[1], []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}

	body := remove(http.StatusConflict)
	for _, path := range bad {
		if !strings.Contains(body, path) {
			t.Errorf("failure doesn't list %q: %s", path, body)
		}
	}
	if live := m.live(); live[id] != original || live[unrelated] == "" {
		t.Fatalf("tracks changed on failed removal: %v", live)
	}
	if s := snapshotTrack(t, m.ctx, m.pool, id); len(s.Aliases) != 3 {
		t.Fatalf("aliases changed on failed removal: %v", s.Aliases)
	}
	m.wantRefs(id, loved)

	for _, path := range bad {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	remove(http.StatusOK)
	if live := m.live(); live[id] != good || live[unrelated] != "" {
		t.Fatalf("retry didn't promote the good copy and purge the uncopied track: %v", live)
	}
	m.wantRefs(id, loved)
}

// Seed a recording made before the file/stream mapping existed, plus an
// identical copy on the drive that will remain. For fragmented M4As the
// legacy checksum alone only covers the first media block.
func oldRootRecording(t *testing.T, m *movedLibrary, kind string) (uuid.UUID, string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" || !ffsafe.HasFFmpeg() {
		t.Skip("requires a POSIX ffmpeg stand-in")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	command := filepath.Join(bin, "ffmpeg")
	atom := func(name, data string) []byte {
		return append(binary.BigEndian.AppendUint32(nil, uint32(8+len(data))), name+data...)
	}
	data := bytes.Join([][]byte{atom("ftyp", "M4A \x00\x00\x00\x00"), atom("mdat", "intro "+m.sfx)}, nil)
	if kind != "legacy missing original" {
		data = append(data, atom("mdat", "song "+m.sfx)...)
	}
	original := filepath.Join(m.extra, "song.m4a")
	copyPath := filepath.Join(m.primary, "copy.m4a")
	for _, path := range []string{original, copyPath} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stream := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	stored := stream
	if strings.HasPrefix(kind, "legacy") {
		var err error
		stored, err = tag.Sum(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.New()
	m.exec(`INSERT INTO tracks(id,title,duration_ms,file_path,file_size,format,audio_sha256)
		VALUES($1,'Song',1000,$2,$3,'M4A',decode($4,'hex'))`, id, original, len(data), stored)
	m.exec("INSERT INTO track_aliases(track_id,file_path) VALUES($1,$2)", id, copyPath)
	m.love(id)
	if kind == "legacy missing original" {
		if err := os.Remove(original); err != nil {
			t.Fatal(err)
		}
	}
	return id, copyPath, command, stream
}

func TestRemoveRootVerifiesOldRecordingsAndKeepsHistory(t *testing.T) {
	for _, start := range []string{"unmapped", "mapped", "legacy", "legacy missing original"} {
		t.Run(start, func(t *testing.T) {
			m := newMovedLibrary(t)
			id, copyPath, command, stream := oldRootRecording(t, m, start)
			remove := removalRequest(t, m)
			if err := os.WriteFile(command, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if start == "mapped" {
				data, err := os.ReadFile(copyPath)
				if err != nil {
					t.Fatal(err)
				}
				file := sha256.Sum256(data)
				m.exec(`INSERT INTO track_audio_files(track_id, file_sha256, audio_sha256)
					SELECT id, $2, audio_sha256 FROM tracks WHERE id=$1`, id, file[:])
			}
			if start == "unmapped" {
				body := remove(http.StatusConflict)
				if !strings.Contains(body, copyPath) || m.live()[id] != filepath.Join(m.extra, "song.m4a") {
					t.Fatalf("failed verification lost the track or omitted the copy: %s", body)
				}
				m.wantRefs(id, loved)
			}
			if start != "mapped" {
				if err := os.WriteFile(command, []byte("#!/bin/sh\necho SHA256="+stream+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			remove(http.StatusOK)
			m.wantOnly(id, copyPath)
			if p := m.rescan(); p.Errored.Load() != 0 || p.Inserted.Load() != 0 {
				t.Fatalf("rescan after removal had %d errors and %d inserts", p.Errored.Load(), p.Inserted.Load())
			}
			m.wantOnly(id, copyPath)
		})
	}
}

// An empty hash makes FFmpeg fail, so ingest can identify only the file bytes.
func wholeFileFFmpeg(t *testing.T) func(string) {
	t.Helper()
	if runtime.GOOS == "windows" || !ffsafe.HasFFmpeg() {
		t.Skip("requires a POSIX ffmpeg stand-in")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func(hash string) {
		t.Helper()
		script := "#!/bin/sh\nexit 1\n"
		if hash != "" {
			script = "#!/bin/sh\necho SHA256=" + hash + "\n"
		}
		if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func (m *movedLibrary) writeWholeFile(path, tag string) {
	m.t.Helper()
	if err := os.WriteFile(path, []byte(strings.Repeat(m.sfx, 128)+tag), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

func (m *movedLibrary) rescanWithoutNewTracks() {
	m.t.Helper()
	p := &ingest.RescanProgress{}
	if err := m.svc.RescanWithOptions(m.ctx, p, ingest.RescanOptions{Force: true}); err != nil || p.Errored.Load() != 0 || p.Inserted.Load() != 0 {
		m.t.Fatalf("forced scan inserted %d with %d errors, %v", p.Inserted.Load(), p.Errored.Load(), err)
	}
}

func TestRemoveRootRetaggedWholeFileCopy(t *testing.T) {
	for _, scenario := range []string{"retagged", "missing original", "changed original", "another track at copy", "changed during verification"} {
		t.Run(scenario, func(t *testing.T) {
			setHash := wholeFileFFmpeg(t)
			setHash("")
			m := newMovedLibrary(t)
			remove := removalRequest(t, m)
			original, copyPath := filepath.Join(m.extra, "song.ogg"), filepath.Join(m.primary, "copy.ogg")
			m.writeWholeFile(original, "")
			id := m.ingest(original)
			m.love(id)
			m.writeWholeFile(copyPath, "")
			if m.ingest(copyPath) != id {
				t.Fatal("duplicate did not record an alias")
			}
			m.writeWholeFile(copyPath, "new title")

			checkConflict := func() {
				t.Helper()
				if body := remove(http.StatusConflict); !strings.Contains(body, copyPath) || m.live()[id] != original {
					t.Fatalf("unverified copy omitted or original lost: %s", body)
				}
				m.wantRefs(id, loved)
			}
			checkConflict()
			if scenario == "another track at copy" {
				m.ingest(copyPath)
			}
			setHash(strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""))
			switch scenario {
			case "missing original":
				m.move(original, original+".gone")
			case "changed original":
				m.writeWholeFile(original, "different bytes")
			case "changed during verification":
				sep := string(filepath.Separator)
				plan, err := m.lib.PrepareRootPurge(m.ctx, m.extra+sep, nil, []string{m.primary + sep})
				if err != nil {
					t.Fatal(err)
				}
				m.writeWholeFile(original, "changed after the comparison")
				tx, err := m.pool.Begin(m.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(m.ctx)
				if _, err := plan.Apply(m.ctx, tx); !errors.Is(err, library.ErrUnverifiedCopies) {
					t.Fatalf("outdated comparison returned %v", err)
				}
				return
			case "retagged":
				remove(http.StatusOK)
				m.wantOnly(id, copyPath)
				for _, offline := range []bool{false, true} {
					if offline {
						setHash("")
					}
					m.rescanWithoutNewTracks()
					m.wantOnly(id, copyPath)
				}
				// The old bytes can also come back while FFmpeg is down.
				returned := filepath.Join(m.primary, "returned.ogg")
				m.writeWholeFile(returned, "")
				if m.ingest(returned) != id {
					t.Fatal("original bytes lost their association with the recording")
				}
				return
			}
			checkConflict()
		})
	}
}

func TestRemoveRootPrefersExactCopy(t *testing.T) {
	for _, order := range []string{"exact first", "exact last"} {
		for _, scenario := range []string{"FFmpeg offline", "drive gone", "FFmpeg restored"} {
			t.Run(order+"/"+scenario, func(t *testing.T) {
				setHash := wholeFileFFmpeg(t)
				setHash("")
				m := newMovedLibrary(t)
				remove := removalRequest(t, m)
				original := filepath.Join(m.extra, "song.ogg")
				m.writeWholeFile(original, "")
				id := m.ingest(original)
				m.love(id)
				// Rescans see the edited copy first, regardless of registration order.
				edited, exact := filepath.Join(m.primary, "a.ogg"), filepath.Join(m.primary, "z.ogg")
				copies := []string{exact, edited}
				if order == "exact last" {
					copies[0], copies[1] = edited, exact
				}
				for _, path := range copies {
					m.writeWholeFile(path, "")
					if m.ingest(path) != id {
						t.Fatalf("no alias for %s", path)
					}
				}
				m.writeWholeFile(edited, "new title")
				stream := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
				if scenario == "FFmpeg offline" {
					// The exact copy can't excuse a different track's unverifiable alias.
					other := filepath.Join(m.extra, "other.ogg")
					bad := filepath.Join(m.primary, "bad.ogg")
					m.writeWholeFile(other, "other")
					otherID := m.ingest(other)
					m.copyFile(other, bad, false)
					if m.ingest(bad) != otherID {
						t.Fatal("no alias for the other track")
					}
					m.writeWholeFile(bad, "other edited")
					body := remove(http.StatusConflict)
					if live := m.live(); !strings.Contains(body, bad) || live[id] != original || live[otherID] != other {
						t.Fatalf("failed removal changed tracks or omitted the bad copy: %v, %s", live, body)
					}
					m.remove(bad)
				} else {
					setHash(stream)
					if scenario == "drive gone" {
						m.remove(m.extra)
					}
				}
				remove(http.StatusOK)
				m.wantCopies(id, exact, edited)
				m.wantFiles(exact, edited)
				setHash(stream)
				m.rescanWithoutNewTracks()
				m.wantCopies(id, exact, edited)
			})
		}
	}
}

func TestRescanRetaggedCopyBeforeUnchangedOriginal(t *testing.T) {
	setHash := wholeFileFFmpeg(t)
	setHash("")
	m := newMovedLibrary(t)
	original, edited := filepath.Join(m.extra, "song.ogg"), filepath.Join(m.primary, "copy.ogg")
	m.writeWholeFile(original, "")
	id := m.ingest(original)
	m.love(id)
	m.writeWholeFile(edited, "")
	if m.ingest(edited) != id {
		t.Fatal("duplicate did not record an alias")
	}
	// A successful probe would have made the original eligible to skip.
	info, err := os.Stat(original)
	if err != nil {
		t.Fatal(err)
	}
	m.exec(`UPDATE tracks SET duration_ms = 1000, ingested_file_path = file_path,
		ingested_file_size = $2, ingested_mtime_ns = $3 WHERE id = $1`, id, info.Size(), info.ModTime().UnixNano())
	m.writeWholeFile(edited, "new title")
	setHash(strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""))
	p := m.rescan()
	if p.Total.Load() != 2 || p.Processed.Load() != 2 || p.Errored.Load() != 0 || p.Inserted.Load() != 0 {
		t.Fatalf("total=%d processed=%d errors=%d inserted=%d", p.Total.Load(), p.Processed.Load(), p.Errored.Load(), p.Inserted.Load())
	}
	m.wantCopies(id, original, edited)
}

func TestRemoveRootNeedsAnAccessibleDriveAndComparableAudio(t *testing.T) {
	m := newMovedLibrary(t)
	remove := removalRequest(t, m)
	original := m.write(m.extra, "song.flac", "Song")
	id := m.ingest(original)
	m.love(id)
	path := m.write(m.primary, "copy.flac", "Song")
	if m.ingest(path) != id {
		t.Fatal("no alias")
	}
	check := func() {
		t.Helper()
		if body := remove(http.StatusConflict); !strings.Contains(body, path) || m.live()[id] != original {
			t.Fatalf("unverified copy omitted or original lost: %s", body)
		}
		m.wantRefs(id, loved)
	}
	m.move(m.primary, m.primary+".offline")
	check()
	m.move(m.primary+".offline", m.primary)
	m.exec("UPDATE tracks SET audio_sha256=$2 WHERE id=$1", id, id[:])
	check()
}

func TestRemoveRootRechecksFilesAndAliases(t *testing.T) {
	for _, change := range []string{"replaced", "mtime restored", "reappeared", "new alias", "changed audio identity"} {
		t.Run(change, func(t *testing.T) {
			m := newMovedLibrary(t)
			original := m.write(m.extra, "song.flac", "Song")
			id := m.ingest(original)
			path := m.write(m.primary, "copy.flac", "Song")
			if m.ingest(path) != id {
				t.Fatal("no alias")
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if change == "reappeared" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			sep := string(filepath.Separator)
			plan, err := m.lib.PrepareRootPurge(m.ctx, m.extra+sep, nil, []string{m.primary + sep})
			if err != nil {
				t.Fatal(err)
			}
			want := library.ErrUnverifiedCopies
			switch change {
			case "replaced", "mtime restored":
				if change == "replaced" {
					m.move(path, path+".old")
				} else if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
					t.Skip("no change time on this platform")
				} else {
					time.Sleep(10 * time.Millisecond)
				}
				if err := os.WriteFile(path, make([]byte, before.Size()), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
					t.Fatal(err)
				}
			case "reappeared":
				m.write(m.primary, "copy.flac", "Song")
			case "new alias":
				want = library.ErrRootPurgeChanged
				m.exec("INSERT INTO track_aliases(track_id,file_path) VALUES($1,$2)", id, m.write(m.primary, "other.flac", "Song"))
			case "changed audio identity":
				want = library.ErrRootPurgeChanged
				m.exec("UPDATE tracks SET audio_sha256=$2 WHERE id=$1", id, id[:])
			}
			tx, err := m.pool.Begin(m.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(m.ctx)
			if _, err := plan.Apply(m.ctx, tx); !errors.Is(err, want) {
				t.Fatalf("applying outdated verification returned %v, want %v", err, want)
			}
		})
	}
}

func TestRemoveRootVerificationPrecedesLocksAndShortTransaction(t *testing.T) {
	m := newMovedLibrary(t)
	id, path, command, stream := oldRootRecording(t, m, "unmapped")
	started := filepath.Join(t.TempDir(), "started")
	t.Setenv("HASH_STARTED", started)
	// The simulated hash alone outlasts the whole write deadline.
	script := "#!/bin/sh\n: > \"$HASH_STARTED\"\nsleep 1\necho SHA256=" + stream + "\n"
	if err := os.WriteFile(command, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()
	var plan *library.RootPurge
	done := make(chan error, 1)
	go func() {
		var err error
		plan, err = m.lib.PrepareRootPurge(ctx, m.extra+sep, nil, []string{m.primary + sep})
		done <- err
	}()
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("verification ended before hashing: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := m.pool.Exec(ctx, "SELECT id FROM tracks WHERE id=$1 FOR UPDATE NOWAIT", id); err != nil {
		t.Fatalf("track locked during verification: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	writeCtx, stop := context.WithTimeout(m.ctx, 500*time.Millisecond)
	defer stop()
	tx, err := m.pool.Begin(writeCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(m.ctx)
	if n, err := plan.Apply(writeCtx, tx); err != nil || n != 0 {
		t.Fatalf("purged %d tracks with error %v", n, err)
	}
	if err := tx.Commit(writeCtx); err != nil {
		t.Fatal(err)
	}
	m.wantOnly(id, path)
}
