package apitracker

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/downloadfile"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/sourceurl"
	"github.com/githubesson/lumen/internal/storage"
)

// fakePixeldrain serves pixeldrain lists from pixeldrain's API and their
// files from the speed-bypass mirrors, counting reads of each list and file.
type fakePixeldrain struct {
	t     *testing.T
	lists map[string]string // list id → API JSON
	files map[string]string // file id → local file to serve
	mu    sync.Mutex
	reads map[string]int
}

func (f *fakePixeldrain) RoundTrip(r *http.Request) (*http.Response, error) {
	respond := func(code int, h http.Header, body io.ReadCloser) (*http.Response, error) {
		if h == nil {
			h = make(http.Header)
		}
		return &http.Response{StatusCode: code, Status: fmt.Sprint(code), Header: h, Body: body, Request: r}, nil
	}
	notFound := io.NopCloser(strings.NewReader(`{"success":false,"value":"not_found"}`))
	switch {
	case r.URL.Host == "pixeldrain.com" && path.Dir(r.URL.Path) == "/api/list":
		id := path.Base(r.URL.Path)
		f.mu.Lock()
		f.reads[id]++
		f.mu.Unlock()
		body, ok := f.lists[id]
		if !ok {
			return respond(http.StatusNotFound, nil, notFound)
		}
		return respond(http.StatusOK, nil, io.NopCloser(strings.NewReader(body)))
	case strings.HasSuffix(r.URL.Host, ".pixeldrain.eu.cc") && path.Dir(r.URL.Path) == "/api/file":
		f.mu.Lock()
		f.reads[path.Base(r.URL.Path)]++
		f.mu.Unlock()
		src, ok := f.files[path.Base(r.URL.Path)]
		if !ok {
			return respond(http.StatusNotFound, nil, notFound)
		}
		body, err := os.Open(src)
		if err != nil {
			f.t.Fatal(err)
		}
		h := http.Header{"Content-Disposition": {fmt.Sprintf(`inline; filename=%q`, filepath.Base(src))}}
		return respond(http.StatusOK, h, body)
	}
	f.t.Fatalf("unexpected request to %s", r.URL)
	return nil, nil
}

// A scan of tracker rows linking pixeldrain lists: a list link fans out into
// its audio files, which keep their own titles but join the row's era; a link
// to one list item takes the row's title; an item that isn't audio and a list
// without audio are recorded as skips; and one scan reads each list once,
// however many rows link it. When the rows move to another era, the next scan
// moves the files there and they still keep their own titles; when only the
// list's row is renamed, its files' tags are left alone. Links scanned before
// pixeldrain support, whose records describe the file's page, are fetched
// once more, after which their new records settle them.
func TestScanPinDownloadsPixeldrainLinks(t *testing.T) {
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	lib := library.NewStore(pool)
	store := NewStore(pool)
	root := t.TempDir()
	sfx := uuid.NewString()[:8]
	artist, era, era2, mine := "PD Artist "+sfx, "PD Era "+sfx, "PD Era Two "+sfx, "PD Mine "+sfx
	t.Cleanup(func() {
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path,$1)`, root)
		pool.Exec(bg, `DELETE FROM albums a WHERE title = ANY($1) AND NOT EXISTS(SELECT 1 FROM tracks t WHERE t.album_id=a.id)`, []string{era, era2, mine})
		pool.Exec(bg, `DELETE FROM artists WHERE name = $1`, artist)
	})

	served := t.TempDir()
	files := map[string]string{}
	for id, tags := range map[string][]string{
		"a1": {"TITLE=Song One"},
		"b2": {"TITLE=Song Two"},
		"x1": {"TITLE=Solo Tag"},
	} {
		// Different recordings with the same Content-Disposition filename
		// and length must keep separate files and tracks on every scan.
		name := map[string]string{"a1": "one.flac", "b2": "one.flac", "x1": "solo.flac"}[id]
		files[id] = filepath.Join(served, id, name)
		writeTestFLAC(t, files[id], "pd-"+id+"-"+sfx, tags...)
	}
	// The real file behind "Old Page.mp3" has the name the page was saved
	// under.
	files["old1"], files["zip1"] = filepath.Join(served, "old.flac"), filepath.Join(served, "pack.zip")
	files["page1"], files["clip1"] = filepath.Join(served, "Old Page.mp3"), filepath.Join(served, "clip.flac")
	writeTestFLAC(t, files["old1"], "pd-old1-"+sfx, "TITLE=Old Tag")
	writeTestFLAC(t, files["page1"], "pd-page1-"+sfx, "TITLE=Page Tag")
	writeTestFLAC(t, files["clip1"], "pd-clip1-"+sfx, "TITLE=Clip Tag")
	if err := os.WriteFile(files["zip1"], []byte("PK"), 0o600); err != nil {
		t.Fatal(err)
	}
	pd := &fakePixeldrain{t: t, files: files, reads: map[string]int{}, lists: map[string]string{
		"album": `{"files":[{"id":"a1","name":"one.flac"},{"id":"c3","name":"cover.jpg"},{"id":"b2","name":"two.flac"}]}`,
		"era":   `{"files":[{"id":"x1","name":"solo.flac"},{"id":"x2","name":"art.jpg"}]}`,
		"pics":  `{"files":[{"id":"p1","name":"front.jpg"}]}`,
	}}
	entries := func(era, albumRow string) string {
		return fmt.Sprintf(`{"items":[
		{"id":1,"tracker_id":7,"name":%[2]q,"era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/l/album"]},
		{"id":2,"tracker_id":7,"name":"Solo Row","era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/l/era#item=0"]},
		{"id":3,"tracker_id":7,"name":"Art Row","era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/l/era#item=1"]},
		{"id":4,"tracker_id":7,"name":"Pics Row","era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/l/pics"]},
		{"id":5,"tracker_id":7,"name":"Old Song v1.2","era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/u/old1"]},
		{"id":6,"tracker_id":7,"name":"Old Zip v1.2","era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/u/zip1"]},
		{"id":7,"tracker_id":7,"name":"Old Page.mp3","era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/u/page1"]},
		{"id":8,"tracker_id":7,"name":"Old Clip.flac","era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/u/clip1"]}],"total":8}`, era, albumRow)
	}
	api := map[string]string{
		"/api/v1/trackers/7":         fmt.Sprintf(`{"id":7,"tracker_name":%q}`, artist+" Tracker"),
		"/api/v1/trackers/7/entries": entries(era, "Album Row"),
		"/api/v1/trackers/7/eras":    `{"items":[],"total":0}`,
	}
	trackerHTTP := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, ok := api[r.URL.Path]
		if r.URL.Host != "tracker.test" || !ok {
			t.Fatalf("unexpected tracker request to %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}

	pin, err := store.AddPin(ctx, AddPinInput{APIBaseURL: "https://tracker.test/api", TrackerID: 7, RootPath: root, PrimaryArtist: artist})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DeletePin(context.Background(), pin.ID) })
	scanner := Scanner{
		Store:        store,
		Client:       &Client{HTTP: trackerHTTP},
		Ingest:       &ingest.Service{DB: pool, Library: lib, Storage: storage.NewLocal(root), MusicRoot: root, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		Library:      lib,
		FileTimeout:  10 * time.Second,
		downloadHTTP: &http.Client{Transport: pd},
	}
	songs := filepath.Join(root, downloadfile.SanitizeName(era), "Unreleased") // the rows' type
	pageTrack := recordPagesFromBeforeSupport(t, songs, func(path string) *uuid.UUID {
		id, _ := scanner.ingestPath(ctx, path, false)
		return id
	}, func(in DownloadInput) error {
		in.PinID = pin.ID
		return store.RecordDownload(ctx, in)
	})

	summary, err := scanner.ScanPin(ctx, pin)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Downloaded != 6 || summary.Skipped != 3 || summary.Failed != 0 {
		t.Fatalf("first scan: %+v", summary)
	}
	checkTracks := func(era string) {
		t.Helper()
		// The silent track ingest made of the old page is left alone.
		rows, err := pool.Query(ctx, `SELECT t.file_path, t.title, a.title FROM tracks t JOIN albums a ON a.id = t.album_id WHERE starts_with(t.file_path,$1) AND t.id <> $2`, root, pageTrack)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]string{}
		for rows.Next() {
			var file, title, album string
			if err := rows.Scan(&file, &title, &album); err != nil {
				t.Fatal(err)
			}
			got[filepath.Base(file)] = title + " / " + album
		}
		want := map[string]string{
			"one.flac":       "Song One / " + era,
			"one-1.flac":     "Song Two / " + era,
			"solo.flac":      "Solo Row / " + era,
			"old.flac":       "Old Song v1.2 / " + era,
			"Old Page-1.mp3": "Old Page.mp3 / " + era,
			"clip.flac":      "Old Clip.flac / " + era,
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("tracks = %v, want %v", got, want)
		}
	}
	checkTracks(era)
	history, err := store.downloadsBySource(ctx, pin.ID)
	if err != nil {
		t.Fatal(err)
	}
	for link, reason := range map[string]string{
		"https://pixeldrain.com/l/era#item=1": `unsupported file extension ".jpg"`,
		"https://pixeldrain.com/l/pics":       sourceurl.NoAudioFiles,
		"https://pixeldrain.com/u/zip1":       `unsupported file extension ".zip"`,
	} {
		if d := history[link]; d.Status != StatusSkipped || d.Error != reason {
			t.Errorf("%s recorded %q %q, want a skip for %q", link, d.Status, d.Error, reason)
		}
	}
	if pd.reads["era"] != 1 || pd.reads["album"] != 1 {
		t.Fatalf("list reads in one scan = %v", pd.reads)
	}
	if d := history["https://pixeldrain.com/u/page1"]; d.Status != StatusDownloaded || d.FilePath != filepath.Join(songs, "Old Page-1.mp3") || d.TrackID == nil || *d.TrackID == pageTrack {
		t.Fatalf("the saved page's link recorded %+v", d)
	}

	// The next scan, after the rows moved to another era, finds the files in
	// place and moves them along; the jpg item stays skipped without a
	// download, and the list without audio is checked again.
	api["/api/v1/trackers/7/entries"] = entries(era2, "Album Row")
	summary, err = scanner.ScanPin(ctx, pin)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Existing != 6 || summary.Skipped != 3 || summary.Downloaded != 0 || summary.Failed != 0 {
		t.Fatalf("second scan: %+v", summary)
	}
	checkTracks(era2)
	checkOldLinksFetchedOnce(t, pd, songs)
	if pd.reads["a1"] != 1 || pd.reads["b2"] != 1 {
		t.Errorf("same-name downloads fetched again: %v", pd.reads)
	}

	// One of the list's files moved to another album in Lumen. The row's
	// title, the only thing renaming it changes, was never applied to the
	// list's files, so the next scan leaves their tags alone.
	var oneID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM tracks WHERE starts_with(file_path,$1) AND file_path LIKE '%/one.flac'`, root).Scan(&oneID); err != nil {
		t.Fatal(err)
	}
	if err := lib.UpdateTrack(ctx, oneID, library.TrackPatch{AlbumTitle: &mine}); err != nil {
		t.Fatal(err)
	}
	api["/api/v1/trackers/7/entries"] = entries(era2, "Album Row Renamed")
	if summary, err = scanner.ScanPin(ctx, pin); err != nil || summary.Existing != 6 || summary.Failed != 0 {
		t.Fatalf("third scan: %+v, %v", summary, err)
	}
	var album string
	if err := pool.QueryRow(ctx, `SELECT a.title FROM tracks t JOIN albums a ON a.id = t.album_id WHERE t.id = $1`, oneID).Scan(&album); err != nil || album != mine {
		t.Fatalf("one.flac album = %q, %v, want %q", album, err, mine)
	}
}

// recordPagesFromBeforeSupport leaves, through ingest and record, what scans
// before pixeldrain support left in songs for four file links: each fetched
// the file's page and named it after the row. "Old Song v1.2" and "Old Zip
// v1.2" were skipped for the "extension" ".2"; "Old Page.mp3" was saved and
// ingested into a silent track, whose id it returns; "Old Clip.flac" was
// saved too, but ingest refused it.
func recordPagesFromBeforeSupport(t *testing.T, songs string, ingest func(path string) *uuid.UUID, record func(DownloadInput) error) uuid.UUID {
	t.Helper()
	if err := os.MkdirAll(songs, 0o755); err != nil {
		t.Fatal(err)
	}
	// About the size of pixeldrain's real page, since the tag reader can't
	// read a much shorter file, and unique to the test: ingest folds files
	// with the same bytes into one track across the whole database.
	page := []byte("<!doctype html><title>pixeldrain " + songs + "</title>" + strings.Repeat("<p>file viewer</p>\n", 200))
	var pageTrack uuid.UUID
	for _, in := range []DownloadInput{
		{SourceURL: "https://pixeldrain.com/u/old1", Status: StatusSkipped, Error: `unsupported file extension ".2"`, FilePath: filepath.Join(songs, "Old Song v1.2")},
		{SourceURL: "https://pixeldrain.com/u/zip1", Status: StatusSkipped, Error: `unsupported file extension ".2"`, FilePath: filepath.Join(songs, "Old Zip v1.2")},
		{SourceURL: "https://pixeldrain.com/u/page1", Status: StatusDownloaded, FilePath: filepath.Join(songs, "Old Page.mp3")},
		{SourceURL: "https://pixeldrain.com/u/clip1", Status: StatusDownloaded, FilePath: filepath.Join(songs, "Old Clip.flac")},
	} {
		if in.Status == StatusDownloaded {
			if err := os.WriteFile(in.FilePath, page, 0o600); err != nil {
				t.Fatal(err)
			}
			in.TrackID = ingest(in.FilePath)
		}
		if filepath.Ext(in.FilePath) == ".mp3" {
			if in.TrackID == nil {
				t.Fatal("ingest refused a page saved as .mp3, which the old scans relied on")
			}
			pageTrack = *in.TrackID
		}
		in.ResolvedURL = in.SourceURL
		if err := record(in); err != nil {
			t.Fatal(err)
		}
	}
	return pageTrack
}

// checkOldLinksFetchedOnce checks that the links recordPagesFromBeforeSupport
// left were each fetched by the first scan only, and that the page it saved
// is still there: the real file lands beside it.
func checkOldLinksFetchedOnce(t *testing.T, pd *fakePixeldrain, songs string) {
	t.Helper()
	for _, id := range []string{"old1", "zip1", "page1", "clip1"} {
		if pd.reads[id] != 1 {
			t.Errorf("%s fetched %d times over two scans, want once", id, pd.reads[id])
		}
	}
	if b, err := os.ReadFile(filepath.Join(songs, "Old Page.mp3")); err != nil || !strings.HasPrefix(string(b), "<!doctype html>") {
		t.Errorf("the old page file holds %.20q, %v", b, err)
	}
}

// A download of a song the library has goes again. A file that a scan finds
// on disk may be anyone's.
func TestOnlyADuplicateDownloadIsRemoved(t *testing.T) {
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	root := t.TempDir()
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM tracks WHERE starts_with(file_path,$1)`, root) })
	lib := library.NewStore(pool)
	scanner := Scanner{Library: lib, Ingest: &ingest.Service{
		DB: pool, Library: lib, Storage: storage.NewLocal(root), MusicRoot: root,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}}
	song, again, audio := filepath.Join(root, "song.flac"), filepath.Join(root, "again.flac"), "again-"+uuid.NewString()
	writeTestFLAC(t, song, audio)
	first, _ := scanner.ingestPath(ctx, song, true)
	for _, written := range []bool{false, true} {
		writeTestFLAC(t, again, audio)
		if id, inserted := scanner.ingestPath(ctx, again, written); id == nil || first == nil || *id != *first || inserted {
			t.Fatalf("duplicate = %v, %v; want %v", id, inserted, first)
		}
		if _, err := os.Stat(again); os.IsNotExist(err) != written {
			t.Errorf("written by this scan: %v; the duplicate: %v", written, err)
		}
	}
}

// writeTestFLAC writes a minimal FLAC carrying audio, tagged with Vorbis
// comments ("KEY=value"). Files sharing audio dedup into one track.
func writeTestFLAC(t *testing.T, path, audio string, comments ...string) {
	t.Helper()
	block := func(typ byte, last bool, body []byte) []byte {
		h := []byte{typ, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
		if last {
			h[0] |= 0x80
		}
		return append(h, body...)
	}
	le := binary.LittleEndian.AppendUint32
	streaminfo := make([]byte, 34)
	binary.BigEndian.PutUint64(streaminfo[10:18], uint64(44100)<<44|uint64(1)<<41|uint64(15)<<36|88200)
	data := append([]byte("fLaC"), block(0, len(comments) == 0, streaminfo)...)
	if len(comments) > 0 {
		vc := le(nil, 4)
		vc = append(vc, "test"...)
		vc = le(vc, uint32(len(comments)))
		for _, c := range comments {
			vc = le(vc, uint32(len(c)))
			vc = append(vc, c...)
		}
		data = append(data, block(4, true, vc)...)
	}
	data = append(data, audio...)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
