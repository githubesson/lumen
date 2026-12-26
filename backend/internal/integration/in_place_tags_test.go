package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
)

func (m *movedLibrary) forceRescan() {
	m.t.Helper()
	if err := m.svc.RescanWithOptions(m.ctx, &ingest.RescanProgress{}, ingest.RescanOptions{Force: true}); err != nil {
		m.t.Fatal(err)
	}
}

// fromBefore makes a track, added at that time, look as earlier versions of
// Lumen left it: nothing is known about its file's tags.
func (m *movedLibrary) fromBefore(id uuid.UUID, added time.Time) {
	m.t.Helper()
	m.exec(`UPDATE tracks SET external_meta = '{}', created_at = $2 WHERE id = $1`, id, added)
}

// song puts the song with that audio at root/rel, its names made this test's.
func (m *movedLibrary) song(root, rel, audio string, tags ...string) string {
	m.t.Helper()
	path := filepath.Join(root, rel)
	writeFLAC(m.t, path, audio+" "+m.sfx, tags...)
	return path
}

var clock = time.Now().Add(time.Hour)

// save writes the file as a tag editor does that leaves room for changes: a
// little later than whatever was there.
func (m *movedLibrary) save(path, audio string, tags ...string) {
	m.t.Helper()
	writeFLAC(m.t, path, audio+" "+m.sfx, tags...)
	clock = clock.Add(time.Millisecond)
	if err := os.Chtimes(path, clock, clock); err != nil {
		m.t.Fatal(err)
	}
}

func (m *movedLibrary) wantShown(id uuid.UUID, want fileTags) {
	m.t.Helper()
	if got := m.shown(id); got != want {
		m.t.Fatalf("track shows\n%+v, want\n%+v", got, want)
	}
}

// steady checks that further rescans of either kind change nothing.
func (m *movedLibrary) steady(ids ...uuid.UUID) {
	m.t.Helper()
	was := map[uuid.UUID]fileTags{}
	for _, id := range ids {
		was[id] = m.shown(id)
	}
	for _, rescan := range []func(){func() { m.rescan() }, m.forceRescan, m.forceRescan, func() { m.rescan() }} {
		rescan()
		for _, id := range ids {
			m.wantShown(id, was[id])
		}
	}
}

// Someone corrects a file's tags without renaming it. The watcher reads the
// file at once, a rescan later; a rescan that reads everything finds it even
// where the editor kept the file's time and size.
func TestTagsCorrectedInAFileShow(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func(m *movedLibrary, path string)
		keep bool // the file's time
	}{
		{"seen by the watcher", func(m *movedLibrary, path string) { m.ingest(path) }, false},
		{"by a rescan", func(m *movedLibrary, _ string) { m.rescan() }, false},
		{"by a forced rescan", func(m *movedLibrary, _ string) { m.forceRescan() }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			artist, right := "Artist "+m.sfx, "Right artist "+m.sfx
			path := m.song(m.primary, "song.flac", "Song", "TITLE=Wrong", "ARTIST="+artist, "ALBUM=Album "+m.sfx, "TRACKNUMBER=9", "DISCNUMBER=2",
				"GENRE=Noise", "DATE=1900", "COMPOSER=Composer "+m.sfx, "COMMENT=ripped", "ISRC=QQAAA0000001")
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			id := m.ingest(path)
			m.love(id)
			m.save(path, "Song", "TITLE=Right", "ARTIST="+right, "ALBUM=Right album "+m.sfx, "TRACKNUMBER=3", "DATE=1999", "ISRC=QQAAA0000002")
			if tc.keep {
				if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			tc.read(m, path)
			m.wantShown(id, fileTags{Title: "Right", Artists: right + ":primary", Album: "Right album " + m.sfx, TrackNo: 3, Year: 1999, ISRC: "QQAAA0000002"})
			m.steady(id)

			// One tag at a time, to other values, away and back.
			for _, tags := range [][]string{
				{"TITLE=Right", "ARTIST=" + right, "ALBUM=Right album " + m.sfx, "TRACKNUMBER=3", "DATE=1999", "GENRE=Jazz"},
				{"TITLE=Right", "ARTIST=" + right, "ALBUM=Right album " + m.sfx, "TRACKNUMBER=4", "DATE=1999"},
				{"TITLE=Wrong", "ARTIST=" + right, "ALBUM=Right album " + m.sfx, "TRACKNUMBER=4", "DATE=1999"},
			} {
				m.save(path, "Song", tags...)
				tc.read(m, path)
			}
			m.wantShown(id, fileTags{Title: "Wrong", Artists: right + ":primary", Album: "Right album " + m.sfx, TrackNo: 4, Year: 1999, ISRC: "QQAAA0000002"})
			m.wantOnly(id, path)
		})
	}
}

// The rename must not be what makes a correction show, nor undo it.
func TestTagsCorrectedBeforeARename(t *testing.T) {
	m := newMovedLibrary(t)
	album := "ALBUM=Album " + m.sfx
	path := m.song(m.primary, "song.flac", "Song", "TITLE=Wrong", "ARTIST=Artist "+m.sfx, album)
	id := m.ingest(path)
	m.love(id)
	want := fileTags{Title: "Right", Artists: "Artist " + m.sfx + ":primary", Album: "Album " + m.sfx}
	m.save(path, "Song", "TITLE=Right", "ARTIST=Artist "+m.sfx, album)
	m.rescan()
	m.wantShown(id, want)
	to := filepath.Join(m.primary, "right.flac")
	m.move(path, to)
	m.rescan()
	m.wantShown(id, want)
	m.wantOnly(id, to)

	// Both between two rescans, on a file without other tags to go by.
	m.save(to, "Song", "TITLE=Best", "ARTIST=Artist "+m.sfx, album)
	path = filepath.Join(m.primary, "best.flac")
	m.move(to, path)
	m.rescan()
	want.Title = "Best"
	m.wantShown(id, want)
	m.wantOnly(id, path)
	m.steady(id)
}

// Whatever was set in the app stays, however the file changes, and so do
// tags that say more than the file's. The rest still follows the file.
func TestCorrectedTagsLeaveWhatWasSetElsewhere(t *testing.T) {
	type step struct {
		save []string // the file's tags, nil for none
		set  func(m *movedLibrary, id uuid.UUID)
		want fileTags
	}
	song := fileTags{Title: "Song", Artists: "Artist:primary", Album: "Album", TrackNo: 5, Year: 2001}
	but := func(f fileTags, change func(*fileTags)) fileTags { change(&f); return f }
	file := func(title, album string, more ...string) []string {
		return append([]string{"TITLE=" + title, "ARTIST=Artist", "ALBUM=" + album}, more...)
	}
	editAlbum := func(p func(sfx string) library.AlbumPatch) func(m *movedLibrary, id uuid.UUID) {
		return func(m *movedLibrary, id uuid.UUID) {
			m.t.Helper()
			var album uuid.UUID
			if err := m.pool.QueryRow(m.ctx, `SELECT album_id FROM tracks WHERE id = $1`, id).Scan(&album); err != nil {
				m.t.Fatal(err)
			}
			if err := m.lib.UpdateAlbum(m.ctx, album, p(m.sfx)); err != nil {
				m.t.Fatal(err)
			}
		}
	}
	tidal := func(album string) func(m *movedLibrary, id uuid.UUID) {
		return func(m *movedLibrary, id uuid.UUID) {
			m.t.Helper()
			if err := m.lib.ApplyTIDALAlbum(m.ctx, id, library.TIDALAlbumFields{Title: album + " " + m.sfx, Year: 2001, TrackNo: 5}); err != nil {
				m.t.Fatal(err)
			}
			m.exec(`INSERT INTO tidal_downloads(tidal_id, status, local_track_id) VALUES ($1, 'downloaded', $2)`, m.sfx, id)
			m.t.Cleanup(func() { m.pool.Exec(context.Background(), `DELETE FROM tidal_downloads WHERE tidal_id = $1`, m.sfx) })
		}
	}
	str := func(s string) *string { return &s }
	numbered := file("Song", "Album", "TRACKNUMBER=5", "DATE=2001")
	for _, tc := range []struct {
		name  string
		first []string
		steps []step
	}{
		{"edited track", numbered, []step{
			{set: func(m *movedLibrary, id uuid.UUID) {
				if err := m.lib.UpdateTrack(m.ctx, id, library.TrackPatch{Title: str("Mine")}); err != nil {
					m.t.Fatal(err)
				}
			}, want: but(song, func(f *fileTags) { f.Title = "Mine" })},
			{save: file("Other", "Other", "GENRE=Jazz", "TRACKNUMBER=1"), want: but(song, func(f *fileTags) { f.Title = "Mine" })},
		}},
		{"renamed album", numbered, []step{
			{set: editAlbum(func(sfx string) library.AlbumPatch { return library.AlbumPatch{Title: str("Mine " + sfx)} }), want: but(song, func(f *fileTags) { f.Album = "Mine" })},
			// ReplayGain and the like rewrite every file.
			{save: numbered, want: but(song, func(f *fileTags) { f.Album = "Mine" })},
			{save: file("Right", "Album", "TRACKNUMBER=5", "DATE=2001"), want: but(song, func(f *fileTags) { f.Album, f.Title = "Mine", "Right" })},
			// What the file says about another album than the track's.
			{save: file("Right", "Other", "TRACKNUMBER=6", "DATE=1999"), want: but(song, func(f *fileTags) { f.Album, f.Title = "Mine", "Right" })},
			// Once the file names it too, the album follows the file again.
			{save: file("Right", "Mine", "TRACKNUMBER=7", "DATE=1998"), want: but(song, func(f *fileTags) { f.Album, f.Title, f.TrackNo, f.Year = "Mine", "Right", 7, 1998 })},
			{save: file("Right", "New", "TRACKNUMBER=8", "DATE=1997"), want: but(song, func(f *fileTags) { f.Album, f.Title, f.TrackNo, f.Year = "New", "Right", 8, 1997 })},
		}},
		{"album given another artist", numbered, []step{
			{set: editAlbum(func(sfx string) library.AlbumPatch { return library.AlbumPatch{AlbumArtist: str("Artist " + sfx)} }), want: song},
			{save: file("Right", "Album", "TRACKNUMBER=6", "DATE=1999"), want: but(song, func(f *fileTags) { f.Title, f.TrackNo, f.Year = "Right", 6, 1999 })},
			{save: file("Right", "Other", "TRACKNUMBER=7"), want: but(song, func(f *fileTags) { f.Title, f.TrackNo, f.Year = "Right", 6, 1999 })},
		}},
		{"TIDAL album", file("Song", "Album"), []step{
			{set: tidal("Release"), want: but(song, func(f *fileTags) { f.Album = "Release" })},
			{save: file("Right", "Album", "TRACKNUMBER=1", "DATE=1999", "GENRE=Jazz"), want: but(song, func(f *fileTags) { f.Album, f.Title, f.Genre = "Release", "Right", "Jazz" })},
			{save: file("Right", "Release", "TRACKNUMBER=2", "DISCNUMBER=1", "DATE=2002"), want: but(song, func(f *fileTags) {
				f.Album, f.Title, f.TrackNo, f.DiscNo, f.Year = "Release", "Right", 2, 1, 2002
			})},
			// The file doesn't know better by saying nothing, or another album.
			{save: file("Right", "Release"), want: but(song, func(f *fileTags) { f.Album, f.Title, f.TrackNo, f.DiscNo, f.Year = "Release", "Right", 2, 1, 2002 })},
			{save: file("Right", "Other"), want: but(song, func(f *fileTags) { f.Album, f.Title, f.TrackNo, f.DiscNo, f.Year = "Release", "Right", 2, 1, 2002 })},
		}},
		{"TIDAL album of the same name", file("Song", "Album"), []step{
			{set: tidal("Album"), want: song},
			{save: file("Song", "Other", "TRACKNUMBER=1"), want: song},
		}},
		{"tags that say more", numbered, []step{
			{save: []string{"TITLE=Right"}, want: song},
			{save: []string{"TITLE=Right", "ARTIST=Other"}, want: song},
			// The title was right all along; now the file is as full.
			{save: file("Right", "Album", "TRACKNUMBER=5", "DATE=2001"), want: but(song, func(f *fileTags) { f.Title = "Right" })},
		}},
		{"compilation", file("Song", "Album", "ALBUMARTIST=Various Artists"), []step{
			{save: file("Song", "Right", "ALBUMARTIST=Various Artists"), want: fileTags{Title: "Song", Artists: "Artist:primary", Album: "Right"}},
		}},
		{"no album", []string{"TITLE=Song", "ARTIST=Artist"}, []step{
			{save: []string{"TITLE=Right", "ARTIST=Artist", "TRACKNUMBER=2"}, want: fileTags{Title: "Right", Artists: "Artist:primary", TrackNo: 2}},
			{save: file("Right", "Album"), want: fileTags{Title: "Right", Artists: "Artist:primary", Album: "Album"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			// Names are the test's own, so that its albums and artists are too.
			own := func(tags []string) []string {
				out := make([]string, len(tags))
				for i, tag := range tags {
					out[i] = tag
					if strings.HasPrefix(tag, "ARTIST=") || strings.HasPrefix(tag, "ALBUM=") {
						out[i] += " " + m.sfx
					}
				}
				return out
			}
			path := m.song(m.primary, "song.flac", "Song", own(tc.first)...)
			id := m.ingest(path)
			m.love(id)
			for i, s := range tc.steps {
				if s.set != nil {
					s.set(m, id)
				} else {
					m.save(path, "Song", own(s.save)...)
				}
				want := s.want
				want.Artists = "Artist " + m.sfx + ":primary"
				if want.Album != "" {
					want.Album += " " + m.sfx
				}
				t.Logf("step %d", i)
				m.rescan()
				m.wantShown(id, want)
				m.steady(id)
			}
			m.wantOnly(id, path)
		})
	}
}

// A track can show the tags of a duplicate in a read-only root. A correction
// there shows, and one in the track's own file ends it.
func TestCorrectedTagsOfASwappedDuplicate(t *testing.T) {
	m := newMovedLibrary(t)
	artist := "Artist " + m.sfx
	bare := m.song(m.primary, "bare.flac", "Song", "TITLE=Bare")
	id := m.ingest(bare)
	m.love(id)
	twin := m.song(m.extra, "twin.flac", "Song", "TITLE=Twin", "ARTIST="+artist, "ALBUM=Album "+m.sfx)
	m.rescan()
	check := func(title, album string, alias string) {
		t.Helper()
		want := trackSnapshot{Title: title, FilePath: bare, Album: album + " " + m.sfx, Artists: []string{artist + ":primary"}, Aliases: []string{twin + "|" + alias}}
		if s := snapshotTrack(t, m.ctx, m.pool, id); !reflect.DeepEqual(s, want) {
			t.Fatalf("got  %+v\nwant %+v", s, want)
		}
	}
	check("Twin", "Album", "Bare||Others")
	m.steady(id)

	m.save(twin, "Song", "TITLE=Better twin", "ARTIST="+artist, "ALBUM=Album "+m.sfx, "GENRE=Jazz")
	m.rescan()
	check("Better twin", "Album", "Bare||Others")
	m.steady(id)
	m.save(twin, "Song", "TITLE=Lost") // less than the track shows
	m.rescan()
	check("Better twin", "Album", "Bare||Others")

	// What the own file says is still less than what the track shows.
	m.save(bare, "Song", "TITLE=Still bare")
	m.rescan()
	check("Better twin", "Album", "Bare||Others")
	m.steady(id)
	m.save(bare, "Song", "TITLE=Own", "ARTIST="+artist, "ALBUM=Own album "+m.sfx)
	m.rescan()
	check("Own", "Own album", "Better twin|"+artist+"|Album "+m.sfx)
	if got := m.shown(id); got.Genre != "" {
		t.Errorf("the duplicate's genre %q is left", got.Genre)
	}
	m.steady(id)
	m.save(twin, "Song", "TITLE=Twin again", "ARTIST="+artist, "ALBUM=Album "+m.sfx)
	m.rescan()
	if got := m.shown(id).Title; got != "Own" {
		t.Errorf("track shows the title %q of a file it no longer follows", got)
	}
	if got := m.refs(id); got != loved {
		t.Errorf("track has %s; want %s", got, loved)
	}
}

// An album renamed in the app stays when the track's own file ends a swap.
func TestASwapEndsInTheRenamedAlbum(t *testing.T) {
	m := newMovedLibrary(t)
	artist := "ARTIST=Artist " + m.sfx
	bare := m.song(m.primary, "bare.flac", "Song", "TITLE=Bare")
	id := m.ingest(bare)
	m.ingest(m.song(m.extra, "twin.flac", "Song", "TITLE=Twin", artist, "ALBUM=Album "+m.sfx))
	mine := "Mine " + m.sfx
	m.exec(`UPDATE albums SET title = $2, updated_at = NOW() WHERE id = (SELECT album_id FROM tracks WHERE id = $1)`, id, mine)
	m.save(bare, "Song", "TITLE=Own", artist, "ALBUM=Own album "+m.sfx)
	m.rescan()
	m.wantShown(id, fileTags{Title: "Own", Artists: "Artist " + m.sfx + ":primary", Album: mine})
	m.steady(id)
}

// Linked files keep their own tags, and the pair stays as it is.
func TestCorrectedTagsOfLinkedFiles(t *testing.T) {
	m := newMovedLibrary(t)
	artist, album := "ARTIST=Artist "+m.sfx, "ALBUM=Album "+m.sfx
	wav := m.song(m.primary, "wav/song.flac", "Studio", "TITLE=Studio", artist, album)
	mp3 := m.song(m.primary, "mp3/song.flac", "Encoded", "TITLE=Encoded", artist, album)
	shown, hidden := m.ingest(wav), m.ingest(mp3)
	if id, err := m.lib.LinkTracks(m.ctx, shown, hidden); err != nil || id != shown {
		t.Fatalf("shown = %s, %v; want %s", id, err, shown)
	}
	m.love(shown)
	m.save(mp3, "Encoded", "TITLE=Encoded right", artist, album)
	m.rescan()
	m.save(wav, "Studio", "TITLE=Studio right", artist, album)
	m.rescan()
	for id, title := range map[uuid.UUID]string{shown: "Studio right", hidden: "Encoded right"} {
		if got := m.shown(id).Title; got != title {
			t.Errorf("title %q, want %q", got, title)
		}
	}
	m.steady(shown, hidden)
	var linkedTo *uuid.UUID
	if err := m.pool.QueryRow(m.ctx, `SELECT linked_to FROM tracks WHERE id = $1`, hidden).Scan(&linkedTo); err != nil || linkedTo == nil || *linkedTo != shown {
		t.Errorf("hidden track is linked to %v (%v), want %s", linkedTo, err, shown)
	}
	if got := m.refs(shown); got != loved {
		t.Errorf("track has %s; want %s", got, loved)
	}
}

// A better version saved from TIDAL replaces a track's file. Its tags are
// TIDAL's, not a correction.
func TestTheTagsOfAnotherFileAreNoCorrection(t *testing.T) {
	m := newMovedLibrary(t)
	artist, album := "ARTIST=Artist "+m.sfx, "ALBUM=Album "+m.sfx
	id := m.ingest(m.song(m.primary, "song.flac", "Song", "TITLE=Song", artist, album))
	m.fromBefore(id, time.Now().AddDate(-30, 0, 0)) // no edits were marked then
	m.forceRescan()
	want := m.shown(id)
	better := filepath.Join(m.primary, "song (1).flac")
	m.save(better, "Song", "TITLE=Song (Remastered)", artist, album)
	m.exec(`UPDATE tracks SET file_path = $2 WHERE id = $1`, id, better)
	if err := os.Remove(filepath.Join(m.primary, "song.flac")); err != nil {
		t.Fatal(err)
	}
	m.rescan()
	m.wantShown(id, want)
	m.save(better, "Song", "TITLE=Right", artist, album)
	m.rescan()
	want.Title = "Right"
	m.wantShown(id, want)
	m.steady(id)
}

// Personal uploads are read when they are uploaded and never again.
func TestPersonalUploadsAreLeftAlone(t *testing.T) {
	m := newMovedLibrary(t)
	path := filepath.Join(m.primary, ".users", m.user.String(), "song.flac")
	writeFLAC(t, path, "Song "+m.sfx, "TITLE=Upload", "ARTIST=Artist "+m.sfx)
	out := m.svc.IngestFileAs(m.ctx, path, &m.user, true)
	if out.Err != nil {
		t.Fatal(out.Err)
	}
	m.save(path, "Song", "TITLE=Changed", "ARTIST=Artist "+m.sfx)
	m.rescan()
	m.forceRescan()
	if err := m.svc.KeepFileTags(m.ctx); err != nil {
		t.Fatal(err)
	}
	m.wantShown(out.TrackID, fileTags{Title: "Upload", Artists: "Artist " + m.sfx + ":primary"})
	// Even when the same song is uploaded again after it was deleted.
	m.exec(`UPDATE tracks SET deleted_at = NOW() WHERE id = $1`, out.TrackID)
	marked := m.ingest(m.song(m.primary, "marked.flac", "Marked", "TITLE=Marked"))
	m.exec(`UPDATE tracks SET metadata_edited_at = NOW() - INTERVAL '1 day' WHERE id = $1`, marked)
	if again := m.svc.IngestFileAs(m.ctx, path, &m.user, true); again.TrackID != out.TrackID {
		t.Fatalf("uploaded again: %+v", again)
	}
	m.wantShown(out.TrackID, fileTags{Title: "Upload", Artists: "Artist " + m.sfx + ":primary"})
	var meta string
	if err := m.pool.QueryRow(m.ctx, `SELECT external_meta::text FROM tracks WHERE id = $1`, out.TrackID).Scan(&meta); err != nil || meta != "{}" {
		t.Errorf("external_meta = %s, %v", meta, err)
	}
}

// Until the server saves a shared file with the same audio, which the track
// then plays and follows.
func TestAPromotedUploadFollowsTheSharedFile(t *testing.T) {
	m := newMovedLibrary(t)
	upload := filepath.Join(m.primary, ".users", m.user.String(), "song.flac")
	writeFLAC(t, upload, "Song "+m.sfx, "TITLE=Upload", "ARTIST=Artist "+m.sfx)
	out := m.svc.IngestFileAs(m.ctx, upload, &m.user, true)
	if out.Err != nil {
		t.Fatal(out.Err)
	}
	m.exec(`UPDATE tracks SET created_at = NOW() - INTERVAL '30 years' WHERE id = $1`, out.TrackID)
	path := m.song(m.primary, "song.flac", "Song", "TITLE=Shared", "ARTIST=Artist "+m.sfx)
	if saved := m.svc.IngestFileAs(m.ctx, path, nil, true); saved.Err != nil || saved.TrackID != out.TrackID {
		t.Fatalf("the shared file got a track of its own: %+v", saved)
	}
	m.save(path, "Song", "TITLE=Right", "ARTIST=Artist "+m.sfx)
	m.rescan()
	m.wantShown(out.TrackID, fileTags{Title: "Right", Artists: "Artist " + m.sfx + ":primary"})
	m.steady(out.TrackID)
}

// art is a tag with a cover of that shade.
func art(t *testing.T, shade uint8) string {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 32, 32))
	for i := range img.Pix {
		img.Pix[i] = shade
	}
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	be := binary.BigEndian.AppendUint32
	b := be(be(nil, 3), 9)
	b = append(b, "image/png"...)
	b = be(be(be(be(be(b, 0), 32), 32), 8), 0)
	b = append(be(b, uint32(data.Len())), data.Bytes()...)
	return "METADATA_BLOCK_PICTURE=" + base64.StdEncoding.EncodeToString(b)
}

type albumRow struct {
	Title, Artist, Cover string
	Year                 int
	Compilation          bool
}

func (m *movedLibrary) album(track uuid.UUID) (a albumRow) {
	m.t.Helper()
	if err := m.pool.QueryRow(m.ctx, `
		SELECT a.title, COALESCE(ar.name, ''), COALESCE(a.cover_art_path, ''), COALESCE(a.release_year, 0), a.is_compilation
		FROM tracks t JOIN albums a ON a.id = t.album_id LEFT JOIN artists ar ON ar.id = a.album_artist_id
		WHERE t.id = $1`, track).Scan(&a.Title, &a.Artist, &a.Cover, &a.Year, &a.Compilation); err != nil {
		m.t.Fatal(err)
	}
	return a
}

// Covers, album artist and year belong to the album. An album keeps them
// through a correction, whichever song of it is read first.
func TestCorrectedTagsKeepTheAlbumTogether(t *testing.T) {
	m := newMovedLibrary(t)
	artist, other := "Artist "+m.sfx, "Other "+m.sfx
	tags := func(n, album, albumArtist, year string, more ...string) []string {
		return append([]string{"TITLE=Song " + n, "ARTIST=" + artist, "ALBUM=" + album + " " + m.sfx, "ALBUMARTIST=" + albumArtist,
			"TRACKNUMBER=" + n, "DATE=" + year}, more...)
	}
	one, two := filepath.Join(m.primary, "1.flac"), filepath.Join(m.primary, "2.flac")
	m.save(one, "One", tags("1", "Abum", artist, "2000", art(t, 10))...)
	m.save(two, "Two", tags("2", "Abum", artist, "2000")...)
	ids := []uuid.UUID{m.ingest(one), m.ingest(two)}
	cover := m.album(ids[0]).Cover
	if cover == "" {
		t.Fatal("the album has no cover")
	}
	want := func(want albumRow) {
		t.Helper()
		m.rescan()
		for _, id := range ids {
			if got := m.album(id); got != want {
				t.Fatalf("album = %+v, want %+v", got, want)
			}
		}
		m.steady(ids...)
		if got := m.album(ids[0]); got != want {
			t.Fatalf("after more rescans the album is %+v, want %+v", got, want)
		}
	}
	name := func(s string) string { return s + " " + m.sfx }

	// A corrected year, once both songs agree on it.
	m.save(one, "One", tags("1", "Abum", artist, "1999", art(t, 10))...)
	m.rescan()
	if got := m.album(ids[0]).Year; got != 2000 {
		t.Errorf("album year = %d while a song says 2000", got)
	}
	m.save(two, "Two", tags("2", "Abum", artist, "1999")...)
	want(albumRow{name("Abum"), artist, cover, 1999, false})

	// The year of an album linked to a TIDAL release is the release's.
	m.exec(`UPDATE albums SET tidal_album_id = 'tidal ' || $2 WHERE id = (SELECT album_id FROM tracks WHERE id = $1)`, ids[0], m.sfx)
	m.save(one, "One", tags("1", "Abum", artist, "1998")...)
	m.save(two, "Two", tags("2", "Abum", artist, "1998")...)
	want(albumRow{name("Abum"), artist, cover, 1999, false})

	// A corrected name, in files that have no cover by now: someone set the
	// album's in the app, or took them out of the files.
	m.save(one, "One", tags("1", "Album", artist, "1999")...)
	m.rescan()
	if got := m.album(ids[0]).Cover; got != "" {
		t.Errorf("the song took the cover %q along from an album that is still there", got)
	}
	m.save(two, "Two", tags("2", "Album", artist, "1999")...)
	want(albumRow{name("Album"), artist, cover, 1999, false})

	// A corrected album artist makes it another album, with the files' cover.
	m.save(one, "One", tags("1", "Album", other, "1999", art(t, 200))...)
	m.save(two, "Two", tags("2", "Album", other, "1999", art(t, 200))...)
	m.rescan()
	changed := m.album(ids[0]).Cover
	if changed == "" || changed == cover {
		t.Errorf("cover = %q, was %q", changed, cover)
	}
	want(albumRow{name("Album"), other, changed, 1999, false})

	// An album that is there keeps its cover.
	m.save(one, "One", tags("1", "Album", other, "1999", art(t, 90))...)
	want(albumRow{name("Album"), other, changed, 1999, false})

	m.save(one, "One", tags("1", "Album", "Various Artists", "1999", art(t, 200))...)
	m.save(two, "Two", tags("2", "Album", "Various Artists", "1999", art(t, 200))...)
	want(albumRow{name("Album"), "", changed, 1999, true})

	// Edited in the app, the album is no longer the files'.
	m.exec(`DELETE FROM albums a WHERE title = $1 AND NOT EXISTS (SELECT 1 FROM tracks WHERE album_id = a.id)`, name("Album"))
	m.exec(`UPDATE albums SET album_artist_id = (SELECT id FROM artists WHERE name = $2)
		WHERE id = (SELECT album_id FROM tracks WHERE id = $1)`, ids[0], artist)
	m.save(one, "One", tags("1", "Album", "Various Artists", "1970")...)
	m.save(two, "Two", tags("2", "Album", "Various Artists", "1970")...)
	want(albumRow{name("Album"), artist, changed, 1999, true})

	// Albums without songs are kept, but nobody gets to see them.
	albums, err := m.lib.ListAlbums(m.ctx, m.user, 100, 0, m.sfx)
	if err != nil {
		t.Fatal(err)
	}
	if len(albums) != 1 {
		t.Errorf("albums listed: %+v, want one", albums)
	}
}

// Earlier versions read corrected files and ignored them, without keeping
// what they said. Nor did they always mark what was edited in the app. The
// tags are read once in the background, which changes nothing by itself.
func TestTagsFromEarlierVersions(t *testing.T) {
	const day = 24 * time.Hour
	song := fileTags{Title: "Song", Artists: "Artist:primary", Album: "Album", TrackNo: 5, Year: 2001}
	// The year is gone from the file, or was never there but in a duplicate.
	right := fileTags{Title: "Right", Artists: "Right artist:primary", Album: "Right album", Genre: "Jazz", Year: 2001}
	corrected := []string{"TITLE=Right", "ARTIST=Right artist", "ALBUM=Right album", "GENRE=Jazz"}
	first := []string{"TITLE=Song", "ARTIST=Artist", "ALBUM=Album", "TRACKNUMBER=5", "DATE=2001"}
	but := func(f fileTags, change func(*fileTags)) fileTags { change(&f); return f }
	rename := func(m *movedLibrary, id uuid.UUID) {
		m.exec(`UPDATE albums SET title = 'Mine ' || $2, updated_at = NOW() + INTERVAL '1 second'
			WHERE id = (SELECT album_id FROM tracks WHERE id = $1)`, id, m.sfx)
	}
	retitle := func(m *movedLibrary, id uuid.UUID) {
		m.exec(`UPDATE tracks SET title = 'Mine', updated_at = NOW() WHERE id = $1`, id)
	}
	for _, tc := range []struct {
		name string
		// The track is from before edits in the app were marked.
		early  bool
		edit   func(m *movedLibrary, id uuid.UUID)
		file   []string // what the file says since, nil if nobody changed it
		forced fileTags // after a forced rescan
		saved  fileTags // after the file's title, and only that, became "New"
	}{
		{"ignored corrections", false, nil, corrected, right, but(right, func(f *fileTags) { f.Title = "New" })},
		{"ignored corrections, or old edits", true, nil, corrected, song, but(song, func(f *fileTags) { f.Title = "New" })},
		{"an old edit", true, retitle, nil, but(song, func(f *fileTags) { f.Title = "Mine" }), but(song, func(f *fileTags) { f.Title = "New" })},
		{"an old edit of a file rewritten since", true, retitle, []string{"TITLE=Song", "ARTIST=Artist", "ALBUM=Album", "TRACKNUMBER=5", "DATE=2001", "GENRE=Jazz"},
			but(song, func(f *fileTags) { f.Title = "Mine" }), but(song, func(f *fileTags) { f.Title = "New" })},
		{"a renamed album", false, rename, nil, but(song, func(f *fileTags) { f.Album = "Mine" }), but(song, func(f *fileTags) { f.Album, f.Title = "Mine", "New" })},
		{"a renamed album that got another song", false, func(m *movedLibrary, id uuid.UUID) {
			rename(m, id)
			m.ingest(m.song(m.primary, "new.flac", "New", "TITLE=New", "ARTIST=Artist "+m.sfx, "ALBUM=Mine "+m.sfx))
		}, nil, but(song, func(f *fileTags) { f.Album = "Mine" }), but(song, func(f *fileTags) { f.Album, f.Title = "Mine", "New" })},
		{"a renamed album, and ignored corrections", false, rename, corrected,
			but(right, func(f *fileTags) { f.Album, f.TrackNo = "Mine", 5 }), but(right, func(f *fileTags) { f.Album, f.TrackNo, f.Title = "Mine", 5, "New" })},
	} {
		for _, reader := range []string{"background", "watcher"} {
			t.Run(tc.name+", first read by the "+reader, func(t *testing.T) {
				m := newMovedLibrary(t)
				own := func(tags []string) []string {
					out := append([]string(nil), tags...)
					for i, tag := range out {
						if strings.HasPrefix(tag, "ARTIST=") || strings.HasPrefix(tag, "ALBUM=") {
							out[i] += " " + m.sfx
						}
					}
					return out
				}
				named := func(f fileTags) fileTags {
					f.Artists = f.Artists[:len(f.Artists)-len(":primary")] + " " + m.sfx + ":primary"
					f.Album += " " + m.sfx
					return f
				}
				path := m.song(m.primary, "song.flac", "Song", own(first)...)
				id := m.ingest(path)
				m.love(id)
				added := time.Now()
				if tc.early {
					added = added.AddDate(-30, 0, 0)
				} else {
					marked := m.ingest(m.song(m.primary, "marked.flac", "Marked", "TITLE=Marked"))
					m.exec(`UPDATE tracks SET metadata_edited_at = $2 WHERE id = $1`, marked, added.Add(-day))
				}
				m.exec(`UPDATE albums SET updated_at = $2 WHERE id = (SELECT album_id FROM tracks WHERE id = $1)`, id, added)
				if tc.edit != nil {
					tc.edit(m, id)
				}
				before := m.shown(id)
				if tc.early && tc.file == nil {
					// The file is as old as the track.
					if err := os.Chtimes(path, added, added); err != nil {
						t.Fatal(err)
					}
				} else if tc.file != nil {
					m.save(path, "Song", own(tc.file)...)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				m.exec(`UPDATE tracks SET ingested_file_size = $2, ingested_mtime_ns = $3 WHERE id = $1`, id, info.Size(), info.ModTime().UnixNano())
				m.fromBefore(id, added)

				if reader == "background" {
					for range 2 {
						if err := m.svc.KeepFileTags(m.ctx); err != nil {
							t.Fatal(err)
						}
						m.rescan()
						m.wantShown(id, before)
					}
				}
				m.forceRescan()
				m.wantShown(id, named(tc.forced))
				m.steady(id)

				tags := first
				if tc.file != nil {
					tags = tc.file
				}
				m.save(path, "Song", own(tags)...) // rewritten with the same tags
				m.rescan()
				m.wantShown(id, named(tc.forced))
				m.save(path, "Song", own(append([]string{"TITLE=New"}, tags[1:]...))...)
				m.rescan()
				m.wantShown(id, named(tc.saved))
				m.steady(id)
				if got := m.refs(id); got != loved {
					t.Errorf("track has %s; want %s", got, loved)
				}
			})
		}
	}
}

// The background reading leaves a file that changed since to the next rescan,
// which shows the change, and files one without tags as a rescan does.
func TestFirstReadingOfTags(t *testing.T) {
	m := newMovedLibrary(t)
	marked := m.ingest(m.song(m.primary, "marked.flac", "Marked", "TITLE=Marked"))
	m.exec(`UPDATE tracks SET metadata_edited_at = NOW() - INTERVAL '1 day' WHERE id = $1`, marked)
	path := m.song(m.primary, "song.flac", "Song", "TITLE=Wrong", "ARTIST=Artist "+m.sfx)
	bare := m.song(m.primary, "bare.flac", "Bare", "TITLE=Bare")
	id, bareID := m.ingest(path), m.ingest(bare)
	m.fromBefore(id, time.Now())
	m.fromBefore(bareID, time.Now())
	m.save(path, "Song", "TITLE=Right", "ARTIST=Artist "+m.sfx)
	if err := m.svc.KeepFileTags(m.ctx); err != nil {
		t.Fatal(err)
	}
	m.save(bare, "Bare", "TITLE=Bare", "ARTIST=Artist "+m.sfx)
	m.rescan()
	m.wantShown(id, fileTags{Title: "Right", Artists: "Artist " + m.sfx + ":primary"})
	m.wantShown(bareID, fileTags{Title: "Bare", Artists: "Artist " + m.sfx + ":primary"})
	m.steady(id, bareID)
}

// The same for a track that shows the tags of a duplicate: a correction in
// either file was ignored.
func TestTagsFromEarlierVersionsOfASwappedDuplicate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		saves func(m *movedLibrary, bare, twin string)
		want  fileTags
	}{
		{"nothing corrected", nil, fileTags{Title: "Twin", Artists: "Artist:primary", Album: "Album", Year: 1999}},
		{"the own file corrected", func(m *movedLibrary, bare, twin string) {
			m.save(bare, "Song", "TITLE=Own", "ARTIST=Artist "+m.sfx, "ALBUM=Own "+m.sfx)
		}, fileTags{Title: "Own", Artists: "Artist:primary", Album: "Own"}},
		{"the duplicate corrected", func(m *movedLibrary, bare, twin string) {
			m.save(twin, "Song", "TITLE=Better twin", "ARTIST=Artist "+m.sfx, "ALBUM=Album "+m.sfx)
		}, fileTags{Title: "Better twin", Artists: "Artist:primary", Album: "Album", Year: 1999}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedLibrary(t)
			marked := m.ingest(m.song(m.primary, "marked.flac", "Marked", "TITLE=Marked"))
			m.exec(`UPDATE tracks SET metadata_edited_at = NOW() - INTERVAL '1 day' WHERE id = $1`, marked)
			bare := m.song(m.primary, "bare.flac", "Song", "TITLE=Bare", "DATE=1999")
			id := m.ingest(bare)
			twin := filepath.Join(m.extra, "twin.flac")
			m.save(twin, "Song", "TITLE=Twin", "ARTIST=Artist "+m.sfx, "ALBUM=Album "+m.sfx)
			m.ingest(twin)
			if tc.saves != nil {
				tc.saves(m, bare, twin)
			}
			m.fromBefore(id, time.Now())
			m.exec(`UPDATE albums SET updated_at = t.created_at FROM tracks t WHERE t.id = $1 AND albums.id = t.album_id`, id)
			m.forceRescan()
			tc.want.Artists = "Artist " + m.sfx + ":primary"
			tc.want.Album += " " + m.sfx
			m.wantShown(id, tc.want)
			m.steady(id)
		})
	}
}
