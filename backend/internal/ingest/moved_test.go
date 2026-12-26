package ingest

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
)

// watchedLibrary is a library with a running watcher whose files the tests
// move around while a listener has them in a playlist.
type watchedLibrary struct {
	t              *testing.T
	ctx            context.Context
	pool           *pgxpool.Pool
	svc            *Service
	w              *Watcher
	primary, extra string
	user, playlist uuid.UUID
}

func watchLibrary(t *testing.T) *watchedLibrary { return watchLibraryHolding(t, 200*time.Millisecond) }

func watchLibraryHolding(t *testing.T, hold time.Duration) *watchedLibrary {
	t.Helper()
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	l := &watchedLibrary{t: t, ctx: ctx, pool: pool, primary: t.TempDir(), extra: t.TempDir(), user: uuid.New()}
	l.svc = &Service{
		DB: pool, Library: library.NewStore(pool), Storage: storage.NewLocal(l.primary), MusicRoot: l.primary,
		Roots:  func(context.Context) []string { return []string{l.primary, l.extra} },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	l.exec(`INSERT INTO users(id, username, password_hash, role) VALUES($1,$2,'test','user')`, l.user, "watch-"+l.user.String())
	if err := pool.QueryRow(ctx, `INSERT INTO playlists(owner_id, name) VALUES ($1, 'Moved') RETURNING id`, l.user).Scan(&l.playlist); err != nil {
		t.Fatal(err)
	}
	l.w = NewWatcher(l.svc)
	l.w.debounce, l.w.removals.hold = 100*time.Millisecond, hold
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		l.w.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path,$1) OR starts_with(file_path,$2)`, l.primary, l.extra)
		pool.Exec(bg, `DELETE FROM tracks WHERE source = 'tidal' AND external_id LIKE $1`, l.user.String()+"%")
		pool.Exec(bg, `DELETE FROM tidal_downloads WHERE tidal_id LIKE $1`, l.user.String()+"%")
		pool.Exec(bg, `DELETE FROM playlists WHERE owner_id = $1`, l.user)
		pool.Exec(bg, `DELETE FROM users WHERE id = $1`, l.user)
		pool.Close()
	})
	l.until("the watcher runs", l.w.primed.Load)
	return l
}

func (l *watchedLibrary) exec(sql string, args ...any) {
	l.t.Helper()
	if _, err := l.pool.Exec(l.ctx, sql, args...); err != nil {
		l.t.Fatal(err)
	}
}

func (l *watchedLibrary) until(what string, ok func() bool) {
	l.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			l.t.Fatalf("timed out waiting until %s; library = %v", what, l.live())
		}
	}
}

// settle waits until the watcher has nothing left to do.
func (l *watchedLibrary) settle() {
	l.t.Helper()
	time.Sleep(50 * time.Millisecond) // the events of what just happened
	l.until("the watcher settles", func() bool {
		l.w.mu.Lock()
		busy := len(l.w.ingests)
		l.w.mu.Unlock()
		l.svc.gone.mu.RLock()
		defer l.svc.gone.mu.RUnlock()
		return busy == 0 && len(l.svc.gone.paths) == 0
	})
}

// write puts a song at root/rel. Songs with the same name share audio.
func (l *watchedLibrary) write(root, rel, name string) string {
	l.t.Helper()
	return l.record(root, rel, name, name)
}

// record puts a recording of the song name at root/rel.
func (l *watchedLibrary) record(root, rel, name, audio string) string {
	l.t.Helper()
	data, err := os.ReadFile(writeVorbisFLAC(l.t, "TITLE="+name, "ARTIST=Watched", "ALBUM=Watched"))
	if err != nil {
		l.t.Fatal(err)
	}
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, audio+l.user.String()...), 0o600); err != nil {
		l.t.Fatal(err)
	}
	return path
}

// add writes a song, waits for its track and puts it in the playlist.
func (l *watchedLibrary) add(root, rel, name string) (string, uuid.UUID) {
	l.t.Helper()
	path := l.write(root, rel, name)
	var id uuid.UUID
	l.until(name+" is ingested", func() bool {
		for i, p := range l.live() {
			if p == path {
				id = i
			}
		}
		return id != uuid.Nil
	})
	l.exec(`INSERT INTO playlist_tracks(playlist_id, position, track_id)
		VALUES ($1, (SELECT COUNT(*) FROM playlist_tracks WHERE playlist_id = $1), $2)`, l.playlist, id)
	l.exec(`INSERT INTO user_track_stats(user_id, track_id, play_count, rating, favorited, favorited_at)
		VALUES ($1, $2, 3, 4, TRUE, NOW())`, l.user, id)
	l.exec(`INSERT INTO play_history(user_id, track_id) VALUES ($1, $2)`, l.user, id)
	return path, id
}

func (l *watchedLibrary) live() map[uuid.UUID]string {
	l.t.Helper()
	rows, err := l.pool.Query(l.ctx, `SELECT id, file_path FROM tracks
		WHERE deleted_at IS NULL AND (starts_with(file_path,$1) OR starts_with(file_path,$2))`, l.primary, l.extra)
	if err != nil {
		l.t.Fatal(err)
	}
	defer rows.Close()
	out := map[uuid.UUID]string{}
	for rows.Next() {
		var id uuid.UUID
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			l.t.Fatal(err)
		}
		out[id] = path
	}
	return out
}

func (l *watchedLibrary) rename(from, to string) {
	l.t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Rename(from, to); err != nil {
		l.t.Fatal(err)
	}
}

// wantAt checks that a track is live at path with all that was attached to it.
func (l *watchedLibrary) wantAt(id uuid.UUID, path string) {
	l.t.Helper()
	if got := l.live()[id]; got != path {
		l.t.Errorf("track plays %q, want %q; library = %v", got, path, l.live())
	}
	if _, err := os.Stat(path); err != nil {
		l.t.Errorf("the file is gone: %v", err)
	}
	l.wantLoved(id)
}

func (l *watchedLibrary) wantLoved(id uuid.UUID) {
	l.t.Helper()
	var entries, plays, history int
	if err := l.pool.QueryRow(l.ctx, `
		SELECT (SELECT COUNT(*) FROM playlist_tracks WHERE track_id = $1 AND playlist_id = $2),
		       COALESCE((SELECT play_count FROM user_track_stats WHERE track_id = $1 AND favorited AND rating = 4), 0),
		       (SELECT COUNT(*) FROM play_history WHERE track_id = $1)`, id, l.playlist).Scan(&entries, &plays, &history); err != nil {
		l.t.Fatal(err)
	}
	if entries != 1 || plays != 3 || history != 1 {
		l.t.Errorf("track has %d playlist entries, %d plays as a favorite, %d in history; want 1, 3 and 1", entries, plays, history)
	}
}

func TestWatcherFollowsMovedFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		// move changes the files and returns where the song at old is now.
		move func(l *watchedLibrary, old string) string
	}{
		{"renamed", func(l *watchedLibrary, old string) string {
			to := filepath.Join(l.primary, "album", "renamed.flac")
			l.rename(old, to)
			return to
		}},
		{"moved to a new folder", func(l *watchedLibrary, old string) string {
			to := filepath.Join(l.primary, "new", "deep", "song.flac")
			l.rename(old, to)
			return to
		}},
		{"its folder renamed", func(l *watchedLibrary, old string) string {
			to := filepath.Join(l.primary, "renamed album")
			l.rename(filepath.Dir(old), to)
			return filepath.Join(to, "song.flac")
		}},
		{"into a read-only root", func(l *watchedLibrary, old string) string {
			to := filepath.Join(l.extra, "song.flac")
			l.rename(old, to)
			return to
		}},
		{"tags saved, then renamed", func(l *watchedLibrary, old string) string {
			l.write(l.primary, "album/song.flac", "Song")
			time.Sleep(30 * time.Millisecond) // the write is scheduled by now, not ingested
			to := filepath.Join(l.primary, "new.flac")
			l.rename(old, to)
			return to
		}},
		{"moved twice", func(l *watchedLibrary, old string) string {
			l.rename(old, filepath.Join(l.primary, "between.flac"))
			to := filepath.Join(l.primary, "new.flac")
			l.rename(filepath.Join(l.primary, "between.flac"), to)
			return to
		}},
		{"moved away and back", func(l *watchedLibrary, old string) string {
			l.rename(old, filepath.Join(l.primary, "between.flac"))
			l.rename(filepath.Join(l.primary, "between.flac"), old)
			return old
		}},
		{"saved through a temporary file", func(l *watchedLibrary, old string) string {
			l.write(l.primary, "album/.song.flac.tmp", "Song")
			l.rename(filepath.Join(l.primary, "album", ".song.flac.tmp"), old)
			return old
		}},
		{"saved over a backup", func(l *watchedLibrary, old string) string {
			l.rename(old, old+".bak")
			l.write(l.primary, "album/song.flac", "Song")
			if err := os.Remove(old + ".bak"); err != nil {
				l.t.Fatal(err)
			}
			return old
		}},
		{"copied to another drive, then deleted", func(l *watchedLibrary, old string) string {
			to := l.write(l.extra, "song.flac", "Song")
			l.settle()
			if err := os.Remove(old); err != nil {
				l.t.Fatal(err)
			}
			return to
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := watchLibrary(t)
			l.write(l.primary, "album/other.flac", "Other")
			old, id := l.add(l.primary, "album/song.flac", "Song")
			l.settle()
			to := tc.move(l, old)
			l.settle()
			l.wantAt(id, to)
			if n := len(l.live()); n != 2 {
				t.Errorf("%d tracks in the library, want 2: %v", n, l.live())
			}
		})
	}
}

// Tags corrected in a file show at once, with the track still the same,
// whether or not the file is also renamed or replaced.
func TestWatcherShowsTheTagsOfARewrittenFile(t *testing.T) {
	// retag writes the song with a corrected title at rel.
	retag := func(l *watchedLibrary, rel string) string {
		l.t.Helper()
		data, err := os.ReadFile(writeVorbisFLAC(l.t, "TITLE=The right title", "ARTIST=Watched", "ALBUM=Watched"))
		if err != nil {
			l.t.Fatal(err)
		}
		path := filepath.Join(l.primary, rel)
		if err := os.WriteFile(path, append(data, "Song"+l.user.String()...), 0o600); err != nil {
			l.t.Fatal(err)
		}
		return path
	}
	remove := func(l *watchedLibrary, path string) {
		l.t.Helper()
		if err := os.Remove(path); err != nil {
			l.t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name    string
		replace func(l *watchedLibrary, old string) string
	}{
		{"saved, then renamed", func(l *watchedLibrary, old string) string {
			retag(l, "album/song.flac")
			to := filepath.Join(l.primary, "album", "right.flac")
			l.rename(old, to)
			return to
		}},
		{"saved", func(l *watchedLibrary, old string) string { return retag(l, "album/song.flac") }},
		{"saved over itself", func(l *watchedLibrary, old string) string {
			l.rename(retag(l, "album/.song.flac.tmp"), old)
			return old
		}},
		{"saved, and renamed later", func(l *watchedLibrary, old string) string {
			retag(l, "album/song.flac")
			l.settle()
			to := filepath.Join(l.primary, "album", "right.flac")
			l.rename(old, to)
			return to
		}},
		{"renamed, then saved", func(l *watchedLibrary, old string) string {
			l.rename(old, filepath.Join(l.primary, "album", "right.flac"))
			return retag(l, "album/right.flac")
		}},
		{"replaced under the same name", func(l *watchedLibrary, old string) string {
			remove(l, old)
			return retag(l, "album/song.flac")
		}},
		{"replaced by a temporary file", func(l *watchedLibrary, old string) string {
			tmp := retag(l, "album/.song.flac.tmp")
			remove(l, old)
			l.rename(tmp, old)
			return old
		}},
		{"added again later", func(l *watchedLibrary, old string) string {
			remove(l, old)
			l.settle()
			if len(l.live()) != 1 {
				l.t.Errorf("the deleted song is still there: %v", l.live())
			}
			return retag(l, "album/right.flac")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := watchLibrary(t)
			l.write(l.primary, "album/other.flac", "Other")
			old, id := l.add(l.primary, "album/song.flac", "Song")
			l.settle()
			path := tc.replace(l, old)
			l.settle()
			l.wantAt(id, path)
			var title string
			var aliases int
			if err := l.pool.QueryRow(l.ctx, `
				SELECT title, (SELECT COUNT(*) FROM track_aliases WHERE track_id = tracks.id)
				FROM tracks WHERE id = $1`, id).Scan(&title, &aliases); err != nil {
				t.Fatal(err)
			}
			if title != "The right title" || aliases != 0 {
				t.Errorf("track shows %q and lists %d other files, want the new title and none", title, aliases)
			}
			if n := len(l.live()); n != 2 {
				t.Errorf("%d tracks in the library, want 2: %v", n, l.live())
			}
		})
	}
}

// A file moved to another drive is copied there first. That copy is a duplicate
// until the original goes, and must be there when it does.
func TestWatcherKeepsACopyMadeToMoveAFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		from func(l *watchedLibrary) string
	}{
		{"from an extra folder", func(l *watchedLibrary) string { return l.extra }},
		{"within the main folder", func(l *watchedLibrary) string { return l.primary }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := watchLibrary(t)
			old, id := l.add(tc.from(l), "old/song.flac", "Song")
			to := l.write(l.primary, "new/song.flac", "Song")
			l.settle()
			for _, p := range []string{old, to} {
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("a file was removed: %v", err)
				}
			}
			if err := os.Remove(old); err != nil {
				t.Fatal(err)
			}
			l.settle()
			l.wantAt(id, to)
		})
	}
}

func TestWatcherFollowsARenamedFolder(t *testing.T) {
	l := watchLibrary(t)
	paths, ids := map[string]string{}, map[string]uuid.UUID{}
	const songs = 300
	for i := range songs {
		name := "Song " + uuid.NewString()
		paths[name] = l.write(l.primary, filepath.Join("album", []string{"cd1", "cd2"}[i%2], name+".flac"), name)
	}
	l.until("the songs are ingested", func() bool { return len(l.live()) == songs })
	byPath := map[string]uuid.UUID{}
	for id, p := range l.live() {
		byPath[p] = id
	}
	i := 0
	for name, p := range paths {
		ids[name] = byPath[p]
		l.exec(`INSERT INTO playlist_tracks(playlist_id, position, track_id) VALUES ($1, $2, $3)`, l.playlist, i, ids[name])
		i++
	}
	l.settle()
	l.rename(filepath.Join(l.primary, "album"), filepath.Join(l.primary, "Album (Deluxe)"))
	l.settle()
	live := l.live()
	if len(live) != songs {
		t.Fatalf("%d tracks, want %d", len(live), songs)
	}
	for name, p := range paths {
		if want := strings.Replace(p, "/album/", "/Album (Deluxe)/", 1); live[ids[name]] != want {
			t.Fatalf("track plays %q, want %q", live[ids[name]], want)
		}
	}
	var entries int
	if err := l.pool.QueryRow(l.ctx, `SELECT COUNT(*) FROM playlist_tracks WHERE playlist_id = $1`, l.playlist).Scan(&entries); err != nil || entries != songs {
		t.Fatalf("%d playlist entries (%v), want %d", entries, err, songs)
	}
}

// Files that trade names: each track follows its own.
func TestWatcherFollowsFilesThatSwapNames(t *testing.T) {
	l := watchLibrary(t)
	a, idA := l.add(l.primary, "1.flac", "One")
	b, idB := l.add(l.primary, "2.flac", "Two")
	l.settle()
	l.rename(a, a+".tmp")
	l.rename(b, a)
	l.rename(a+".tmp", b)
	l.settle()
	l.wantAt(idA, b)
	l.wantAt(idB, a)
}

func TestWatcherDropsWhatIsReallyGone(t *testing.T) {
	l := watchLibrary(t)
	file, _ := l.add(l.primary, "song.flac", "Song")
	inFolder, _ := l.add(l.primary, "album/song.flac", "Other")
	replaced, oldID := l.add(l.primary, "replaced.flac", "Before")
	inReplaced, inOldID := l.add(l.primary, "swapped/song.flac", "Folder before")
	l.write(l.primary, "swapped/same.flac", "Same")
	l.until("all are ingested", func() bool { return len(l.live()) == 5 })
	l.settle()

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(inFolder)); err != nil {
		t.Fatal(err)
	}
	// Another recording under the same name, put there as a file and by
	// swapping the folder it is in.
	if err := os.Remove(replaced); err != nil {
		t.Fatal(err)
	}
	l.write(l.primary, "replaced.flac", "After")
	outside := t.TempDir()
	l.rename(filepath.Dir(inReplaced), filepath.Join(outside, "swapped"))
	l.write(outside, "new/song.flac", "Folder after")
	l.write(outside, "new/same.flac", "Same")
	l.rename(filepath.Join(outside, "new"), filepath.Dir(inReplaced))
	l.settle()

	live := l.live()
	files := map[string]int{}
	for id, p := range live {
		files[p]++
		if id == oldID || id == inOldID {
			t.Errorf("the track of a replaced file is still there, at %s", p)
		}
	}
	for _, p := range []string{replaced, inReplaced, filepath.Join(filepath.Dir(inReplaced), "same.flac")} {
		if files[p] != 1 {
			t.Errorf("%d tracks at %s, want 1", files[p], p)
		}
	}
	if len(live) != 3 {
		t.Errorf("library = %v, want 3 tracks", live)
	}
}

// Deleting a track hands its playlist entries and plays to the TIDAL track it
// was saved from, so a move must not go through a deletion.
func TestWatcherKeepsASavedTIDALTrackThatMoves(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold time.Duration
		move func(l *watchedLibrary, old string) (path string)
	}{
		{"moved", 200 * time.Millisecond, func(l *watchedLibrary, old string) string {
			to := filepath.Join(l.primary, "mine", "song.flac")
			l.rename(old, to)
			return to
		}},
		{"moved, slow to ingest", 20 * time.Millisecond, func(l *watchedLibrary, old string) string {
			to := filepath.Join(l.primary, "mine.flac")
			l.rename(old, to)
			return to
		}},
		{"written anew", 200 * time.Millisecond, func(l *watchedLibrary, old string) string {
			data, err := os.ReadFile(old)
			if err != nil {
				l.t.Fatal(err)
			}
			if err := os.Remove(old); err != nil {
				l.t.Fatal(err)
			}
			f, err := os.Create(old)
			if err != nil {
				l.t.Fatal(err)
			}
			defer f.Close()
			for part := range slices.Chunk(data, len(data)/10+1) {
				if _, err := f.Write(part); err != nil {
					l.t.Fatal(err)
				}
				time.Sleep(40 * time.Millisecond)
			}
			return old
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := watchLibraryHolding(t, tc.hold)
			old, id := l.add(l.primary, "tidal/song.flac", "Song")
			tidalID := l.user.String()
			if _, err := l.svc.Library.UpsertRemoteTrack(l.ctx, library.RemoteTrackInput{
				Source: "tidal", ExternalID: tidalID, Title: "Remote", ArtistNames: []string{"Watched"}, DurationMS: 1000,
			}); err != nil {
				t.Fatal(err)
			}
			l.exec(`INSERT INTO tidal_downloads(tidal_id, status, local_track_id, file_path) VALUES ($1, 'downloaded', $2, $3)`, tidalID, id, old)
			l.exec(`UPDATE playlist_tracks SET tidal_origin = $2 WHERE track_id = $1`, id, tidalID)
			l.settle()
			path := tc.move(l, old)
			l.settle()
			l.wantAt(id, path)
			var origin string
			if err := l.pool.QueryRow(l.ctx, `SELECT tidal_origin FROM playlist_tracks WHERE track_id = $1`, id).Scan(&origin); err != nil || origin != tidalID {
				t.Errorf("tidal_origin = %q (%v), want it kept", origin, err)
			}
		})
	}
}

// A rescan leaves what the watcher just saw go to the watcher: the file may
// be on its way back.
func TestRescanLeavesHeldRemovalsToTheWatcher(t *testing.T) {
	l := watchLibraryHolding(t, time.Hour)
	path, id := l.add(l.primary, "song.flac", "Song")
	l.add(l.primary, "other.flac", "Other")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	l.until("the watcher holds the removal", func() bool { return l.svc.gone.has(path) })
	if err := l.svc.Rescan(l.ctx, &RescanProgress{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := l.live()[id]; !ok {
		t.Error("the rescan removed the track")
	}
}

func TestWatcherKeepsLinkedFilesThatMove(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		moveShown, moveHidden bool
	}{{"the shown one", true, false}, {"the hidden one", false, true}, {"both", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			l := watchLibrary(t)
			wav, shown := l.add(l.primary, "wav/song.flac", "Studio")
			mp3 := l.write(l.primary, "mp3/song.flac", "Encoded")
			l.until("both are ingested", func() bool { return len(l.live()) == 2 })
			var hidden uuid.UUID
			for id := range l.live() {
				if id != shown {
					hidden = id
				}
			}
			if id, err := l.svc.Library.LinkTracks(l.ctx, shown, hidden); err != nil || id != shown {
				t.Fatalf("shown = %s, %v; want %s", id, err, shown)
			}
			l.settle()
			for _, m := range []struct {
				move bool
				path *string
			}{{tc.moveShown, &wav}, {tc.moveHidden, &mp3}} {
				if m.move {
					to := strings.Replace(*m.path, "/song.flac", " moved/song.flac", 1)
					l.rename(*m.path, to)
					*m.path = to
				}
			}
			l.settle()
			l.wantAt(shown, wav)
			var path string
			var linkedTo *uuid.UUID
			if err := l.pool.QueryRow(l.ctx, `SELECT file_path, linked_to FROM tracks WHERE id = $1 AND deleted_at IS NULL`, hidden).Scan(&path, &linkedTo); err != nil {
				t.Fatal(err)
			}
			if path != mp3 || linkedTo == nil || *linkedTo != shown {
				t.Errorf("hidden track plays %s and is linked to %v; want %s and %s", path, linkedTo, mp3, shown)
			}
		})
	}
}
