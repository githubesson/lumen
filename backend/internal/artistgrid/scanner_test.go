package artistgrid

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/downloadfile"
	"github.com/githubesson/lumen/internal/httpx"
	"github.com/githubesson/lumen/internal/sourceurl"
)

func TestDownloadOneSkipsUnsupportedExtensionBeforeWriting(t *testing.T) {
	var requested bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = true
		w.Header().Set("Content-Disposition", `attachment; filename="notes.txt"`)
		_, _ = w.Write([]byte("not audio"))
	}))
	defer srv.Close()

	scanner := Scanner{
		Client:            NewClient(),
		FileTimeout:       time.Second,
		downloadURLPolicy: httpx.DownloadPolicy{AllowLoopback: true},
	}
	status, resolved, filePath, _, _, err := scanner.downloadOne(
		context.Background(),
		Pin{},
		t.TempDir(),
		Record{EraName: "era", Category: "category"},
		"fallback",
		srv.URL,
		TrackContext{},
	)
	if status != "" {
		t.Fatalf("expected no download status, got %q", status)
	}
	if resolved != srv.URL {
		t.Fatalf("resolved URL mismatch: %q", resolved)
	}
	if filePath == "" || filepath.Ext(filePath) != ".txt" {
		t.Fatalf("expected skipped txt target path, got %q", filePath)
	}
	var skipErr downloadfile.SkipError
	if !errors.As(err, &skipErr) {
		t.Fatalf("expected downloadfile.SkipError, got %T %v", err, err)
	}
	if skipErr.Error() != `unsupported file extension ".txt"` {
		t.Fatalf("unexpected skip reason: %q", skipErr.Error())
	}
	if !requested {
		t.Fatal("server was not requested")
	}
	if _, statErr := os.Stat(filePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unsupported file should not be written, stat err: %v", statErr)
	}
}

func TestDownloadOneRejectsLoopbackByDefaultBeforeRequest(t *testing.T) {
	var requested bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = true
		_, _ = w.Write([]byte("should not be requested"))
	}))
	defer srv.Close()

	scanner := Scanner{Client: NewClient(), FileTimeout: time.Second}
	status, resolved, filePath, _, _, err := scanner.downloadOne(
		context.Background(),
		Pin{},
		t.TempDir(),
		Record{EraName: "era", Category: "category"},
		"fallback.mp3",
		srv.URL,
		TrackContext{},
	)
	if status != "" || filePath != "" {
		t.Fatalf("expected no status/path, got status=%q path=%q", status, filePath)
	}
	if resolved != srv.URL {
		t.Fatalf("resolved URL mismatch: %q", resolved)
	}
	var skipErr downloadfile.SkipError
	if !errors.As(err, &skipErr) {
		t.Fatalf("expected downloadfile.SkipError, got %T %v", err, err)
	}
	if requested {
		t.Fatal("loopback server was requested")
	}
}

func TestDownloadOneRejectsUnsafeRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer srv.Close()

	scanner := Scanner{
		Client:            NewClient(),
		FileTimeout:       time.Second,
		downloadURLPolicy: httpx.DownloadPolicy{AllowLoopback: true},
	}
	_, _, _, _, _, err := scanner.downloadOne(
		context.Background(),
		Pin{},
		t.TempDir(),
		Record{EraName: "era", Category: "category"},
		"fallback.mp3",
		srv.URL,
		TrackContext{},
	)
	if err == nil {
		t.Fatal("expected redirect to link-local address to fail")
	}
	if !strings.Contains(err.Error(), "download URL host is not allowed") {
		t.Fatalf("expected redirect validation error, got: %v", err)
	}
}

func TestDownloadOneRedactsNon2xxResponseBody(t *testing.T) {
	const secretBody = "SECRET_TOKEN_FROM_HOST"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, secretBody, http.StatusTeapot)
	}))
	defer srv.Close()

	scanner := Scanner{
		Client:            NewClient(),
		FileTimeout:       time.Second,
		downloadURLPolicy: httpx.DownloadPolicy{AllowLoopback: true},
	}
	_, _, _, _, _, err := scanner.downloadOne(
		context.Background(),
		Pin{},
		t.TempDir(),
		Record{EraName: "era", Category: "category"},
		"fallback.mp3",
		srv.URL,
		TrackContext{},
	)
	if err == nil {
		t.Fatal("expected non-2xx download to fail")
	}
	if strings.Contains(err.Error(), secretBody) {
		t.Fatalf("non-2xx body leaked into error: %v", err)
	}
	if !strings.Contains(err.Error(), "download 418 I'm a teapot") {
		t.Fatalf("expected status-only download error, got: %v", err)
	}
}

func TestDownloadOneFetchesPixeldrainThroughAMirror(t *testing.T) {
	scanner := Scanner{Client: NewClient(), FileTimeout: time.Second, downloadHTTP: pixeldrainMirrorClient(t)}
	status, resolved, filePath, _, _, err := scanner.downloadOne(
		context.Background(),
		Pin{},
		t.TempDir(),
		Record{EraName: "era", Category: "category"},
		"fallback",
		"https://pixeldrain.com/u/AXCPM2gM",
		TrackContext{},
	)
	checkPixeldrainDownload(t, status, resolved, filePath, err)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// pixeldrainMirrorClient serves song.mp3 from any speed-bypass mirror and
// fails the test on a request anywhere else.
func pixeldrainMirrorClient(t *testing.T) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Host, ".pixeldrain.eu.cc") || r.URL.Path != "/api/file/AXCPM2gM" {
			t.Fatalf("download went to %s, not a mirror", r.URL)
		}
		h := http.Header{"Content-Disposition": {`inline; filename="song.mp3"`}}
		return &http.Response{StatusCode: 200, Status: "200 OK", Header: h, Body: io.NopCloser(strings.NewReader("audio")), Request: r}, nil
	})}
}

func checkPixeldrainDownload(t *testing.T, status, resolved, filePath string, err error) {
	t.Helper()
	if err != nil || status != StatusDownloaded {
		t.Fatalf("status %q, error %v", status, err)
	}
	if !strings.HasSuffix(resolved, ".pixeldrain.eu.cc/api/file/AXCPM2gM") {
		t.Fatalf("resolved URL %q is not a mirror", resolved)
	}
	if data, readErr := os.ReadFile(filePath); readErr != nil || string(data) != "audio" || filepath.Base(filePath) != "song.mp3" {
		t.Fatalf("file %q: %q, %v", filePath, data, readErr)
	}
}

func TestExpandRecordURLsMarksFilesOfALinkThatStoodForSeveral(t *testing.T) {
	lists := map[string]string{
		"/api/list/album": `{"files":[{"id":"a1","name":"one.mp3"},{"id":"c3","name":"cover.jpg"},{"id":"b2","name":"two.flac"}]}`,
		"/api/list/solo":  `{"files":[{"id":"s1","name":"only.mp3"},{"id":"s2","name":"notes.txt"}]}`,
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, ok := lists[r.URL.Path]
		if r.URL.Host != "pixeldrain.com" || !ok {
			return &http.Response{StatusCode: 404, Status: "404 Not Found", Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Status: "200 OK", Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	scanner := Scanner{Client: NewClient(), downloadHTTP: client}
	got := scanner.expandRecordURLs(context.Background(), []string{
		"https://pixeldrain.com/l/album",
		"https://pixeldrain.com/l/album#item=2",
		"https://pixeldrain.com/l/solo",
		"https://pixeldrain.com/l/missing",
		"https://files.test/song.mp3",
	})
	want := []sourceurl.Link{
		{URL: "https://pixeldrain.com/u/a1", OneOfMany: true},
		{URL: "https://pixeldrain.com/u/b2", OneOfMany: true},
		{URL: "https://pixeldrain.com/u/b2"},
		{URL: "https://pixeldrain.com/u/s1"},
		{URL: "https://pixeldrain.com/l/missing"},
		{URL: "https://files.test/song.mp3"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("links = %+v\nwant %+v", got, want)
	}
}
