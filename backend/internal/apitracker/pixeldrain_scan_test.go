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
		name := map[string]string{"a1": "one.flac", "b2": "two.flac", "x1": "solo.flac"}[id]
		files[id] = filepath.Join(served, name)
		writeTestFLAC(t, files[id], "pd-"+id+"-"+sfx, tags...)
	}
	files["old1"], files["page1"], files["zip1"] = filepath.Join(served, "old.flac"), filepath.Join(served, "page.flac"), filepath.Join(served, "pack.zip")
	writeTestFLAC(t, files["old1"], "pd-old1-"+sfx, "TITLE=Old Tag")
	writeTestFLAC(t, files["page1"], "pd-page1-"+sfx, "TITLE=Page Tag")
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
		{"id":7,"tracker_id":7,"name":"Old Page.mp3","era":%[1]q,"type":"Unreleased","links":["https://pixeldrain.com/u/page1"]}],"total":7}`, era, albumRow)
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
	recordPagesFromBeforeSupport(t, root, func(in DownloadInput) error {
		in.PinID = pin.ID
		return store.RecordDownload(ctx, in)
	})
	scanner := Scanner{
		Store:        store,
		Client:       &Client{HTTP: trackerHTTP},
		Ingest:       &ingest.Service{DB: pool, Library: lib, Storage: storage.NewLocal(root), MusicRoot: root, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		Library:      lib,
		FileTimeout:  10 * time.Second,
		downloadHTTP: &http.Client{Transport: pd},
	}

	summary, err := scanner.ScanPin(ctx, pin)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Downloaded != 5 || summary.Skipped != 3 || summary.Failed != 0 {
		t.Fatalf("first scan: %+v", summary)
	}
	checkTracks := func(era string) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT t.file_path, t.title, a.title FROM tracks t JOIN albums a ON a.id = t.album_id WHERE starts_with(t.file_path,$1)`, root)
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
			"one.flac":  "Song One / " + era,
			"two.flac":  "Song Two / " + era,
			"solo.flac": "Solo Row / " + era,
			"old.flac":  "Old Song v1.2 / " + era,
			"page.flac": "Old Page.mp3 / " + era,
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
	if d := history["https://pixeldrain.com/u/page1"]; d.Status != StatusDownloaded || filepath.Base(d.FilePath) != "page.flac" {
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
	if summary.Existing != 5 || summary.Skipped != 3 || summary.Downloaded != 0 || summary.Failed != 0 {
		t.Fatalf("second scan: %+v", summary)
	}
	checkTracks(era2)
	checkOldLinksFetchedOnce(t, pd)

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
	if summary, err = scanner.ScanPin(ctx, pin); err != nil || summary.Existing != 5 || summary.Failed != 0 {
		t.Fatalf("third scan: %+v, %v", summary, err)
	}
	var album string
	if err := pool.QueryRow(ctx, `SELECT a.title FROM tracks t JOIN albums a ON a.id = t.album_id WHERE t.id = $1`, oneID).Scan(&album); err != nil || album != mine {
		t.Fatalf("one.flac album = %q, %v, want %q", album, err, mine)
	}
}

// recordPagesFromBeforeSupport records, through record, what scans before
// pixeldrain support left for three file links: the page fetched in place of
// the file and named after the row, so "Old Song v1.2" and "Old Zip v1.2"
// were skipped for the "extension" ".2" and "Old Page.mp3" was saved as a
// file that never became a track.
func recordPagesFromBeforeSupport(t *testing.T, root string, record func(DownloadInput) error) {
	t.Helper()
	stale := filepath.Join(root, "stale")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	page := filepath.Join(stale, "Old Page.mp3")
	if err := os.WriteFile(page, []byte("<!doctype html><title>pixeldrain</title>"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, in := range []DownloadInput{
		{SourceURL: "https://pixeldrain.com/u/old1", Status: StatusSkipped, Error: `unsupported file extension ".2"`},
		{SourceURL: "https://pixeldrain.com/u/zip1", Status: StatusSkipped, Error: `unsupported file extension ".2"`},
		{SourceURL: "https://pixeldrain.com/u/page1", Status: StatusDownloaded, FilePath: page},
	} {
		in.ResolvedURL = in.SourceURL
		if err := record(in); err != nil {
			t.Fatal(err)
		}
	}
}

// checkOldLinksFetchedOnce checks that the links recordPagesFromBeforeSupport
// left were each fetched by the first scan only.
func checkOldLinksFetchedOnce(t *testing.T, pd *fakePixeldrain) {
	t.Helper()
	for _, id := range []string{"old1", "zip1", "page1"} {
		if pd.reads[id] != 1 {
			t.Errorf("%s fetched %d times over two scans, want once", id, pd.reads[id])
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
