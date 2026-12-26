package integration

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/preview"
	"github.com/githubesson/lumen/internal/users"
)

// tags are those of a song by this test's artist on its album.
func (m *movedLibrary) tags(title string, more ...string) []string {
	return append([]string{"TITLE=" + title, "ARTIST=Artist " + m.sfx, "ALBUM=Album " + m.sfx}, more...)
}

// at returns the only live track with its own file at path.
func (m *movedLibrary) at(path string) uuid.UUID {
	m.t.Helper()
	var found []uuid.UUID
	for id, p := range m.live() {
		if p == path {
			found = append(found, id)
		}
	}
	if len(found) != 1 {
		m.t.Fatalf("%d tracks play %s, want 1; library = %v", len(found), path, m.live())
	}
	return found[0]
}

// audio returns what a track's audio is the hash of.
func (m *movedLibrary) audio(id uuid.UUID) string {
	m.t.Helper()
	var audio string
	if err := m.pool.QueryRow(m.ctx, `SELECT encode(audio_sha256, 'hex') FROM tracks WHERE id = $1`, id).Scan(&audio); err != nil {
		m.t.Fatal(err)
	}
	return audio
}

func (m *movedLibrary) wantRefs(id uuid.UUID, want string) {
	m.t.Helper()
	if got := m.refs(id); got != want {
		m.t.Fatalf("track has %s; want %s", got, want)
	}
}

const unloved = "0 playlist entries, 0 plays, rated 0, 0 in history"

// A better rip, a remaster or a re-encode takes the place of the old file. The
// song keeps its playlists, favorites, plays and rating, and nothing that was
// made from the old audio can pass for the new one, as the track is another.
func TestAnotherRecordingOfTheSongTakesItsPlace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title string
		more  []string
		edit  string // the title the track was given in the app
		want  fileTags
	}{
		{"better rip", "Song", []string{"TRACKNUMBER=3", "DATE=1999"}, "", fileTags{Title: "Song", TrackNo: 3, Year: 1999}},
		{"remaster", "Song - 2011 Remaster", []string{"TRACKNUMBER=3", "DATE=2011"}, "", fileTags{Title: "Song - 2011 Remaster", TrackNo: 3, Year: 2011}},
		{"other spelling", "SONG!", []string{"TRACKNUMBER=3", "DATE=1999", "GENRE=Jazz"}, "", fileTags{Title: "SONG!", TrackNo: 3, Year: 1999, Genre: "Jazz"}},
		{"with a composer", "Song", []string{"TRACKNUMBER=3", "DATE=1999", "COMPOSER=Composer"}, "", fileTags{Title: "Song", TrackNo: 3, Year: 1999, Composer: "Composer"}},
		{"renamed in the app", "Song", []string{"TRACKNUMBER=4", "DATE=1999"}, "My song", fileTags{Title: "My song", TrackNo: 3, Year: 1999}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song", "TRACKNUMBER=3", "DATE=1999")...)
			old := m.ingest(path)
			m.love(old)
			added := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
			m.exec(`UPDATE tracks SET created_at = $2 WHERE id = $1`, old, added)
			if tc.edit != "" {
				artists := []string{"Mine " + m.sfx}
				if err := m.lib.UpdateTrack(m.ctx, old, library.TrackPatch{Title: &tc.edit, Artists: &artists}); err != nil {
					t.Fatal(err)
				}
			}
			was := m.audio(old)
			m.save(path, "New rip", m.tags(tc.title, tc.more...)...)
			m.rescan()

			now := m.at(path)
			if now == old || m.audio(now) == was {
				t.Fatalf("track %s still stands for the old recording", old)
			}
			m.wantOnly(now, path)
			tc.want.Artists, tc.want.Album = "Artist "+m.sfx+":primary", "Album "+m.sfx
			if tc.edit != "" {
				tc.want.Artists = "Mine " + m.sfx + ":primary"
			}
			if tc.want.Composer != "" {
				tc.want.Artists += ", " + tc.want.Composer + ":composer"
			}
			m.wantShown(now, tc.want)
			m.wantRefs(old, unloved)
			var created time.Time
			if err := m.pool.QueryRow(m.ctx, `SELECT created_at FROM tracks WHERE id = $1`, now).Scan(&created); err != nil || !created.Equal(added) {
				t.Errorf("track was added %s (%v), want %s", created, err, added)
			}
			if id, err := m.lib.CurrentTrack(m.ctx, old); err != nil || id != now {
				t.Errorf("the old track stands for %s (%v), want %s", id, err, now)
			}
			m.steady(now)
			m.wantOnly(now, path)
		})
	}
}

// If the new file is another song, or nothing tells which, the old one is gone
// and the new one starts afresh.
func TestAnotherSongUnderTheNameOfAFile(t *testing.T) {
	artist := func(m *movedLibrary) string { return "ARTIST=Artist " + m.sfx }
	for _, tc := range []struct {
		name        string
		file        string
		before, now func(m *movedLibrary) []string
	}{
		{"another title", "song.flac",
			func(m *movedLibrary) []string { return m.tags("Song") }, func(m *movedLibrary) []string { return m.tags("Other") }},
		{"a live version", "song.flac",
			func(m *movedLibrary) []string { return m.tags("Song") }, func(m *movedLibrary) []string { return m.tags("Song (Live)") }},
		{"another artist", "song.flac",
			func(m *movedLibrary) []string { return m.tags("Song") },
			func(m *movedLibrary) []string {
				return []string{"TITLE=Song", "ARTIST=Other artist " + m.sfx, "ALBUM=Album " + m.sfx}
			}},
		{"without any tags", "voice memo.flac",
			func(m *movedLibrary) []string { return nil }, func(m *movedLibrary) []string { return nil }},
		{"without a title", "song.flac",
			func(m *movedLibrary) []string { return []string{artist(m)} }, func(m *movedLibrary) []string { return []string{artist(m)} }},
		{"with the names of a ripper", "song.flac",
			func(m *movedLibrary) []string { return []string{"TITLE=Track 01", artist(m)} },
			func(m *movedLibrary) []string { return []string{"TITLE=Track 01", artist(m)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			path := m.song(m.primary, tc.file, "Before", tc.before(m)...)
			old := m.ingest(path)
			m.love(old)
			m.save(path, "After", tc.now(m)...)
			m.rescan()
			now := m.at(path)
			if live := m.live(); now == old || len(live) != 1 {
				t.Fatalf("library = %v, want only a new track, not %s", live, old)
			}
			m.wantRefs(now, unloved)
			if id, err := m.lib.CurrentTrack(m.ctx, old); err != nil || id != old {
				t.Errorf("the old track stands for %s (%v)", id, err)
			}
			m.steady(now)

			// It isn't lost: with its recording it all comes back.
			back := m.song(m.primary, "back.flac", "Before", tc.before(m)...)
			m.rescan()
			if live := m.live(); live[old] != back || live[now] != path || len(live) != 2 {
				t.Fatalf("library = %v, want %s at %s and %s at %s", live, old, back, now, path)
			}
			m.wantRefs(old, loved)
		})
	}
}

// Only what is read from the disk decides, and only once everything is read.
func TestAReplacedRecordingThatIsStillThere(t *testing.T) {
	t.Run("under another name", func(t *testing.T) {
		for _, kept := range []string{"a before.flac", "z before.flac"} {
			m := newMovedLibrary(t)
			path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song")...)
			old := m.ingest(path)
			m.love(old)
			to := filepath.Join(m.primary, kept)
			m.move(path, to)
			m.save(path, "New rip", m.tags("Song")...)
			m.rescan()
			if live := m.live(); len(live) != 2 || live[old] != to {
				t.Fatalf("library = %v, want %s at %s and a new track at %s", live, old, to, path)
			}
			m.wantRefs(old, loved)
			m.wantRefs(m.at(path), unloved)
		}
	})
	t.Run("as a duplicate", func(t *testing.T) {
		m := newMovedLibrary(t)
		path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song")...)
		old := m.ingest(path)
		copied := m.song(m.extra, "copy.flac", "Old rip", m.tags("Song")...)
		if id := m.ingest(copied); id != old {
			t.Fatalf("the copy became track %s", id)
		}
		m.love(old)
		m.save(path, "New rip", m.tags("Song")...)
		m.ingest(path)
		// Even if nobody reads the copy again.
		m.roots = []string{m.primary, m.extra}
		m.rescan()
		if live := m.live(); len(live) != 2 || live[old] != copied {
			t.Fatalf("library = %v, want %s at %s and a new track at %s", live, old, copied, path)
		}
		m.wantRefs(old, loved)
	})
	t.Run("the new file can't be read", func(t *testing.T) {
		m := newMovedLibrary(t)
		path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song")...)
		old := m.ingest(path)
		m.love(old)
		if err := os.WriteFile(path, []byte("half a file"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.rescan()
		if live := m.live(); len(live) != 1 || live[old] != path {
			t.Fatalf("library = %v, want %s to stay at %s", live, old, path)
		}
		m.wantRefs(old, loved)
	})
}

// both ingests a song and the better rip written over it, as earlier versions
// did: they left both tracks, without what later ones know about the tags.
func (m *movedLibrary) both(old, now []string) (path string, before, after uuid.UUID) {
	m.t.Helper()
	path = m.song(m.primary, "song.flac", "Old rip", old...)
	before = m.ingest(path)
	m.exec(`UPDATE tracks SET external_meta = '{}' WHERE id = $1`, before)
	m.save(path, "New rip", now...)
	after = m.ingest(path)
	if live := m.live(); len(live) != 2 || before == after {
		m.t.Fatalf("library = %v, want both", live)
	}
	return path, before, after
}

// What earlier versions left behind is settled by the next rescan, though
// nothing about the file changes any more. If the old track may show something
// else than its file did, all of that stays: nothing tells what changed.
func TestBothTracksOfAReplacedFile(t *testing.T) {
	str := func(s string) *string { return &s }
	artist := func(m *movedLibrary) string { return "Artist " + m.sfx + ":primary" }
	for _, tc := range []struct {
		name string
		do   func(m *movedLibrary, path string, old, now uuid.UUID)
		want func(m *movedLibrary) fileTags
	}{
		{"untouched", func(*movedLibrary, string, uuid.UUID, uuid.UUID) {}, func(m *movedLibrary) fileTags {
			return fileTags{Title: "Song", Artists: artist(m), Album: "Album " + m.sfx, Genre: "Jazz", Year: 2011}
		}},
		{"the old one renamed in the app", func(m *movedLibrary, _ string, old, _ uuid.UUID) {
			if err := m.lib.UpdateTrack(m.ctx, old, library.TrackPatch{Title: str("My song")}); err != nil {
				m.t.Fatal(err)
			}
			// Then the title no longer says it is the same song, but the tags do.
			m.exec(`UPDATE tracks o SET external_meta = n.external_meta FROM tracks n WHERE o.id = $1 AND n.file_path = o.file_path AND n.id <> o.id`, old)
		}, func(m *movedLibrary) fileTags {
			return fileTags{Title: "My song", Artists: artist(m), Album: "Album " + m.sfx, Genre: "Rock"}
		}},
		{"the genre of the old one set in the app", func(m *movedLibrary, _ string, old, _ uuid.UUID) {
			if err := m.lib.UpdateTrack(m.ctx, old, library.TrackPatch{Genre: str("Mine")}); err != nil {
				m.t.Fatal(err)
			}
		}, func(m *movedLibrary) fileTags {
			return fileTags{Title: "Song", Artists: artist(m), Album: "Album " + m.sfx, Genre: "Mine"}
		}},
		{"the old one saved from TIDAL, on its album", func(m *movedLibrary, path string, old, _ uuid.UUID) {
			m.exec(`INSERT INTO tidal_downloads(tidal_id, status, local_track_id, file_path) VALUES ($1, 'downloaded', $2, $3)`, m.sfx, old, path)
			m.t.Cleanup(func() { m.pool.Exec(context.Background(), `DELETE FROM tidal_downloads WHERE tidal_id = $1`, m.sfx) })
			m.exec(`WITH a AS (INSERT INTO albums(title, tidal_album_id) VALUES ($2, $3) RETURNING id)
				UPDATE tracks SET album_id = a.id FROM a WHERE tracks.id = $1`, old, "Release "+m.sfx, m.sfx)
		}, func(m *movedLibrary) fileTags {
			return fileTags{Title: "Song", Artists: artist(m), Album: "Release " + m.sfx, Genre: "Rock"}
		}},
		{"the new one confirmed in the app", func(m *movedLibrary, _ string, old, now uuid.UUID) {
			if err := m.lib.UpdateTrack(m.ctx, old, library.TrackPatch{Genre: str("Mine")}); err != nil {
				m.t.Fatal(err)
			}
			if err := m.lib.UpdateTrack(m.ctx, now, library.TrackPatch{Genre: str("Jazz")}); err != nil {
				m.t.Fatal(err)
			}
		}, func(m *movedLibrary) fileTags {
			return fileTags{Title: "Song", Artists: artist(m), Album: "Album " + m.sfx, Genre: "Jazz", Year: 2011}
		}},
		{"the new one shows the tags of a copy", func(m *movedLibrary, _ string, old, now uuid.UUID) {
			if err := m.lib.UpdateTrack(m.ctx, old, library.TrackPatch{Genre: str("Mine")}); err != nil {
				m.t.Fatal(err)
			}
			fuller := m.song(m.extra, "copy.flac", "New rip", append(m.tags("Song"), "GENRE=Blues", "COMMENT=Fuller")...)
			if id := m.ingest(fuller); id != now {
				m.t.Fatalf("the copy became track %s", id)
			}
			m.exec(`UPDATE track_aliases SET tags_swapped = TRUE WHERE track_id = $1`, now)
			m.exec(`UPDATE tracks SET genre = 'Blues', year = NULL WHERE id = $1`, now)
		}, func(m *movedLibrary) fileTags {
			return fileTags{Title: "Song", Artists: artist(m), Album: "Album " + m.sfx, Genre: "Blues"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			path, old, now := m.both(append(m.tags("Song"), "GENRE=Rock"), append(m.tags("Song"), "GENRE=Jazz", "DATE=2011"))
			m.love(old)
			tc.do(m, path, old, now)
			m.rescan()
			if live := m.live(); len(live) != 1 || live[now] != path {
				t.Fatalf("library = %v, want only %s", live, now)
			}
			m.wantRefs(now, loved)
			m.wantShown(now, tc.want(m))
			m.steady(now)
		})
	}
}

// Someone may have linked the two, or either with a third file.
func TestBothTracksOfAReplacedFileLinked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		links func(old, now, third uuid.UUID) [][2]uuid.UUID // the first shows
		shown func(now, third uuid.UUID) uuid.UUID
		tight bool // whether the third is linked at the end
	}{
		{"with each other", func(old, now, _ uuid.UUID) [][2]uuid.UUID { return [][2]uuid.UUID{{old, now}} },
			func(now, _ uuid.UUID) uuid.UUID { return now }, false},
		{"the other way round", func(old, now, _ uuid.UUID) [][2]uuid.UUID { return [][2]uuid.UUID{{now, old}} },
			func(now, _ uuid.UUID) uuid.UUID { return now }, false},
		{"the old one, shown", func(old, _, third uuid.UUID) [][2]uuid.UUID { return [][2]uuid.UUID{{old, third}} },
			func(now, _ uuid.UUID) uuid.UUID { return now }, true},
		{"the old one, hidden", func(old, _, third uuid.UUID) [][2]uuid.UUID { return [][2]uuid.UUID{{third, old}} },
			func(_, third uuid.UUID) uuid.UUID { return third }, true},
		{"the new one, hidden", func(_, now, third uuid.UUID) [][2]uuid.UUID { return [][2]uuid.UUID{{third, now}} },
			func(_, third uuid.UUID) uuid.UUID { return third }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			path, old, now := m.both(m.tags("Song"), m.tags("Song"))
			thirdPath := m.song(m.primary, "third.flac", "Third", m.tags("Song")...)
			third := m.ingest(thirdPath)
			for _, l := range tc.links(old, now, third) {
				if id, err := m.lib.LinkTracks(m.ctx, l[0], l[1]); err != nil || id != l[0] {
					t.Fatalf("shown = %s, %v; want %s", id, err, l[0])
				}
			}
			// What a client writes that has a hidden one still open.
			m.exec(`INSERT INTO play_history(user_id, track_id) VALUES ($1, $2), ($1, $3)`, m.user, old, now)
			m.rescan()
			if live := m.live(); len(live) != 2 || live[now] != path || live[third] != thirdPath {
				t.Fatalf("library = %v, want %s and %s", live, now, third)
			}
			shown := tc.shown(now, third)
			for id, want := range map[uuid.UUID]uuid.UUID{old: shown, now: shown, third: map[bool]uuid.UUID{true: shown, false: third}[tc.tight]} {
				if got, err := m.lib.ShownTrack(m.ctx, id); err != nil || got != want {
					t.Errorf("%s is shown as %s (%v), want %s", id, got, err, want)
				}
			}
			m.wantRefs(shown, "0 playlist entries, 0 plays, rated 0, 2 in history")
			m.steady(now, third)
		})
	}
}

// Only a forced rescan reads a file that has the size and date of the old one.
func TestAReplacedFileWithTheSameSizeAndDate(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song")...)
	old := m.ingest(path)
	m.love(old)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	m.save(path, "New rip", m.tags("Song")...)
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if now, err := os.Stat(path); err != nil || now.Size() != before.Size() {
		t.Fatalf("the new file differs in size (%v)", err)
	}
	m.forceRescan()
	now := m.at(path)
	if now == old {
		t.Fatal("the track still stands for the old recording")
	}
	m.wantOnly(now, path)
	m.steady(now)
}

// The recordings can be exchanged any number of times.
func TestARecordingReplacedAgainAndAgain(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.song(m.primary, "song.flac", "Rip 0", m.tags("Song")...)
	first := m.ingest(path)
	m.love(first)
	seen := map[string]uuid.UUID{"Rip 0": first}
	for _, rip := range []string{"Rip 1", "Rip 2", "Rip 0", "Rip 2", "Rip 1", "Rip 0"} {
		m.save(path, rip, m.tags("Song")...)
		m.rescan()
		now := m.at(path)
		if was, ok := seen[rip]; ok && was != now {
			t.Fatalf("%s is track %s, and was %s before", rip, now, was)
		}
		seen[rip] = now
		m.wantOnly(now, path)
		for name, id := range seen {
			if got, err := m.lib.CurrentTrack(m.ctx, id); err != nil || got != now {
				t.Fatalf("the track of %s stands for %s (%v), want %s", name, got, err, now)
			}
		}
	}
	// A replaced one that turns up elsewhere is a song of its own.
	back := m.song(m.primary, "back.flac", "Rip 1", m.tags("Song")...)
	m.rescan()
	if live := m.live(); len(live) != 2 || live[seen["Rip 1"]] != back || live[first] != path {
		t.Fatalf("library = %v", live)
	}
	m.wantRefs(first, loved)
	// Once that is deleted, it is gone like any other.
	if err := os.Remove(back); err != nil {
		t.Fatal(err)
	}
	m.rescan()
	m.wantOnly(first, path)
	if id, err := m.lib.CurrentTrack(m.ctx, seen["Rip 1"]); err != nil || id != seen["Rip 1"] {
		t.Errorf("the deleted track stands for %s (%v)", id, err)
	}
}

// What was set on purpose stays with the song, as when tags are corrected.
func TestAReplacedRecordingKeepsWhatWasSetElsewhere(t *testing.T) {
	mine := "My album"
	for _, tc := range []struct {
		name  string
		set   func(m *movedLibrary, id uuid.UUID)
		album string // before the suffix
	}{
		{"album renamed in the app", func(m *movedLibrary, id uuid.UUID) {
			title := mine + " " + m.sfx
			m.exec(`UPDATE albums SET title = $2, updated_at = NOW() + INTERVAL '1 second' WHERE id = (SELECT album_id FROM tracks WHERE id = $1)`, id, title)
		}, mine},
		{"nothing", func(*movedLibrary, uuid.UUID) {}, "Album"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song", "TRACKNUMBER=3", "GENRE=Rock")...)
			old := m.ingest(path)
			m.love(old)
			tc.set(m, old)
			m.save(path, "New rip", m.tags("Song", "TRACKNUMBER=3", "GENRE=Jazz")...)
			m.rescan()
			now := m.at(path)
			m.wantShown(now, fileTags{Title: "Song", Artists: "Artist " + m.sfx + ":primary", Album: tc.album + " " + m.sfx, TrackNo: 3, Genre: "Jazz"})
			m.steady(now)
			m.wantOnly(now, path)
			// From here on corrections show as for any track.
			m.save(path, "New rip", m.tags("Song", "TRACKNUMBER=3", "GENRE=Blues")...)
			m.rescan()
			m.wantShown(now, fileTags{Title: "Song", Artists: "Artist " + m.sfx + ":primary", Album: tc.album + " " + m.sfx, TrackNo: 3, Genre: "Blues"})
		})
	}
}

// ISRCs name a recording. The old one's is wrong for the new one.
func TestAReplacedRecordingLosesItsISRC(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song", "ISRC=QQAAA0000001")...)
	m.ingest(path)
	m.save(path, "New rip", m.tags("Song")...)
	m.rescan()
	m.wantShown(m.at(path), fileTags{Title: "Song", Artists: "Artist " + m.sfx + ":primary", Album: "Album " + m.sfx})
}

// Trackers and Filen don't fetch a file again whose track is there.
func TestAReplacedFileOfATracker(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song")...)
	old := m.ingest(path)
	downloads := []string{"artistgrid_downloads", "filen_downloads", "api_tracker_downloads"}
	conn, err := m.pool.Acquire(m.ctx)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(m.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`SET session_replication_role = replica`) // no pin needed
	for _, table := range downloads {
		source := "source_url"
		if table == "filen_downloads" {
			source = "source_path"
		}
		exec(`INSERT INTO `+table+`(pin_id, `+source+`, status, track_id) VALUES ($1, 'song', 'downloaded', $2)`, m.user, old)
		t.Cleanup(func() { m.pool.Exec(context.Background(), `DELETE FROM `+table+` WHERE pin_id = $1`, m.user) })
	}
	exec(`RESET session_replication_role`)
	conn.Release()
	m.save(path, "New rip", m.tags("Song")...)
	m.rescan()
	now := m.at(path)
	for _, table := range downloads {
		var id uuid.UUID
		if err := m.pool.QueryRow(m.ctx, `SELECT COALESCE(track_id, $2) FROM `+table+` WHERE pin_id = $1`, m.user, uuid.Nil).Scan(&id); err != nil || id != now {
			t.Errorf("%s names track %s (%v), want %s", table, id, err, now)
		}
	}
}

// The new recording takes the old one's place among the files linked with it.
func TestAReplacedFileOfALinkedPair(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shown bool // the replaced one
		title string
	}{
		{"the shown one", true, "Song"}, {"the hidden one", false, "Song"},
		{"the shown one, by another song", true, "Other"}, {"the hidden one, by another song", false, "Other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			wav := m.song(m.primary, "wav/song.flac", "Studio", m.tags("Song")...)
			mp3 := m.song(m.primary, "mp3/song.flac", "Encoded", m.tags("Song")...)
			shown, hidden := m.ingest(wav), m.ingest(mp3)
			if id, err := m.lib.LinkTracks(m.ctx, shown, hidden); err != nil || id != shown {
				t.Fatalf("shown = %s, %v; want %s", id, err, shown)
			}
			m.love(shown)
			path, stays, stayPath := wav, hidden, mp3
			if !tc.shown {
				path, stays, stayPath = mp3, shown, wav
			}
			m.save(path, "Again", m.tags(tc.title)...)
			m.rescan()
			now := m.at(path)
			if live := m.live(); len(live) != 2 || live[stays] != stayPath || now == shown || now == hidden {
				t.Fatalf("library = %v, want %s at %s and a new track at %s", live, stays, stayPath, path)
			}
			links := map[uuid.UUID]uuid.UUID{} // to the one that shows
			for id := range m.live() {
				to, err := m.lib.ShownTrack(m.ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				links[id] = to
			}
			listed, unlisted := now, stays
			if !tc.shown || tc.title != "Song" {
				listed, unlisted = stays, now
			}
			if tc.title == "Song" {
				if links[now] != listed || links[stays] != listed {
					t.Fatalf("shown tracks = %v, want %s for both", links, listed)
				}
			} else if links[now] != now || links[stays] != stays {
				t.Fatalf("shown tracks = %v, want both on their own", links)
			}
			m.wantRefs(listed, loved)
			m.wantRefs(unlisted, unloved)
			var visible int
			if err := m.pool.QueryRow(m.ctx, `SELECT COUNT(*) FROM tracks WHERE id = ANY($1) AND library_visible`, []uuid.UUID{now, stays}).Scan(&visible); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 1, false: 2}[tc.title == "Song"]; visible != want {
				t.Errorf("%d of the two are listed, want %d", visible, want)
			}
			m.steady(now, stays)

			// If the old recording turns up again, it isn't one of them.
			if tc.title != "Song" {
				return
			}
			old := shown
			if !tc.shown {
				old = hidden
			}
			back := m.song(m.primary, "back.flac", map[bool]string{true: "Studio", false: "Encoded"}[tc.shown], m.tags("Song")...)
			m.rescan()
			var alone bool
			if err := m.pool.QueryRow(m.ctx, `SELECT linked_to IS NULL AND library_visible AND deleted_at IS NULL AND file_path = $2 FROM tracks WHERE id = $1`, old, back).Scan(&alone); err != nil || !alone {
				t.Errorf("the old track isn't back on its own (%v)", err)
			}
			if to, err := m.lib.ShownTrack(m.ctx, stays); err != nil || to != listed {
				t.Errorf("the pair shows %s (%v), want %s", to, err, listed)
			}
		})
	}
}

// A song saved from TIDAL stays one when its file is replaced by a better rip,
// and goes back to TIDAL when it is replaced by another song.
func TestAReplacedFileSavedFromTIDAL(t *testing.T) {
	for _, title := range []string{"Song", "Other"} {
		t.Run(title, func(t *testing.T) {
			m := newMovedLibrary(t)
			path := m.song(m.primary, "tidal/song.flac", "Saved", m.tags("Song")...)
			old := m.ingest(path)
			m.love(old)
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
			m.exec(`INSERT INTO tidal_downloads(tidal_id, status, local_track_id, file_path) VALUES ($1, 'downloaded', $2, $3)`, m.sfx, old, path)
			m.exec(`UPDATE playlist_tracks SET tidal_origin = $2 WHERE track_id = $1`, old, m.sfx)
			m.save(path, "New rip", m.tags(title)...)
			m.rescan()
			now := m.at(path)
			var saved uuid.UUID
			if err := m.pool.QueryRow(m.ctx, `SELECT COALESCE(local_track_id, $2) FROM tidal_downloads WHERE tidal_id = $1`, m.sfx, uuid.Nil).Scan(&saved); err != nil {
				t.Fatal(err)
			}
			if title != "Song" {
				m.wantRefs(remote, loved)
				m.wantRefs(now, unloved)
				if saved == now {
					t.Error("another song counts as the one saved from TIDAL")
				}
				return
			}
			m.wantOnly(now, path)
			if saved != now {
				t.Errorf("the copy saved from TIDAL is %s, want %s", saved, now)
			}
			// Once it's really gone, the TIDAL track has it all again.
			// With another song next to it, its folder isn't just away.
			m.song(m.primary, "tidal/left.flac", "Left", m.tags("Left")...)
			m.rescan()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			m.rescan()
			m.wantRefs(remote, loved)
		})
	}
}

// The file may be written over with one the library has already.
func TestAFileReplacedByAKnownRecording(t *testing.T) {
	for _, tc := range []struct {
		name  string
		moved bool
		title string
		main  bool // in the folder where Lumen may remove files
	}{
		{"copied", false, "Song", false}, {"moved", true, "Song", false},
		{"copied, another song", false, "Other", false}, {"moved, another song", true, "Other", false},
		{"copied in the main folder", false, "Song", true}, {"moved in the main folder", true, "Song", true},
		{"copied in the main folder, another song", false, "Other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			root := m.extra
			if tc.main {
				root = m.primary
			}
			path := m.song(root, "song.flac", "Old rip", m.tags("Song")...)
			old := m.ingest(path)
			m.love(old)
			from := m.song(root, "better/song.flac", "New rip", "TITLE="+tc.title, "ARTIST=Artist "+m.sfx, "ALBUM=Better album "+m.sfx, "TRACKNUMBER=7")
			now := m.ingest(from)
			look := m.shown(now)
			want := from
			if tc.moved {
				m.move(from, path)
				want = path
			} else {
				data, err := os.ReadFile(from)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m.rescan()
			if live := m.live(); len(live) != 1 || live[now] != want {
				t.Fatalf("library = %v, want only %s at %s", live, now, want)
			}
			m.wantFiles(path)
			m.wantShown(now, look)
			if tc.title == "Song" {
				m.wantRefs(now, loved)
			} else {
				m.wantRefs(now, unloved)
				m.wantRefs(old, loved)
			}
			m.steady(now)
		})
	}
}

// The file linked with it has the recording the song had, so that goes before
// another one from elsewhere in the library.
func TestALinkedFileReplacedByAKnownRecording(t *testing.T) {
	const wav, mp3, other = "song.flac", "mp3/song.flac", "other/song.flac"
	for _, tc := range []struct{ name, file, by, stays string }{
		{"the shown one, by another", wav, other, mp3},
		{"the shown one, by the hidden one", wav, mp3, mp3},
		{"the hidden one, by another", mp3, other, wav},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			ids := map[string]uuid.UUID{}
			for _, file := range []string{wav, mp3, other} {
				ids[file] = m.ingest(m.song(m.extra, file, "Recording of "+file, m.tags("Song")...))
			}
			if id, err := m.lib.LinkTracks(m.ctx, ids[wav], ids[mp3]); err != nil || id != ids[wav] {
				t.Fatalf("shown = %s, %v; want %s", id, err, ids[wav])
			}
			m.love(ids[wav])
			data, err := os.ReadFile(filepath.Join(m.extra, tc.by))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(m.extra, tc.file), data, 0o600); err != nil {
				t.Fatal(err)
			}
			m.rescan()
			live := m.live()
			for _, file := range []string{tc.stays, other} {
				id := ids[file]
				if len(live) != 2 || live[id] != filepath.Join(m.extra, file) {
					t.Fatalf("library = %v, want %s at %s", live, id, file)
				}
				if got, err := m.lib.ShownTrack(m.ctx, id); err != nil || got != id {
					t.Errorf("%s is shown as %s (%v)", file, got, err)
				}
			}
			m.wantRefs(ids[tc.stays], loved)
			m.wantRefs(ids[other], unloved)
		})
	}
}

// Files are only compared with files: whoever uploaded a song keeps it.
func TestReplacedFilesLeavePersonalUploadsAlone(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song")...)
	m.ingest(path)
	upload := m.song(m.primary, ".users/"+m.user.String()+"/song.flac", "Upload", m.tags("Song")...)
	out := m.svc.IngestFileAs(m.ctx, upload, &m.user, true)
	if out.Err != nil {
		t.Fatal(out.Err)
	}
	m.save(upload, "New rip", m.tags("Song")...)
	m.save(path, "New rip", m.tags("Song")...)
	m.rescan()
	if live := m.live(); live[out.TrackID] != upload || len(live) != 2 {
		t.Fatalf("library = %v, want the upload %s kept", live, out.TrackID)
	}
	if strings.Contains(m.live()[m.at(path)], ".users") {
		t.Error("the shared track plays the upload")
	}

	// Not even if both are at the same path, as in a music root in there.
	m = newMovedLibrary(t)
	path, old, now := m.both(m.tags("Song"), m.tags("Song"))
	m.exec(`UPDATE tracks SET owner_id = $2 WHERE id = $1`, old, m.user)
	audio, err := hex.DecodeString(m.audio(now))
	if err != nil {
		t.Fatal(err)
	}
	known, replaced, err := m.lib.Replace(m.ctx, path, audio, library.TrackInsert{
		Title: "Song", ArtistNames: []string{"Artist " + m.sfx}, ArtistRoles: []string{"primary"},
	})
	if err != nil || !known || len(replaced) != 0 {
		t.Errorf("replaced %v (known = %v, %v), want nothing", replaced, known, err)
	}
}

// Open queues, shared links and pages that were loaded before still name the
// old track. They get the new one, and never what was made of the old audio.
func TestTheOldTrackOfAReplacedFileOverHTTP(t *testing.T) {
	m := newMovedLibrary(t)
	path := m.song(m.primary, "song.flac", "Old rip", m.tags("Song")...)
	old := m.ingest(path)
	m.exec(`UPDATE tracks SET duration_ms = 60000 WHERE id = $1`, old)

	// The clip of a song is its file here.
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nfor a; do case $a in *.flac) in=$a;; esac; out=$a; done\nexec cp \"$in\" \"$out\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	sessions := auth.NewSessionStore(m.pool, "session", false, time.Hour)
	router := httpapi.NewRouter(httpapi.Deps{
		DB: m.pool, Users: users.NewStore(m.pool), Sessions: sessions, Library: m.lib, Playlists: playlists.NewStore(m.pool),
		Storage: m.svc.Storage, Ingest: m.svc, MusicRoot: m.primary, CoverSignKey: []byte("test-key"),
		Preview: &preview.Builder{CacheDir: t.TempDir(), FFmpegPath: ffmpeg}, StartJob: func(job func()) { job() },
	})
	token, _, err := sessions.Create(m.ctx, m.user, httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, target, body string, header ...string) *httptest.ResponseRecorder {
		t.Helper()
		if u, err := url.Parse(target); err != nil {
			t.Fatal(err)
		} else {
			target = u.RequestURI()
		}
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "session", Value: token})
		r.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	get := func(target string, into any) {
		t.Helper()
		w := do(http.MethodGet, target, "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", target, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatal(err)
		}
	}
	share := func(id uuid.UUID) string {
		t.Helper()
		w := do(http.MethodPost, "/api/tracks/"+id.String()+"/share?t=0&d=15", "")
		var link struct{ URL string }
		if err := json.Unmarshal(w.Body.Bytes(), &link); w.Code != http.StatusOK || err != nil {
			t.Fatalf("share = %d %s", w.Code, w.Body)
		}
		return link.URL
	}
	// clips fetches the shared clip as the share page and as Discord do.
	clips := func(link string) string {
		t.Helper()
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		if w := do(http.MethodGet, link, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Song") {
			t.Fatalf("share page = %d %s", w.Code, w.Body)
		}
		var info struct {
			PreviewURL string `json:"preview_url"`
		}
		get("/api/public"+u.RequestURI(), &info)
		var got []string
		for _, clip := range []string{info.PreviewURL, "/api/public/preview-videos/" + filepath.Base(u.Path) + ".mp4?" + u.RawQuery} {
			w := do(http.MethodGet, clip, "")
			if w.Code != http.StatusOK {
				t.Fatalf("clip %s = %d %s", clip, w.Code, w.Body)
			}
			for _, rip := range []string{"Old rip", "New rip"} {
				if strings.Contains(w.Body.String(), rip) {
					got = append(got, rip)
				}
			}
		}
		return strings.Join(got, ", ")
	}

	link := share(old)
	if got := clips(link); got != "Old rip, Old rip" {
		t.Fatalf("shared clips hold %q", got)
	}
	stream := "/api/tracks/" + old.String() + "/stream"
	kept := do(http.MethodGet, stream, "").Header().Get("Last-Modified")
	if w := do(http.MethodGet, stream, "", "If-Modified-Since", kept); w.Code != http.StatusNotModified {
		t.Fatalf("stream of an unchanged file = %d", w.Code)
	}

	m.save(path, "New rip", m.tags("Song")...)
	before := time.Now().Add(-24 * time.Hour) // copying keeps a file's date
	if err := os.Chtimes(path, before, before); err != nil {
		t.Fatal(err)
	}
	m.rescan()
	now := m.at(path)
	m.exec(`UPDATE tracks SET duration_ms = 60000 WHERE id = $1`, now)

	if got := clips(link); got != "New rip, New rip" {
		t.Errorf("clips of a link shared before hold %q", got)
	}
	if got := share(old); !strings.Contains(got, now.String()) {
		t.Errorf("new link = %s, want one to %s", got, now)
	}
	if w := do(http.MethodGet, stream, "", "If-Modified-Since", kept); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "New rip") {
		t.Errorf("stream for a browser that has the old audio = %d", w.Code)
	}
	var detail trackDetailBody
	if get("/api/tracks/"+old.String(), &detail); detail.ID != now.String() {
		t.Errorf("track detail is for %s, want %s", detail.ID, now)
	}
	for _, r := range []struct{ method, target, body string }{
		{http.MethodPost, "/api/tracks/" + old.String() + "/play", `{"ms_played":60000,"completed":true}`},
		{http.MethodPost, "/api/tracks/" + old.String() + "/favorite", ""},
		{http.MethodPost, "/api/playlists/" + m.playlist.String() + "/tracks", `{"track_ids":["` + old.String() + `"]}`},
	} {
		if w := do(r.method, r.target, r.body); w.Code/100 != 2 {
			t.Errorf("%s %s = %d %s", r.method, r.target, w.Code, w.Body)
		}
	}
	m.wantRefs(now, "1 playlist entries, 1 plays, rated 0, favorited, 1 in history")
	m.wantRefs(old, unloved)

	// A listening room or a shared clip asks this first.
	if public, err := m.lib.TrackIsPublic(m.ctx, old); err != nil || !public {
		t.Errorf("the replaced track is public = %v (%v)", public, err)
	}
	m.exec(`UPDATE tracks SET deleted_at = NOW() WHERE id = $1`, now)
	if public, err := m.lib.TrackIsPublic(m.ctx, old); err != nil || public {
		t.Errorf("with its successor gone, the replaced track is public = %v (%v)", public, err)
	}
	if w := do(http.MethodGet, stream, ""); w.Code != http.StatusNotFound {
		t.Errorf("stream with the successor gone = %d", w.Code)
	}
	if w := do(http.MethodGet, link, ""); w.Code != http.StatusNotFound {
		t.Errorf("share page with the successor gone = %d", w.Code)
	}
}
