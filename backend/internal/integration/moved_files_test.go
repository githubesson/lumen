package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
)

// movedLibrary is a library with a primary and a read-only root, whose files
// the tests move around, and a listener with a playlist.
type movedLibrary struct {
	t              *testing.T
	ctx            context.Context
	pool           *pgxpool.Pool
	lib            *library.Store
	svc            *ingest.Service
	primary, extra string
	roots          []string
	sfx            string
	user, playlist uuid.UUID
	entries        int
}

func newMovedLibrary(t *testing.T) *movedLibrary {
	t.Helper()
	ctx, pool := openRedteamDB(t)
	m := &movedLibrary{
		t: t, ctx: ctx, pool: pool, lib: library.NewStore(pool),
		primary: t.TempDir(), extra: t.TempDir(), sfx: uuid.NewString()[:8],
		user: redteamUser(t, ctx, pool),
	}
	m.roots = []string{m.primary, m.extra}
	m.svc = &ingest.Service{
		DB: pool, Library: m.lib, Storage: storage.NewLocal(m.primary), MusicRoot: m.primary,
		Roots:  func(context.Context) []string { return m.roots },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := pool.QueryRow(ctx, `INSERT INTO playlists(owner_id, name) VALUES ($1, 'Moved') RETURNING id`, m.user).Scan(&m.playlist); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path,$1) OR starts_with(file_path,$2)`, m.primary, m.extra)
		pool.Exec(bg, `DELETE FROM albums a WHERE title LIKE '%'||$1 AND NOT EXISTS(SELECT 1 FROM tracks t WHERE t.album_id=a.id)`, m.sfx)
		pool.Exec(bg, `DELETE FROM artists WHERE name LIKE '%'||$1`, m.sfx)
		pool.Exec(bg, `DELETE FROM playlists WHERE owner_id = $1`, m.user) // or the user can't go
	})
	return m
}

// write puts a tagged song at root/rel. Songs with the same name share audio.
func (m *movedLibrary) write(root, rel, name string) string {
	m.t.Helper()
	path := filepath.Join(root, rel)
	writeFLAC(m.t, path, name+" "+m.sfx, "TITLE="+name, "ARTIST=Artist "+m.sfx, "ALBUM=Album "+m.sfx)
	return path
}

func (m *movedLibrary) ingest(path string) uuid.UUID {
	m.t.Helper()
	out := m.svc.IngestFile(m.ctx, path)
	if out.Err != nil || out.TrackID == uuid.Nil {
		m.t.Fatalf("ingest %s: %+v", path, out)
	}
	return out.TrackID
}

func (m *movedLibrary) exec(sql string, args ...any) {
	m.t.Helper()
	if _, err := m.pool.Exec(m.ctx, sql, args...); err != nil {
		m.t.Fatal(err)
	}
}

// love gives a track everything a listener can attach to it.
func (m *movedLibrary) love(id uuid.UUID) {
	m.t.Helper()
	m.exec(`INSERT INTO playlist_tracks(playlist_id, position, track_id) VALUES ($1, $2, $3)`, m.playlist, m.entries, id)
	m.entries++
	m.exec(`INSERT INTO user_track_stats(user_id, track_id, play_count, rating, favorited, favorited_at, last_played_at)
		VALUES ($1, $2, 3, 4, TRUE, NOW(), NOW())`, m.user, id)
	m.exec(`INSERT INTO play_history(user_id, track_id) VALUES ($1, $2)`, m.user, id)
}

const loved = "1 playlist entries, 3 plays, rated 4, favorited, 1 in history"

func (m *movedLibrary) refs(id uuid.UUID) string {
	m.t.Helper()
	var entries, plays, rating, history int
	var favorited bool
	if err := m.pool.QueryRow(m.ctx, `
		SELECT (SELECT COUNT(*) FROM playlist_tracks WHERE track_id = $1),
		       COALESCE((SELECT play_count FROM user_track_stats WHERE track_id = $1), 0),
		       COALESCE((SELECT rating FROM user_track_stats WHERE track_id = $1), 0),
		       COALESCE((SELECT favorited FROM user_track_stats WHERE track_id = $1), FALSE),
		       (SELECT COUNT(*) FROM play_history WHERE track_id = $1)`, id).
		Scan(&entries, &plays, &rating, &favorited, &history); err != nil {
		m.t.Fatal(err)
	}
	out := fmt.Sprintf("%d playlist entries, %d plays, rated %d", entries, plays, rating)
	if favorited {
		out += ", favorited"
	}
	return fmt.Sprintf("%s, %d in history", out, history)
}

func (m *movedLibrary) move(from, to string) {
	m.t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		m.t.Fatal(err)
	}
	if err := os.Rename(from, to); err != nil {
		m.t.Fatal(err)
	}
}

func (m *movedLibrary) rescan() *ingest.RescanProgress {
	m.t.Helper()
	p := &ingest.RescanProgress{}
	if err := m.svc.Rescan(m.ctx, p); err != nil {
		m.t.Fatal(err)
	}
	return p
}

// live lists the library's tracks as "path" by id, for the files under the
// two roots.
func (m *movedLibrary) live() map[uuid.UUID]string {
	m.t.Helper()
	rows, err := m.pool.Query(m.ctx, `SELECT id, file_path FROM tracks
		WHERE deleted_at IS NULL AND (starts_with(file_path,$1) OR starts_with(file_path,$2))`, m.primary, m.extra)
	if err != nil {
		m.t.Fatal(err)
	}
	defer rows.Close()
	out := map[uuid.UUID]string{}
	for rows.Next() {
		var id uuid.UUID
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			m.t.Fatal(err)
		}
		out[id] = path
	}
	return out
}

// wantOnly checks that id is the only track left, plays from path, kept
// everything attached to it and lists no other file.
func (m *movedLibrary) wantOnly(id uuid.UUID, path string) {
	m.t.Helper()
	if live := m.live(); len(live) != 1 || live[id] != path {
		m.t.Fatalf("library = %v, want only %s at %s", live, id, path)
	}
	if got := m.refs(id); got != loved {
		m.t.Fatalf("track has %s; want %s", got, loved)
	}
	if s := snapshotTrack(m.t, m.ctx, m.pool, id); len(s.Aliases) != 0 {
		m.t.Fatalf("track lists other files: %v", s.Aliases)
	}
	if _, err := os.Stat(path); err != nil {
		m.t.Fatalf("the file is gone: %v", err)
	}
}

// The watcher can see a file and several of its parent folders in one burst.
// Each track must appear once, including both recordings at a contested path.
func TestWatcherTrackPathLookups(t *testing.T) {
	m := newMovedLibrary(t)
	add := func(path string) uuid.UUID {
		t.Helper()
		id := redteamTrack(t, m.ctx, m.pool, nil, nil)
		m.exec(`UPDATE tracks SET file_path = $2 WHERE id = $1`, id, path)
		return id
	}
	album := m.primary + "/live%_/"
	disc := album + "disc/"
	song, upload, single := disc+"song.flac", album+"upload.flac", m.primary+"/single.flac"
	first, second := add(song), add(song)
	if first.String() > second.String() {
		first, second = second, first
	}
	personal, deleted, remote := add(upload), add(album+"deleted.flac"), add(album+"remote.flac")
	m.exec(`UPDATE tracks SET owner_id = $2 WHERE id = $1`, personal, m.user)
	m.exec(`UPDATE tracks SET deleted_at = NOW() WHERE id = $1`, deleted)
	m.exec(`UPDATE tracks SET source = 'tidal' WHERE id = $1`, remote)
	m.exec(`UPDATE tracks SET ingested_file_size = 42, ingested_mtime_ns = 123 WHERE id = $1`, add(single))
	add(m.primary + "/live12/song.flac") // % and _ in a folder name are literal
	m.exec(`INSERT INTO track_aliases(track_id, file_path) VALUES
		($1,'other.flac'), ($2,'z.flac'), ($2,'a.flac'), ($3,'personal.flac'), ($4,'deleted.flac'), ($5,'remote.flac')`,
		second, first, personal, deleted, remote)

	wantCopies := []library.TrackCopy{
		{TrackID: first, Path: "z.flac"}, {TrackID: first, Path: "a.flac"}, {TrackID: second, Path: "other.flac"},
	}
	wantFiles := []library.TrackFile{
		{Path: song}, {Path: song}, {Path: upload},
		{Path: single, Fingerprint: &library.IngestFingerprint{Size: 42, MTimeNS: 123}},
	}
	check := func(paths, folders []string, files []library.TrackFile, copies []library.TrackCopy) {
		t.Helper()
		if got, err := m.lib.TrackFilesAt(m.ctx, paths, folders); err != nil || !reflect.DeepEqual(got, files) {
			t.Errorf("TrackFilesAt = %+v, %v, want %+v", got, err, files)
		}
		if got, err := m.lib.OtherCopies(m.ctx, paths, folders); err != nil || !reflect.DeepEqual(got, copies) {
			t.Errorf("OtherCopies = %+v, %v, want %+v", got, err, copies)
		}
	}
	folders := []string{disc, album, disc}
	check(nil, nil, wantFiles[:0], wantCopies[:0])
	check([]string{song, song}, nil, wantFiles[:2], wantCopies)
	check(nil, folders, wantFiles[:3], wantCopies)
	check([]string{single, song, single}, folders, wantFiles, wantCopies)
}

// Files moved while the server was off are only seen by the next rescan.
func TestRescanFollowsAMovedFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		from func(m *movedLibrary) string // the root the file is in
		to   func(m *movedLibrary) string // where it goes
	}{
		{"within the primary root", func(m *movedLibrary) string { return m.primary },
			func(m *movedLibrary) string { return filepath.Join(m.primary, "new", "renamed.flac") }},
		{"into a read-only root", func(m *movedLibrary) string { return m.primary },
			func(m *movedLibrary) string { return filepath.Join(m.extra, "song.flac") }},
		{"out of a read-only root", func(m *movedLibrary) string { return m.extra },
			func(m *movedLibrary) string { return filepath.Join(m.primary, "song.flac") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			old := m.write(tc.from(m), "old/song.flac", "Song")
			id := m.ingest(old)
			m.love(id)
			moved := tc.to(m)
			m.move(old, moved)
			// Nothing is left of the folder, and in a root of its own nothing
			// of the root's contents.
			if err := os.Remove(filepath.Dir(old)); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if p := m.rescan(); p.Inserted.Load() != 0 || p.Pruned.Load() != 0 {
					t.Errorf("rescan inserted %d and pruned %d", p.Inserted.Load(), p.Pruned.Load())
				}
				m.wantOnly(id, moved)
			}
		})
	}
}

func TestRescanFollowsARenamedFolder(t *testing.T) {
	m := newMovedLibrary(t)
	const songs = 300
	want := map[uuid.UUID]string{}
	for i := range songs {
		rel := fmt.Sprintf("cd%d/%03d.flac", i%2+1, i)
		id := m.ingest(m.write(m.primary, "album/"+rel, fmt.Sprintf("Song %d", i)))
		m.love(id)
		want[id] = filepath.Join(m.primary, "Album (Deluxe)", rel)
	}
	m.move(filepath.Join(m.primary, "album"), filepath.Join(m.primary, "Album (Deluxe)"))
	m.rescan()
	if got := m.live(); !maps.Equal(got, want) {
		t.Fatalf("%d tracks after the rename, want the same %d at their new paths", len(got), len(want))
	}
	for id := range want {
		if got := m.refs(id); got != loved {
			t.Fatalf("track has %s; want %s", got, loved)
		}
	}
}

// Files renumbered while the server was off take over each other's names, so
// a track's old name holds another song. Every one used to look like a
// duplicate of the next and was removed.
func TestRescanFollowsFilesThatSwappedNames(t *testing.T) {
	m := newMovedLibrary(t)
	names := []string{"One", "Two", "Three"}
	path := func(i int) string { return filepath.Join(m.primary, fmt.Sprintf("%02d.flac", i)) }
	ids := map[string]uuid.UUID{}
	for i, name := range names {
		ids[name] = m.ingest(m.write(m.primary, fmt.Sprintf("%02d.flac", i+1), name))
		m.love(ids[name])
	}
	// One goes to the end, the others move up.
	m.move(path(1), path(4))
	m.move(path(2), path(1))
	m.move(path(3), path(2))
	m.move(path(4), path(3))
	m.rescan()
	want := map[uuid.UUID]string{ids["Two"]: path(1), ids["Three"]: path(2), ids["One"]: path(3)}
	for _, p := range want {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a rename lost a file: %v", err)
		}
	}
	if got := m.live(); !maps.Equal(got, want) {
		t.Fatalf("library = %v, want %v", got, want)
	}
	for _, id := range ids {
		if got := m.refs(id); got != loved {
			t.Errorf("track has %s; want %s", got, loved)
		}
	}
}

// A root that is only out of reach has not lost its files.
func TestRescanLeavesTracksOfAnUnavailableRoot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		away      func(root string) error
		back      func(root string) error
		skipsRoot bool
	}{
		{"not mounted", func(root string) error { return os.Rename(root, root+" away") },
			func(root string) error { return os.Rename(root+" away", root) }, false},
		{"unreadable", func(root string) error { return os.Chmod(root, 0) },
			func(root string) error { return os.Chmod(root, 0o700) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipsRoot && os.Getuid() == 0 {
				t.Skip("root reads everything")
			}
			m := newMovedLibrary(t)
			drive := filepath.Join(t.TempDir(), "drive")
			m.roots = append(m.roots, drive)
			t.Cleanup(func() {
				tc.back(drive)
				m.pool.Exec(context.Background(), `DELETE FROM tracks WHERE starts_with(file_path,$1)`, drive)
			})
			old := m.write(drive, "song.flac", "Song")
			id := m.ingest(old)
			m.love(id)
			if err := tc.away(drive); err != nil {
				t.Fatal(err)
			}
			twin := m.write(m.primary, "copy.flac", "Song")
			m.rescan()
			var path string
			if err := m.pool.QueryRow(m.ctx, `SELECT file_path FROM tracks WHERE id = $1 AND deleted_at IS NULL`, id).Scan(&path); err != nil || path != old {
				t.Fatalf("track plays %q (%v), want %q still", path, err, old)
			}
			if err := tc.back(drive); err != nil {
				t.Fatal(err)
			}
			m.rescan()
			if err := m.pool.QueryRow(m.ctx, `SELECT file_path FROM tracks WHERE id = $1 AND deleted_at IS NULL`, id).Scan(&path); err != nil || path != old {
				t.Fatalf("track plays %q (%v), want %q still", path, err, old)
			}
			if got := m.refs(id); got != loved {
				t.Errorf("track has %s; want %s", got, loved)
			}
			for _, p := range []string{old, twin} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("a file was removed: %v", err)
				}
			}
		})
	}
}

// Files moved out of a folder that then stops being, or already stopped
// being, a music root.
func TestAFileMovedOutOfARemovedRoot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		purged bool
	}{{"its tracks purged", true}, {"its tracks kept", false}} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			old := m.write(m.extra, "song.flac", "Song")
			id := m.ingest(old)
			m.love(id)
			m.roots = []string{m.primary}
			if tc.purged {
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
				if n, err := plan.Apply(m.ctx, tx); err != nil || n != 1 {
					t.Fatalf("purged %d tracks, %v", n, err)
				}
				if err := tx.Commit(m.ctx); err != nil {
					t.Fatal(err)
				}
			}
			moved := filepath.Join(m.primary, "song.flac")
			m.move(old, moved)
			m.rescan()
			m.wantOnly(id, moved)
		})
	}
}

// A soft-deleted track comes back with its file rather than as a new one,
// however long ago the old file went.
func TestAMovedFileRevivesItsDeletedTrack(t *testing.T) {
	for name, find := range map[string]func(m *movedLibrary, path string){
		"found by an event": func(m *movedLibrary, path string) { m.ingest(path) },
		"found by a rescan": func(m *movedLibrary, _ string) { m.rescan() },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovedLibrary(t)
			old := m.write(m.primary, "old/song.flac", "Song")
			id := m.ingest(old)
			m.love(id)
			moved := filepath.Join(m.primary, "new.flac")
			m.move(old, moved)
			if err := m.lib.SoftDeleteByPath(m.ctx, old); err != nil {
				t.Fatal(err)
			}
			m.exec(`UPDATE tracks SET deleted_at = NOW() - INTERVAL '1 day' WHERE id = $1`, id)
			find(m, moved)
			m.wantOnly(id, moved)
		})
	}

	t.Run("deleted while a rescan runs", func(t *testing.T) {
		m := newMovedLibrary(t)
		old := m.write(m.primary, "old/song.flac", "Song")
		id := m.ingest(old)
		m.love(id)
		moved := filepath.Join(m.primary, "new.flac")
		m.move(old, moved)
		calls := 0
		m.svc.Roots = func(context.Context) []string {
			if calls++; calls == 2 { // the rescan's first file
				if err := m.lib.SoftDeleteByPath(m.ctx, old); err != nil {
					t.Error(err)
				}
			}
			return m.roots
		}
		m.rescan()
		m.wantOnly(id, moved)
	})
}

// The folder a drive gets mounted on is there without the drive, but empty.
func TestAnEmptyMountPointDoesNotCountAsMoved(t *testing.T) {
	m := newMovedLibrary(t)
	old := m.write(m.extra, "song.flac", "Song")
	id := m.ingest(old)
	away := m.extra + " away"
	if err := os.Rename(m.extra, away); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(away) })
	if err := os.Mkdir(m.extra, 0o700); err != nil {
		t.Fatal(err)
	}
	twin := m.write(m.primary, "copy.flac", "Song")
	if got := m.ingest(twin); got != id {
		t.Errorf("the copy is track %s, want %s", got, id)
	}
	if got := m.live()[id]; got != old {
		t.Errorf("track plays %q, want %q still", got, old)
	}
	if _, err := os.Stat(twin); err != nil {
		t.Errorf("the only copy within reach was removed: %v", err)
	}
}

// An event for a file that has moved on by the time it's handled.
func TestAStaleEventKeepsTheTrackOfAMovedFile(t *testing.T) {
	m := newMovedLibrary(t)
	old := m.write(m.primary, "old/song.flac", "Song")
	id := m.ingest(old)
	m.love(id)
	moved := filepath.Join(m.primary, "new.flac")
	m.move(old, moved)
	if out := m.svc.IngestFile(m.ctx, old); !out.Skipped {
		t.Fatalf("ingest of a missing file: %+v", out)
	}
	m.ingest(moved)
	m.wantOnly(id, moved)
}

// A moved file the rescan couldn't see: its track leaves the library, and
// comes back with everything once the file is found.
func TestATrackIsKeptUntilItsMovedFileIsFound(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	m := newMovedLibrary(t)
	old := m.write(m.primary, "song.flac", "Song")
	m.ingest(m.write(m.primary, "other.flac", "Other"))
	id := m.ingest(old)
	m.love(id)
	locked := filepath.Join(m.primary, "locked")
	moved := filepath.Join(locked, "song.flac")
	m.move(old, moved)
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	if p := m.rescan(); p.Pruned.Load() != 1 {
		t.Errorf("pruned %d, want 1", p.Pruned.Load())
	}
	if path, ok := m.live()[id]; ok {
		t.Fatalf("the track is still there at %s", path)
	}
	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	m.rescan()
	if got := m.live()[id]; got != moved {
		t.Fatalf("track plays %q, want %q", got, moved)
	}
	if got := m.refs(id); got != loved {
		t.Errorf("track has %s; want %s", got, loved)
	}
}

func TestRescanDropsAFileThatIsReallyGone(t *testing.T) {
	m := newMovedLibrary(t)
	old := m.write(m.primary, "song.flac", "Song")
	m.ingest(m.write(m.primary, "other.flac", "Other"))
	id := m.ingest(old)
	m.love(id)
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if p := m.rescan(); p.Pruned.Load() != 1 {
		t.Errorf("pruned %d, want 1", p.Pruned.Load())
	}
	if len(m.live()) != 1 {
		t.Fatalf("library = %v, want only the other song", m.live())
	}
	// It is out of sight for good, unless the file turns up again.
	if p := m.rescan(); p.Pruned.Load() != 0 {
		t.Errorf("pruned %d again", p.Pruned.Load())
	}
	back := m.write(m.primary, "found.flac", "Song")
	m.rescan()
	if got := m.live()[id]; got != back {
		t.Fatalf("track plays %q, want %q", got, back)
	}
	if got := m.refs(id); got != loved {
		t.Errorf("track has %s; want %s", got, loved)
	}
}

// Before moves were followed, a moved file became a new track and the old one
// stayed behind, deleted but with its playlist entries.
func TestRescanHandsOverWhatAnEarlierMoveLeftBehind(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.write(m.primary, "song.flac", "Song")
	id := m.ingest(path)
	old := uuid.New()
	m.exec(`INSERT INTO tracks(id, title, duration_ms, file_path, file_size, format, audio_sha256, deleted_at)
		SELECT $1, title, duration_ms, $2, file_size, format, audio_sha256, NOW() FROM tracks WHERE id = $3`,
		old, filepath.Join(m.primary, "before.flac"), id)
	m.love(old)
	m.rescan()
	m.wantOnly(id, path)
}

func TestAMovedFileKeepsEditsAndTakesFullerTags(t *testing.T) {
	m := newMovedLibrary(t)
	title := "Edited " + m.sfx
	edited := m.write(m.primary, "edited.flac", "Edited")
	editedID := m.ingest(edited)
	if err := m.lib.UpdateTrack(m.ctx, editedID, library.TrackPatch{Title: &title}); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(m.primary, "bare.flac")
	writeFLAC(t, bare, "Bare "+m.sfx)
	bareID := m.ingest(bare)
	for _, from := range []string{edited, bare} {
		if err := os.Remove(from); err != nil {
			t.Fatal(err)
		}
	}
	m.write(m.primary, "new/edited.flac", "Edited")
	tagged := m.write(m.primary, "new/tagged.flac", "Bare")
	m.rescan()
	if s := snapshotTrack(t, m.ctx, m.pool, editedID); s.Title != title || s.Album != "Album "+m.sfx || len(s.Aliases) != 0 {
		t.Errorf("edited track = %+v", s)
	}
	want := trackSnapshot{Title: "Bare", FilePath: tagged, Album: "Album " + m.sfx, Artists: []string{"Artist " + m.sfx + ":primary"}, Aliases: []string{}}
	if s := snapshotTrack(t, m.ctx, m.pool, bareID); !reflect.DeepEqual(s, want) {
		t.Errorf("tagged track = %+v, want %+v", s, want)
	}
}

// fileTags are the tags a track can show, "" and 0 where it shows none.
type fileTags struct {
	Title, Artists, Album, Genre, Composer, Comments, ISRC string
	TrackNo, DiscNo, Year                                  int
}

func (m *movedLibrary) shown(id uuid.UUID) fileTags {
	m.t.Helper()
	var f fileTags
	if err := m.pool.QueryRow(m.ctx, `
		SELECT t.title, COALESCE((SELECT STRING_AGG(ar.name || ':' || ta.role, ', ' ORDER BY ta.position)
		                          FROM track_artists ta JOIN artists ar ON ar.id = ta.artist_id WHERE ta.track_id = t.id), ''),
		       COALESCE(a.title, ''), COALESCE(t.genre, ''), COALESCE(t.composer, ''), COALESCE(t.comments, ''),
		       COALESCE(t.isrc, ''), COALESCE(t.track_no, 0), COALESCE(t.disc_no, 0), COALESCE(t.year, 0)
		FROM tracks t LEFT JOIN albums a ON a.id = t.album_id WHERE t.id = $1`, id).
		Scan(&f.Title, &f.Artists, &f.Album, &f.Genre, &f.Composer, &f.Comments, &f.ISRC, &f.TrackNo, &f.DiscNo, &f.Year); err != nil {
		m.t.Fatal(err)
	}
	return f
}

// retag writes the song with that audio at path, as a tag editor leaves it:
// with new tags and a later time than the file it was.
func (m *movedLibrary) retag(path, audio string, tags ...string) {
	m.t.Helper()
	writeFLAC(m.t, path, audio+" "+m.sfx, tags...)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		m.t.Fatal(err)
	}
}

// own makes tags this test's, for the cleanup to find.
func (m *movedLibrary) own(tags ...string) []string {
	out := make([]string, len(tags))
	for i, tag := range tags {
		out[i] = tag + " " + m.sfx
	}
	return out
}

// Tag editors correct a file and rename it in one go, and people replace a
// badly tagged file by a better one. Either way the corrections show.
func TestARewrittenFileBringsItsTags(t *testing.T) {
	for _, tc := range []struct {
		name string
		// replace takes old away and puts the song back with other tags.
		replace func(m *movedLibrary, old string, retag func(path string)) string
	}{
		{"renamed", func(m *movedLibrary, old string, retag func(string)) string {
			path := filepath.Join(m.primary, "Right", "song.flac")
			m.move(old, path)
			retag(path)
			m.rescan()
			return path
		}},
		{"deleted, then added again", func(m *movedLibrary, old string, retag func(string)) string {
			if err := os.Remove(old); err != nil {
				m.t.Fatal(err)
			}
			m.rescan() // hides the track
			path := filepath.Join(m.primary, "better.flac")
			retag(path)
			m.rescan()
			return path
		}},
		{"deleted, then added again under its name", func(m *movedLibrary, old string, retag func(string)) string {
			if err := os.Remove(old); err != nil {
				m.t.Fatal(err)
			}
			m.rescan()
			retag(old)
			m.ingest(old)
			return old
		}},
		{"copied, then deleted", func(m *movedLibrary, old string, retag func(string)) string {
			path := filepath.Join(m.extra, "song.flac")
			retag(path)
			m.ingest(path)
			if err := os.Remove(old); err != nil {
				m.t.Fatal(err)
			}
			m.rescan()
			return path
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			m.write(m.primary, "unrelated.flac", "Unrelated")
			m.rescan()
			artist, right := "Artist "+m.sfx, "Right artist "+m.sfx

			old := filepath.Join(m.primary, "wrong.flac")
			writeFLAC(t, old, "Song "+m.sfx, "TITLE=Wrong", "ARTIST="+artist, "ALBUM=Album "+m.sfx, "TRACKNUMBER=9", "DISCNUMBER=2",
				"GENRE=Noise", "DATE=1900", "COMPOSER=Composer "+m.sfx, "COMMENT=ripped", "ISRC=QQAAA0000001")
			id := m.ingest(old)
			m.love(id)
			path := tc.replace(m, old, func(path string) {
				m.retag(path, "Song", "TITLE=Right", "ARTIST="+right, "ALBUM=Right album "+m.sfx, "TRACKNUMBER=3", "DATE=1999")
			})
			want := fileTags{Title: "Right", Artists: right + ":primary", Album: "Right album " + m.sfx, TrackNo: 3, Year: 1999, ISRC: "QQAAA0000001"}
			if got := m.shown(id); got != want {
				t.Errorf("track shows %+v, want %+v", got, want)
			}
			if got := m.live(); got[id] != path || len(got) != 2 {
				t.Errorf("library = %v, want %s at %s", got, id, path)
			}
			if got := m.refs(id); got != loved {
				t.Errorf("track has %s; want %s", got, loved)
			}
			if s := snapshotTrack(t, m.ctx, m.pool, id); len(s.Aliases) != 0 {
				t.Errorf("track lists other files: %v", s.Aliases)
			}
			m.rescan()
			if got := m.shown(id); got != want {
				t.Errorf("after another rescan the track shows %+v, want %+v", got, want)
			}
		})
	}
}

// Tag editors leave room for changes, so the size often stays the same. And
// where neither says who or what album, the file still knows its title.
func TestARewrittenFileOfTheSameSizeBringsItsTitle(t *testing.T) {
	m := newMovedLibrary(t)
	old, path := filepath.Join(m.primary, "wrong.flac"), filepath.Join(m.primary, "right.flac")
	writeFLAC(t, old, "Song "+m.sfx, "TITLE=Wrong")
	id := m.ingest(old)
	m.love(id)
	m.move(old, path)
	m.retag(path, "Song", "TITLE=Right")
	m.rescan()
	if got, want := m.shown(id), (fileTags{Title: "Right", Album: library.CatchAllAlbum}); got != want {
		t.Errorf("track shows %+v, want %+v", got, want)
	}
	m.wantOnly(id, path)
}

// What a track shows stays when its file only moves, and when a rewritten
// file has nothing better to offer.
func TestAMovedFileKeepsWhatItsTrackShows(t *testing.T) {
	better := []string{"TITLE=Better", "ARTIST=Better", "ALBUM=Better", "GENRE=Better"}
	for _, tc := range []struct {
		name string
		// tags of the file first ingested; prepare changes what is shown.
		tags    []string
		prepare func(m *movedLibrary, id uuid.UUID)
		after   func(m *movedLibrary, path string) // the move
	}{
		{"just moved, with an attached TIDAL album", []string{"TITLE=Song", "ARTIST=Artist", "ALBUM=Album"}, func(m *movedLibrary, id uuid.UUID) {
			if err := m.lib.ApplyTIDALAlbum(m.ctx, id, library.TIDALAlbumFields{Title: "TIDAL " + m.sfx, Artist: "Artist " + m.sfx, Year: 2001, TrackNo: 7, DiscNo: 1}); err != nil {
				m.t.Fatal(err)
			}
		}, nil},
		{"just moved, to a drive with coarse times", []string{"TITLE=Song", "ARTIST=Artist", "ALBUM=Album"}, func(m *movedLibrary, id uuid.UUID) {
			if err := m.lib.ApplyTIDALAlbum(m.ctx, id, library.TIDALAlbumFields{Title: "TIDAL " + m.sfx, Artist: "Artist " + m.sfx}); err != nil {
				m.t.Fatal(err)
			}
		}, func(m *movedLibrary, path string) {
			info, err := os.Stat(path)
			if err != nil {
				m.t.Fatal(err)
			}
			if at := info.ModTime().Truncate(2 * time.Second); os.Chtimes(path, at, at) != nil {
				m.t.Fatal("setting the time failed")
			}
		}},
		{"just moved, with an importer's tags", []string{"TITLE=Song"}, func(m *movedLibrary, id uuid.UUID) {
			title, genre, artists := "Imported", "Leak", []string{"Importer " + m.sfx}
			if err := m.lib.UpdateTrack(m.ctx, id, library.TrackPatch{Title: &title, Genre: &genre, Artists: &artists}); err != nil {
				m.t.Fatal(err)
			}
		}, nil},
		{"rewritten, but edited in the app", []string{"TITLE=Song", "ARTIST=Artist", "ALBUM=Album"}, func(m *movedLibrary, id uuid.UUID) {
			title := "Edited"
			if err := m.lib.UpdateTrack(m.ctx, id, library.TrackPatch{Title: &title}); err != nil {
				m.t.Fatal(err)
			}
		}, func(m *movedLibrary, path string) { m.retag(path, "Song", m.own(better...)...) }},
		{"rewritten, without an album", []string{"TITLE=Song", "ARTIST=Artist", "ALBUM=Album"}, nil,
			func(m *movedLibrary, path string) { m.retag(path, "Song", m.own(better[:2]...)...) }},
		{"rewritten, without artists", []string{"TITLE=Song", "ARTIST=Artist", "ALBUM=Album"}, nil,
			func(m *movedLibrary, path string) { m.retag(path, "Song", m.own(better[0], better[2])...) }},
		{"rewritten, without tags", []string{"TITLE=Song", "ARTIST=Artist"}, nil,
			func(m *movedLibrary, path string) { m.retag(path, "Song") }},
		{"rewritten, but it isn't known what the file was", []string{"TITLE=Song", "ARTIST=Artist", "ALBUM=Album"}, func(m *movedLibrary, id uuid.UUID) {
			m.fromBefore(id, time.Now().AddDate(-30, 0, 0))
		}, func(m *movedLibrary, path string) { m.retag(path, "Song", m.own(better...)...) }},
	} {
		for _, revived := range []bool{false, true} {
			name := tc.name
			if revived {
				name += ", after its track was hidden"
			}
			t.Run(name, func(t *testing.T) {
				m := newMovedLibrary(t)
				old := filepath.Join(m.primary, "song.flac")
				writeFLAC(t, old, "Song "+m.sfx, m.own(tc.tags...)...)
				id := m.ingest(old)
				if tc.prepare != nil {
					tc.prepare(m, id)
				}
				m.love(id)
				want := m.shown(id)
				path := filepath.Join(m.primary, "moved", "song.flac")
				m.move(old, path)
				if tc.after != nil {
					tc.after(m, path)
				}
				if revived {
					if err := m.lib.SoftDeleteByPath(m.ctx, old); err != nil {
						t.Fatal(err)
					}
				}
				m.rescan()
				if got := m.shown(id); got != want {
					t.Errorf("track shows %+v, want %+v still", got, want)
				}
				m.wantOnly(id, path)
			})
		}
	}
}

// A track can show the tags of a duplicate in a read-only root, which then
// lists the tags of the track's own file. When that one is corrected, each
// has its own again.
func TestARewrittenFileEndsATagSwap(t *testing.T) {
	m := newMovedLibrary(t)
	old := filepath.Join(m.primary, "bare.flac")
	writeFLAC(t, old, "Song "+m.sfx, "TITLE=Bare")
	id := m.ingest(old)
	m.love(id)
	twin := m.write(m.extra, "twin.flac", "Song")
	m.ingest(twin)
	artist, album := "Artist "+m.sfx, "Album "+m.sfx
	swapped := trackSnapshot{Title: "Song", FilePath: old, Album: album, Artists: []string{artist + ":primary"}, Aliases: []string{twin + "|Bare||Others"}}
	if s := snapshotTrack(t, m.ctx, m.pool, id); !reflect.DeepEqual(s, swapped) {
		t.Fatalf("before the move: %+v, want %+v", s, swapped)
	}

	// A plain move keeps the swap.
	path := filepath.Join(m.primary, "moved.flac")
	m.move(old, path)
	m.rescan()
	swapped.FilePath = path
	if s := snapshotTrack(t, m.ctx, m.pool, id); !reflect.DeepEqual(s, swapped) {
		t.Errorf("after a plain move: %+v, want %+v", s, swapped)
	}

	right := filepath.Join(m.primary, "right.flac")
	m.move(path, right)
	m.retag(right, "Song", "TITLE=Right", "ARTIST=Right "+artist, "ALBUM=Right "+album)
	m.rescan()
	want := trackSnapshot{Title: "Right", FilePath: right, Album: "Right " + album, Artists: []string{"Right " + artist + ":primary"},
		Aliases: []string{twin + "|Song|" + artist + "|" + album}}
	if s := snapshotTrack(t, m.ctx, m.pool, id); !reflect.DeepEqual(s, want) {
		t.Errorf("after the correction: %+v, want %+v", s, want)
	}
	var left int
	if err := m.pool.QueryRow(m.ctx, `SELECT COUNT(*) FROM track_aliases WHERE track_id = $1 AND tags_swapped`, id).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d aliases still count as swapped (%v)", left, err)
	}
	if got := m.refs(id); got != loved {
		t.Errorf("track has %s; want %s", got, loved)
	}
}

// Two copies of a song: whichever one is moved or deleted, the track plays
// what is left, and no copy is removed for the other.
func TestRescanWithTwoCopiesOfASong(t *testing.T) {
	setup := func(t *testing.T) (m *movedLibrary, id uuid.UUID, own, other string) {
		m = newMovedLibrary(t)
		own = m.write(m.primary, "song.flac", "Song")
		id = m.ingest(own)
		m.love(id)
		m.ingest(m.write(m.primary, "unrelated.flac", "Unrelated"))
		other = m.write(m.extra, "copy.flac", "Song")
		m.ingest(other)
		return m, id, own, other
	}
	check := func(m *movedLibrary, id uuid.UUID, path string, files ...string) {
		m.t.Helper()
		live := m.live()
		if live[id] != path || len(live) != 2 {
			m.t.Errorf("library = %v, want %s at %s", live, id, path)
		}
		if got := m.refs(id); got != loved {
			m.t.Errorf("track has %s; want %s", got, loved)
		}
		for _, f := range files {
			if _, err := os.Stat(f); err != nil {
				m.t.Errorf("a copy is gone: %v", err)
			}
		}
	}
	t.Run("own file moved", func(t *testing.T) {
		m, id, own, other := setup(t)
		moved := filepath.Join(m.primary, "moved.flac")
		m.move(own, moved)
		m.rescan()
		check(m, id, moved, moved, other)
	})
	t.Run("copy moved", func(t *testing.T) {
		m, id, own, other := setup(t)
		moved := filepath.Join(m.extra, "moved.flac")
		m.move(other, moved)
		m.rescan()
		check(m, id, own, own, moved)
	})
	t.Run("own file deleted", func(t *testing.T) {
		m, id, own, other := setup(t)
		if err := os.Remove(own); err != nil {
			t.Fatal(err)
		}
		m.rescan()
		check(m, id, other, other)
		// The managed copy returning isn't removed for the read-only one.
		back := m.write(m.primary, "back.flac", "Song")
		m.rescan()
		check(m, id, other, other, back)
	})
}

// Deleting a track hands its playlist entries on, so following a move must
// not go through a deletion.
func TestRescanKeepsReferencesOfSavedAndLinkedTracks(t *testing.T) {
	t.Run("saved from TIDAL", func(t *testing.T) {
		m := newMovedLibrary(t)
		m.ingest(m.write(m.primary, "unrelated.flac", "Unrelated"))
		old := m.write(m.primary, "tidal/song.flac", "Song")
		id := m.ingest(old)
		m.love(id)
		remote, err := m.lib.UpsertRemoteTrack(m.ctx, library.RemoteTrackInput{
			Source: "tidal", ExternalID: m.sfx, Title: "Remote", ArtistNames: []string{"Artist " + m.sfx}, DurationMS: 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			m.pool.Exec(context.Background(), `DELETE FROM tidal_downloads WHERE tidal_id = $1`, m.sfx)
			m.pool.Exec(context.Background(), `DELETE FROM tracks WHERE id = $1`, remote)
		})
		m.exec(`INSERT INTO tidal_downloads(tidal_id, status, local_track_id, file_path) VALUES ($1, 'downloaded', $2, $3)`, m.sfx, id, old)
		m.exec(`UPDATE playlist_tracks SET tidal_origin = $2 WHERE track_id = $1`, id, m.sfx)
		moved := filepath.Join(m.primary, "mine.flac")
		m.move(old, moved)
		m.rescan()
		if got := m.live(); got[id] != moved || len(got) != 2 {
			t.Fatalf("library = %v, want %s at %s", got, id, moved)
		}
		if got := m.refs(id); got != loved {
			t.Fatalf("track has %s; want %s", got, loved)
		}
		// Once it's really gone, the TIDAL track has it all again.
		if err := os.Remove(moved); err != nil {
			t.Fatal(err)
		}
		m.rescan()
		if got := m.refs(remote); got != loved {
			t.Errorf("TIDAL track has %s; want %s", got, loved)
		}
	})
	t.Run("linked", func(t *testing.T) {
		m := newMovedLibrary(t)
		wav := m.write(m.primary, "wav/song.flac", "Studio")
		mp3 := m.write(m.primary, "mp3/song.flac", "Encoded")
		shown, hidden := m.ingest(wav), m.ingest(mp3)
		if id, err := m.lib.LinkTracks(m.ctx, shown, hidden); err != nil || id != shown {
			t.Fatalf("shown = %s, %v; want %s", id, err, shown)
		}
		m.love(shown)
		for _, move := range [][]*string{{&wav}, {&mp3}, {&wav, &mp3}} {
			for _, p := range move {
				to := strings.Replace(*p, "/song.flac", "/again/song.flac", 1)
				m.move(*p, to)
				*p = to
			}
			m.rescan()
			if got, want := m.live(), map[uuid.UUID]string{shown: wav, hidden: mp3}; !maps.Equal(got, want) {
				t.Fatalf("library = %v, want %v", got, want)
			}
			var linkedTo *uuid.UUID
			if err := m.pool.QueryRow(m.ctx, `SELECT linked_to FROM tracks WHERE id = $1`, hidden).Scan(&linkedTo); err != nil || linkedTo == nil || *linkedTo != shown {
				t.Fatalf("hidden track is linked to %v (%v), want %s", linkedTo, err, shown)
			}
			if got := m.refs(shown); got != loved {
				t.Fatalf("track has %s; want %s", got, loved)
			}
		}
	})
}

// A deleted personal upload comes back for its uploader only, and with it
// neither its tags nor its references for anyone else.
func TestDeletedPersonalUploadsStayPersonal(t *testing.T) {
	m := newMovedLibrary(t)
	upload := func(user uuid.UUID, title string) uuid.UUID {
		t.Helper()
		path := filepath.Join(m.primary, ".users", user.String(), uuid.NewString()+".flac")
		writeFLAC(t, path, "Song "+m.sfx, "TITLE="+title, "ARTIST=Artist "+m.sfx)
		out := m.svc.IngestFileAs(m.ctx, path, &user, true)
		if out.Err != nil || out.TrackID == uuid.Nil {
			t.Fatalf("upload = %+v", out)
		}
		return out.TrackID
	}
	drop := func(id uuid.UUID) {
		t.Helper()
		m.exec(`UPDATE tracks SET deleted_at = NOW() WHERE id = $1`, id)
	}
	mine := upload(m.user, "Private words")
	m.love(mine)
	drop(mine)
	other := redteamUser(t, m.ctx, m.pool)
	theirs := upload(other, "Theirs")
	if theirs == mine {
		t.Fatal("another user's upload revived a personal track")
	}
	drop(theirs)

	shared := m.write(m.primary, "song.flac", "Song")
	global := m.ingest(shared)
	if global == mine || global == theirs {
		t.Fatal("a shared file revived a personal track")
	}
	if s := snapshotTrack(t, m.ctx, m.pool, global); s.Title != "Song" {
		t.Errorf("shared track is called %q", s.Title)
	}
	if err := m.lib.HardDeleteByPath(m.ctx, shared); err != nil {
		t.Fatal(err)
	}
	if got := upload(m.user, "Again"); got != mine {
		t.Errorf("the uploader's track came back as %s, want %s", got, mine)
	}
	if got := m.refs(mine); got != loved {
		t.Errorf("track has %s; want %s", got, loved)
	}
}

func TestATrackDeletedOnPurposeComesBackAsNew(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.write(m.primary, "song.flac", "Song")
	id := m.ingest(path)
	m.love(id)
	if _, err := m.lib.DeleteGlobalTrack(m.ctx, id); err != nil {
		t.Fatal(err)
	}
	if out := m.svc.IngestFile(m.ctx, path); !out.Inserted || out.TrackID == id {
		t.Fatalf("ingest = %+v, want a new track", out)
	}
}

// The same folder reachable under two names, as after MUSIC_PATH is pointed
// at a link's target: a file isn't a duplicate of itself, and its track plays
// from the name that is still in a root.
func TestOneFileUnderTwoNamesIsKept(t *testing.T) {
	m := newMovedLibrary(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(m.primary, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.pool.Exec(context.Background(), `DELETE FROM tracks WHERE starts_with(file_path,$1)`, link) })
	path := m.write(m.primary, "song.flac", "Song")
	id := m.ingest(filepath.Join(link, "song.flac"))
	m.love(id)
	for _, roots := range [][]string{{m.primary, link}, {m.primary}} {
		m.roots = roots
		m.rescan()
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("the file was removed: %v", err)
		}
	}
	m.wantOnly(id, path)
}
