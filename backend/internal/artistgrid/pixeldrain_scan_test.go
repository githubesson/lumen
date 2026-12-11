package artistgrid

import (
	"context"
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
// files from the speed-bypass mirrors, counting list reads.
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
// however many rows link it.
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
	artist, era := "PD Artist "+sfx, "PD Era "+sfx
	t.Cleanup(func() {
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path,$1)`, root)
		pool.Exec(bg, `DELETE FROM albums a WHERE title = $1 AND NOT EXISTS(SELECT 1 FROM tracks t WHERE t.album_id=a.id)`, era)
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
	pd := &fakePixeldrain{t: t, files: files, reads: map[string]int{}, lists: map[string]string{
		"album": `{"files":[{"id":"a1","name":"one.flac"},{"id":"c3","name":"cover.jpg"},{"id":"b2","name":"two.flac"}]}`,
		"era":   `{"files":[{"id":"x1","name":"solo.flac"},{"id":"x2","name":"art.jpg"}]}`,
		"pics":  `{"files":[{"id":"p1","name":"front.jpg"}]}`,
	}}
	tracker := fmt.Sprintf(`{"name":%q,"tabs":["Unreleased"],"current_tab":"Unreleased","eras":{"e1":{"name":%q,"data":{"Songs":[
		{"name":"Album Row","urls":["https://pixeldrain.com/l/album"]},
		{"name":"Solo Row","urls":["https://pixeldrain.com/l/era#item=0"]},
		{"name":"Art Row","urls":["https://pixeldrain.com/l/era#item=1"]},
		{"name":"Pics Row","urls":["https://pixeldrain.com/l/pics"]}]}}}}`, artist+" Tracker", era)
	trackerHTTP := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tracker)), Request: r}, nil
	})}

	pin, err := store.AddPin(ctx, AddPinInput{TrackerID: "pd-" + sfx, RootPath: root, PrimaryArtist: artist})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DeletePin(context.Background(), pin.ID) })
	scanner := Scanner{
		Store:        store,
		Client:       &Client{HTTP: trackerHTTP, TrackerAPI: "https://tracker.test/get/"},
		Ingest:       &ingest.Service{DB: pool, Library: lib, Storage: storage.NewLocal(root), MusicRoot: root, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		Library:      lib,
		FileTimeout:  10 * time.Second,
		downloadHTTP: &http.Client{Transport: pd},
	}

	summary, err := scanner.ScanPin(ctx, pin)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Downloaded != 3 || summary.Skipped != 2 || summary.Failed != 0 {
		t.Fatalf("first scan: %+v", summary)
	}
	rows, err := pool.Query(ctx, `SELECT t.file_path, t.title, a.title FROM tracks t JOIN albums a ON a.id = t.album_id WHERE starts_with(t.file_path,$1)`, root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for rows.Next() {
		var file, title, album string
		if err := rows.Scan(&file, &title, &album); err != nil {
			t.Fatal(err)
		}
		got[filepath.Base(file)] = title + " / " + album
	}
	rows.Close()
	want := map[string]string{
		"one.flac":  "Song One / " + era,
		"two.flac":  "Song Two / " + era,
		"solo.flac": "Solo Row / " + era,
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tracks = %v, want %v", got, want)
	}
	history, err := store.downloadsBySource(ctx, pin.ID)
	if err != nil {
		t.Fatal(err)
	}
	for link, reason := range map[string]string{
		"https://pixeldrain.com/l/era#item=1": `unsupported file extension ".jpg"`,
		"https://pixeldrain.com/l/pics":       sourceurl.NoAudioFiles,
	} {
		if d := history[link]; d.Status != StatusSkipped || d.Error != reason {
			t.Errorf("%s recorded %q %q, want a skip for %q", link, d.Status, d.Error, reason)
		}
	}
	if pd.reads["era"] != 1 || pd.reads["album"] != 1 {
		t.Fatalf("list reads in one scan = %v", pd.reads)
	}

	// The next scan finds the files in place; the jpg item stays skipped
	// without a download, and the list without audio is checked again.
	summary, err = scanner.ScanPin(ctx, pin)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Existing != 3 || summary.Skipped != 2 || summary.Downloaded != 0 || summary.Failed != 0 {
		t.Fatalf("second scan: %+v", summary)
	}
}
