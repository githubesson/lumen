package apitracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/githubesson/lumen/internal/testdb"
	"github.com/githubesson/lumen/internal/testmedia"
)

func TestCompareEntryMetadata(t *testing.T) {
	tracker := Tracker{TrackerName: "Artist Tracker"}
	entry := Entry{ID: 1, RowNumber: 10, Name: "Song", Era: "Era", Type: "Leak"}
	base := entryMetadata(tracker, Pin{}, entry, BuildContext(tracker, Pin{}, entry))
	moved := entry
	moved.RowNumber = 11
	renamed := entry
	renamed.Name = "Song (v2)"
	for _, tc := range []struct {
		name                string
		prev                json.RawMessage
		next                Entry
		wantTags, wantDiffs bool
	}{
		{"same", base, entry, false, false},
		{"row moved", base, moved, false, true},
		{"title changed", base, renamed, true, true},
		// Recorded before year/genre/comment were: not a tag change.
		{"older record", json.RawMessage(`{"title":"Song","era":"Era","primary_artist":"Artist","featured":[],"producer":""}`), entry, false, true},
		{"no record", nil, entry, true, true},
	} {
		track := BuildContext(tracker, Pin{}, tc.next)
		patch, differs := compareEntryMetadata(tc.prev, entryMetadata(tracker, Pin{}, tc.next, track), track)
		tags := patch != (library.TrackPatch{})
		if tags != tc.wantTags || differs != tc.wantDiffs {
			t.Errorf("%s: tags=%v differs=%v, want %v %v", tc.name, tags, differs, tc.wantTags, tc.wantDiffs)
		}
	}
	// A file that is one of several its link stood for never took the
	// row's title, so a new title alone changes none of its tags. ("(v2)"
	// above also lands in the comment, which it does take.)
	retitled := entry
	retitled.Name = "Another Song"
	oneOfMany := func(e Entry) (library.TrackPatch, bool) {
		tc := BuildContext(tracker, Pin{}, e)
		tc.OneOfMany = true
		return compareEntryMetadata(base, entryMetadata(tracker, Pin{}, e, tc), tc)
	}
	if patch, differs := oneOfMany(retitled); patch != (library.TrackPatch{}) || !differs {
		t.Errorf("one of many, title changed: patch=%+v differs=%v, want no patch and updated history", patch, differs)
	}
	if patch, _ := oneOfMany(renamed); patch.Title != nil || patch.Comments == nil {
		t.Errorf("one of many, version added: want just the comment, got %+v", patch)
	}
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// rescanFixture is a pin with one earlier download: a track playing from
// song.flac under the pin's root, recorded with entry's tags, which the
// download applied.
type rescanFixture struct {
	ctx       context.Context
	pool      *pgxpool.Pool
	store     *Store
	lib       *library.Store
	pin       Pin
	root      string
	trackID   uuid.UUID
	tracker   Tracker
	entry     Entry
	era       string
	sourceURL string
	downloads int
}

func newRescanFixture(t *testing.T, trackerID int64) *rescanFixture {
	t.Helper()
	ctx, pool := testdb.Open(t, "")
	root := t.TempDir()
	store := NewStore(pool)
	pin, err := store.AddPin(ctx, AddPinInput{APIBaseURL: "https://tracker.example/api", TrackerID: trackerID, RootPath: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DeletePin(context.Background(), pin.ID) })
	lib := library.NewStore(pool)
	sfx := uuid.NewString()[:8]
	artist, era := "Rescan Artist "+sfx, "Rescan Era "+sfx
	t.Cleanup(func() {
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path,$1)`, root)
		pool.Exec(bg, `DELETE FROM albums WHERE title = $1`, era)
		pool.Exec(bg, `DELETE FROM artists WHERE name = $1`, artist)
	})

	path := filepath.Join(root, "song.flac")
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	trackID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO tracks(id,title,duration_ms,file_path,file_size,format,audio_sha256) VALUES($1,'From tags',1000,$2,5,'flac',$3)`, trackID, path, trackID[:]); err != nil {
		t.Fatal(err)
	}
	f := &rescanFixture{
		ctx: ctx, pool: pool, store: store, lib: lib, pin: pin, root: root, trackID: trackID,
		tracker:   Tracker{TrackerName: artist + " Tracker"},
		entry:     Entry{ID: 5, RowNumber: 3, Name: "Song", Era: era, Type: "Leak"},
		era:       era,
		sourceURL: "https://files.example/" + sfx,
	}
	tc := BuildContext(f.tracker, pin, f.entry)
	if err := lib.UpdateTrack(ctx, trackID, tc.Patch()); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordDownload(ctx, DownloadInput{
		PinID: pin.ID, EntryID: f.entry.ID, SourceURL: f.sourceURL, FilePath: path,
		Status: StatusDownloaded, TrackID: &trackID, Metadata: entryMetadata(f.tracker, pin, f.entry, tc),
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *rescanFixture) title(t *testing.T) string {
	t.Helper()
	var got string
	if err := f.pool.QueryRow(f.ctx, `SELECT title FROM tracks WHERE id=$1`, f.trackID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *rescanFixture) edit(t *testing.T, to string) {
	t.Helper()
	if err := f.lib.UpdateTrack(f.ctx, f.trackID, library.TrackPatch{Title: &to}); err != nil {
		t.Fatal(err)
	}
}

// run starts a scan of the fixture's pin.
func (f *rescanFixture) run(t *testing.T) *scanRun {
	t.Helper()
	var summary ScanSummary
	return loadRun(t, f.store, f.pin, &summary)
}

// settle has each of entries, all listing the fixture's link, settle it in
// run as the earlier download.
func (f *rescanFixture) settle(t *testing.T, scanner *Scanner, run *scanRun, entries ...Entry) {
	t.Helper()
	for _, e := range entries {
		tc := BuildContext(f.tracker, f.pin, e)
		if !scanner.previousStillPresent(f.ctx, run, f.sourceURL, entryMetadata(f.tracker, f.pin, e, tc), tc) {
			t.Fatalf("download not settled for entry %d: %+v", e.ID, run.summary)
		}
	}
	if run.summary.Existing != len(entries) {
		t.Fatalf("summary %+v, want %d existing", run.summary, len(entries))
	}
}

// A track downloaded earlier keeps edits made in Lumen until the tracker's
// tags for it change, and its album gets the era cover once, not every scan.
func TestRescanKeepsEditsUntilTrackerChanges(t *testing.T) {
	f := newRescanFixture(t, 2)
	var imageHits atomic.Int32
	img := testPNG(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imageHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(img)
	}))
	t.Cleanup(srv.Close)
	client := NewClient(srv.URL)
	client.HTTP = srv.Client()
	scanner := Scanner{
		Store:   f.store,
		Library: f.lib,
		Ingest: &ingest.Service{
			DB: f.pool, Library: f.lib, Storage: storage.NewLocal(f.root), MusicRoot: f.root,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
	scan := func(e Entry) {
		t.Helper()
		run := f.run(t)
		run.covers = eraCovers{client: client, images: map[string]int64{normalizeEraKey(f.era): 9}, keys: map[int64]string{}}
		f.settle(t, &scanner, run, e)
	}

	f.edit(t, "My title")
	scan(f.entry)
	if got := f.title(t); got != "My title" {
		t.Fatalf("unchanged tracker reverted the edit to %q", got)
	}
	var cover string
	if err := f.pool.QueryRow(f.ctx, `SELECT COALESCE(a.cover_art_path,'') FROM tracks t JOIN albums a ON a.id=t.album_id WHERE t.id=$1`, f.trackID).Scan(&cover); err != nil || cover == "" {
		t.Fatalf("album cover = %q, %v", cover, err)
	}
	if n := imageHits.Load(); n != 1 {
		t.Fatalf("era image fetched %d times", n)
	}

	// A row inserted above moves the entry without changing its tags.
	moved := f.entry
	moved.RowNumber = 4
	scan(moved)
	if got := f.title(t); got != "My title" {
		t.Fatalf("moved row reverted the edit to %q", got)
	}
	if n := imageHits.Load(); n != 1 {
		t.Fatalf("era image fetched again for an album with a cover: %d", n)
	}

	renamed := moved
	renamed.Name = "Song (Remix)"
	scan(renamed)
	if got := f.title(t); got != "Song (Remix)" {
		t.Fatalf("tracker change not applied: %q", got)
	}
	f.edit(t, "Mine again")
	scan(renamed)
	if got := f.title(t); got != "Mine again" {
		t.Fatalf("second scan reverted the edit to %q", got)
	}
}

func TestRescanCorrectsColonCreditsWithoutResettingEdits(t *testing.T) {
	f := newRescanFixture(t, 10)
	scanner := &Scanner{Store: f.store, Library: f.lib}
	guest := "Jules " + uuid.NewString()
	defer f.pool.Exec(f.ctx, "DELETE FROM artists WHERE name IN ($1, $2)", guest, ": "+guest)
	entry := f.entry
	entry.Name = "Song (Prod: Pat) (Feat: " + guest + ")"
	entry.FileDate = "2020"
	// Older scans kept the punctuation at the start of the names.
	old := BuildContext(f.tracker, f.pin, entry)
	old.Composer, old.Featured = ": Pat", []string{": " + guest}
	if err := f.lib.UpdateTrack(f.ctx, f.trackID, old.Patch()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetDownloadMetadata(f.ctx, f.pin.ID, f.sourceURL, entryMetadata(f.tracker, f.pin, entry, old)); err != nil {
		t.Fatal(err)
	}
	title, genre, year, detached := "My title", "My genre", 1999, ""
	if err := f.lib.UpdateTrack(f.ctx, f.trackID, library.TrackPatch{
		Title: &title, Genre: &genre, Year: &year, AlbumTitle: &detached,
	}); err != nil {
		t.Fatal(err)
	}
	f.settle(t, scanner, f.run(t), entry)
	var gotTitle, gotGenre, composer, featured string
	var gotYear int
	var noAlbum bool
	err := f.pool.QueryRow(f.ctx, `
		SELECT t.title, t.genre, t.year, t.album_id IS NULL, t.composer, a.name
		FROM tracks t JOIN track_artists ta ON t.id = ta.track_id
		JOIN artists a ON a.id = ta.artist_id
		WHERE t.id = $1 AND ta.role = 'featured'`, f.trackID).
		Scan(&gotTitle, &gotGenre, &gotYear, &noAlbum, &composer, &featured)
	if err != nil || gotTitle != title || gotGenre != genre || gotYear != year || !noAlbum || composer != "Pat" || featured != guest {
		t.Fatalf("after rescan: %q, %q, %d, detached=%v, composer=%q, featured=%q, err=%v",
			gotTitle, gotGenre, gotYear, noAlbum, composer, featured, err)
	}
}

// A tracker change that fails to apply isn't recorded as applied: the next
// scan still sees it and tries again.
func TestRescanRetriesFailedTagChange(t *testing.T) {
	f := newRescanFixture(t, 4)
	scanner := &Scanner{Store: f.store, Library: f.lib}
	renamed := f.entry
	renamed.Name = "Song (Remix)"
	tc := BuildContext(f.tracker, f.pin, renamed)
	// A year the tracks table can't hold fails the whole update.
	broken := tc
	broken.Year = math.MaxInt32 + 1
	metadata := entryMetadata(f.tracker, f.pin, renamed, broken)
	run := f.run(t)
	if !scanner.previousStillPresent(f.ctx, run, f.sourceURL, metadata, broken) {
		t.Fatal("download not settled")
	}
	if got := f.title(t); got != "Song" {
		t.Fatalf("title after a failed update = %q", got)
	}

	f.settle(t, scanner, f.run(t), renamed)
	if got := f.title(t); got != "Song (Remix)" {
		t.Fatalf("change not applied on the scan after the failure: title %q", got)
	}
}

// scannerForEntry serves one tracker row and its first linked file. An
// inflated total simulates a tracker whose next page is unexpectedly empty.
func (f *rescanFixture) scannerForEntry(t *testing.T, entry Entry, total int, served string) *Scanner {
	t.Helper()
	trackerPath := fmt.Sprintf("/api/v1/trackers/%d", f.pin.TrackerID)
	httpClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := &http.Response{StatusCode: 200, Header: make(http.Header), Request: r}
		var data any
		switch r.URL.Path {
		case trackerPath:
			data = f.tracker
		case trackerPath + "/entries":
			page := entriesPage{Total: total}
			if r.URL.Query().Get("offset") == "0" {
				page.Items = []Entry{entry}
			}
			data = page
		case trackerPath + "/eras":
			data = erasPage{}
		default:
			if r.URL.String() != entry.Links[0] {
				t.Fatalf("unexpected download: %s", r.URL)
			}
			f.downloads++
			file, err := os.Open(served)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body = file
			return resp, nil
		}
		b, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body = io.NopCloser(bytes.NewReader(b))
		return resp, nil
	})}
	return &Scanner{
		Store: f.store, Library: f.lib,
		Client: &Client{HTTP: httpClient}, downloadHTTP: httpClient,
		Ingest: &ingest.Service{
			DB: f.pool, Library: f.lib, Storage: storage.NewLocal(f.root), MusicRoot: f.root,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
}

// A fresh download and a file waiting for its track link both need the
// first tag update retried even when the tracker never changes.
func TestScanPinRetriesInitialMetadata(t *testing.T) {
	f := newRescanFixture(t, 8)
	fresh, relink := f.sourceURL+"/new.flac", f.sourceURL+"/relink.flac"
	served, local := filepath.Join(t.TempDir(), "new.flac"), filepath.Join(f.root, "relink.flac")
	testmedia.WriteFLAC(t, served, fresh, "TITLE=Embedded")
	testmedia.WriteFLAC(t, local, relink, "TITLE=Embedded")
	if err := f.store.RecordDownload(f.ctx, DownloadInput{
		PinID: f.pin.ID, SourceURL: relink, FilePath: local, Status: StatusDownloaded,
	}); err != nil {
		t.Fatal(err)
	}

	entry := f.entry
	entry.Links = []string{fresh, relink}
	// Fail just the ownership query. Ingest and download history still
	// have their working database connection.
	closed, err := pgxpool.NewWithConfig(f.ctx, f.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	scanner := f.scannerForEntry(t, entry, 1, served)
	scanner.Library = library.NewStore(closed)
	track := BuildContext(f.tracker, f.pin, entry)
	metadata := entryMetadata(f.tracker, f.pin, entry, track)
	tracks := map[string]uuid.UUID{}
	scan := func(wantTitle, wantError string) {
		t.Helper()
		summary, err := scanner.ScanPin(f.ctx, f.pin)
		if err != nil || summary.Downloaded+summary.Existing != 2 || f.downloads != 1 {
			t.Fatalf("scan %+v, %v, downloads=%d", summary, err, f.downloads)
		}
		history := f.run(t).history
		for _, link := range entry.Links {
			d := history[link]
			if _, differs := compareEntryMetadata(d.Metadata, metadata, track); differs || d.Error != wantError || d.TrackID == nil {
				t.Fatalf("unexpected history for %s: %+v", link, d)
			}
			if id, ok := tracks[link]; ok && id != *d.TrackID {
				t.Fatalf("track for %s changed from %s to %s", link, id, d.TrackID)
			}
			tracks[link] = *d.TrackID
			var got string
			if err := f.pool.QueryRow(f.ctx, "SELECT title FROM tracks WHERE id=$1", d.TrackID).Scan(&got); err != nil || got != wantTitle {
				t.Errorf("%s: title %q, %v, want %q", link, got, err, wantTitle)
			}
		}
	}
	scan("Embedded", metadataPending)
	scan("Embedded", metadataPending) // still failing
	scanner.Library = f.lib
	scan("Song", "")
	edit := "My edit"
	for _, id := range tracks {
		if err := f.lib.UpdateTrack(f.ctx, id, library.TrackPatch{Title: &edit}); err != nil {
			t.Fatal(err)
		}
	}
	scan(edit, "") // no further writes once the retry succeeds
}

func TestScanPinImportsEntriesBeforeEarlyEmptyPage(t *testing.T) {
	f := newRescanFixture(t, 9)
	entry := f.entry
	entry.Links = []string{f.sourceURL + "/new.flac"}
	served := filepath.Join(t.TempDir(), "new.flac")
	testmedia.WriteFLAC(t, served, entry.Links[0])
	scanner := f.scannerForEntry(t, entry, 2, served)
	summary, scanErr := scanner.ScanPin(f.ctx, f.pin)
	if scanErr == nil || !strings.Contains(scanErr.Error(), "empty page at 1 of 2") ||
		summary.Downloaded != 1 || summary.Ingested != 1 || f.run(t).history[entry.Links[0]].TrackID == nil {
		t.Fatalf("scan = %+v, error = %v", summary, scanErr)
	}
	saved, err := f.store.GetPin(f.ctx, f.pin.ID)
	if err != nil || saved.LastSuccessAt != nil || saved.LastError != scanErr.Error() {
		t.Fatalf("scan status = %+v, error = %v", saved, err)
	}
}

func TestScanPinRetriesHTMLResponse(t *testing.T) {
	f := newRescanFixture(t, 11)
	entry := f.entry
	link := f.sourceURL + "/new.flac"
	entry.Links = []string{link}
	served := filepath.Join(t.TempDir(), "new.flac")
	if err := os.WriteFile(served, []byte("<html><title>try later</title>"), 0o600); err != nil {
		t.Fatal(err)
	}
	scanner := f.scannerForEntry(t, entry, 1, served)
	summary, err := scanner.ScanPin(f.ctx, f.pin)
	if err != nil || summary.Failed != 1 || f.run(t).history[link].Status != StatusFailed {
		t.Fatalf("page: scan = %+v, error = %v", summary, err)
	}
	testmedia.WriteFLAC(t, served, link)
	summary, err = scanner.ScanPin(f.ctx, f.pin)
	if err != nil || summary.Downloaded != 1 || summary.Ingested != 1 || f.downloads != 2 {
		t.Fatalf("retry: scan = %+v, error = %v, downloads = %d", summary, err, f.downloads)
	}
}

// A link listed under two entries with different tags keeps the first
// entry's: the second used to re-apply its own, and the next scan the
// first's again, every scan stamping the track as edited.
func TestLinkListedTwiceKeepsFirstEntrysTags(t *testing.T) {
	f := newRescanFixture(t, 5)
	scanner := &Scanner{Store: f.store, Library: f.lib}
	other := f.entry
	other.ID, other.RowNumber, other.Name = 6, 9, "Song (Alt)"

	f.settle(t, scanner, f.run(t), f.entry, other)
	if got := f.title(t); got != "Song" {
		t.Fatalf("title after the first scan = %q", got)
	}
	f.edit(t, "My title")
	f.settle(t, scanner, f.run(t), f.entry, other)
	if got := f.title(t); got != "My title" {
		t.Fatalf("second scan re-applied tags: title %q", got)
	}
}

// A link recorded as skipped isn't resolved and requested again while the
// reason is about the link and still holds; any other skip is retried.
func TestRecordedSkipFinality(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	store := NewStore(pool)
	pin, err := store.AddPin(ctx, AddPinInput{APIBaseURL: "https://tracker.example/api", TrackerID: 3, RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DeletePin(context.Background(), pin.ID) })
	reasons := map[string]bool{
		"skipped host":                      true,
		`unsupported file extension ".txt"`: true,
		// Recorded when ingest couldn't read .flac yet.
		`unsupported file extension ".flac"`: false,
		"no file extension":                  false,
		"download URL host is not allowed":   false,
		"destination is read-only":           false,
		"unsupported file extension":         false,
	}
	for reason := range reasons {
		if err := store.RecordDownload(ctx, DownloadInput{PinID: pin.ID, SourceURL: "https://files.example/" + reason, Status: StatusSkipped, Error: reason}); err != nil {
			t.Fatal(err)
		}
	}
	scanner := Scanner{Store: store}
	for reason, final := range reasons {
		var summary ScanSummary
		run := loadRun(t, store, pin, &summary)
		if got := scanner.previousStillPresent(ctx, run, "https://files.example/"+reason, nil, TrackContext{}); got != final || (summary.Skipped == 1) != final {
			t.Errorf("%q: settled=%v skipped=%d, want final=%v", reason, got, summary.Skipped, final)
		}
	}
	checkOutdatedPixeldrainSkips(t, func(link, resolved, reason string) bool {
		if err := store.RecordDownload(ctx, DownloadInput{PinID: pin.ID, SourceURL: link, ResolvedURL: resolved, Status: StatusSkipped, Error: reason}); err != nil {
			t.Fatal(err)
		}
		var summary ScanSummary
		return scanner.previousStillPresent(ctx, loadRun(t, store, pin, &summary), link, nil, TrackContext{})
	})
}

// checkOutdatedPixeldrainSkips records final-looking skips of pixeldrain
// links through record, which reports whether the scan then settles the
// link. One recorded before pixeldrain support, when the page was fetched
// and named after a row like "Song (prod. Metro)", gets another look; one
// whose file came from a mirror stays settled.
func checkOutdatedPixeldrainSkips(t *testing.T, record func(link, resolved, reason string) bool) {
	t.Helper()
	if record("https://pixeldrain.com/u/old1", "https://pixeldrain.com/u/old1", `unsupported file extension ". Metro)"`) {
		t.Error("a skip from before pixeldrain support stayed settled")
	}
	if !record("https://pixeldrain.com/u/new1", "https://cdn20.pixeldrain.eu.cc/api/file/new1", `unsupported file extension ".zip"`) {
		t.Error("a mirror's unsupported file got another look")
	}
}

// A download record that moves to another file, as a repair landing beside a
// saved page does, keeps none of the old file's track, whether or not ingest
// gave the new file one yet; a record about the same file keeps it. Both the
// store and the scan's history follow the rule.
func TestRecordDownloadDropsTheTrackOfAFileItLeaves(t *testing.T) {
	f := newRescanFixture(t, 6)
	scanner := Scanner{Store: f.store}
	var summary ScanSummary
	run := loadRun(t, f.store, f.pin, &summary)
	check := func(when string, want *uuid.UUID) {
		t.Helper()
		stored, err := f.store.downloadsBySource(f.ctx, f.pin.ID)
		if err != nil {
			t.Fatal(err)
		}
		for where, got := range map[string]*uuid.UUID{"store": stored[f.sourceURL].TrackID, "history": run.history[f.sourceURL].TrackID} {
			if (got == nil) != (want == nil) || (got != nil && *got != *want) {
				t.Errorf("%s: %s has track %v, want %v", when, where, got, want)
			}
		}
	}
	scanner.record(f.ctx, run, DownloadInput{PinID: f.pin.ID, SourceURL: f.sourceURL, FilePath: filepath.Join(f.root, "song.flac"), Status: StatusFailed, Error: "download 503"})
	check("failed on the same file", &f.trackID)
	scanner.record(f.ctx, run, DownloadInput{PinID: f.pin.ID, SourceURL: f.sourceURL, Status: StatusFailed, Error: "download 503"})
	check("failed before a file", &f.trackID)
	scanner.record(f.ctx, run, DownloadInput{PinID: f.pin.ID, SourceURL: f.sourceURL, FilePath: filepath.Join(f.root, "song-1.flac"), Status: StatusDownloaded})
	check("saved to another file", nil)
}
