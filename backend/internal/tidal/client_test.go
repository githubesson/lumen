package tidal

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/httpx"
)

func TestRewriteHLSPlaylist(t *testing.T) {
	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXT-X-KEY:METHOD=AES-128,URI="keys/1.key"`,
		"#EXTINF:4.0,",
		"segment-1.mp4",
		"#EXT-X-STREAM-INF:BANDWIDTH=1000",
		"https://im-fa.manifest.tidal.com/nested/playlist.m3u8?token=abc",
		"",
	}, "\n")

	got := rewriteHLSPlaylist(playlist, "https://im-fa.manifest.tidal.com/root/master.m3u8?token=abc", func(raw string) string {
		return "/proxy?u=" + raw
	})

	for _, want := range []string{
		`URI="/proxy?u=https://im-fa.manifest.tidal.com/root/keys/1.key"`,
		"/proxy?u=https://im-fa.manifest.tidal.com/root/segment-1.mp4",
		"/proxy?u=https://im-fa.manifest.tidal.com/nested/playlist.m3u8?token=abc",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("rewritten playlist missing %q:\n%s", want, got)
		}
	}
}

func TestHifiQualityAttempts(t *testing.T) {
	tests := []struct {
		quality string
		want    []string
	}{
		{quality: "LOSSLESS", want: []string{"LOSSLESS", "HIGH", "LOW"}},
		{quality: "MAX", want: []string{"HI_RES_LOSSLESS", "LOSSLESS", "HIGH", "LOW"}},
		{quality: "HIGH", want: []string{"HIGH", "LOW"}},
		{quality: "LOW", want: []string{"LOW"}},
	}
	for _, tt := range tests {
		t.Run(tt.quality, func(t *testing.T) {
			got := hifiQualityAttempts(tt.quality)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("hifiQualityAttempts(%q) = %v, want %v", tt.quality, got, tt.want)
			}
		})
	}
}

func TestHifiManifestFormats(t *testing.T) {
	tests := []struct {
		quality string
		want    []string
	}{
		{quality: "LOSSLESS", want: []string{"FLAC", "AACLC", "HEAACV1"}},
		{quality: "MAX", want: []string{"FLAC_HIRES", "FLAC", "AACLC", "HEAACV1"}},
		{quality: "HIGH", want: []string{"AACLC", "HEAACV1"}},
		{quality: "LOW", want: []string{"HEAACV1"}},
	}
	for _, tt := range tests {
		t.Run(tt.quality, func(t *testing.T) {
			got := hifiManifestFormats(tt.quality)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("hifiManifestFormats(%q) = %v, want %v", tt.quality, got, tt.want)
			}
		})
	}
}

func TestHifiTrackManifestReturnsHLSURI(t *testing.T) {
	wantURL := "https://im-fa.manifest.tidal.com/1/manifests/test.m3u8?token=abc"
	var gotManifestType string
	var gotFormats []string
	trackCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackManifests/":
			if r.URL.Query().Get("id") != "123" {
				t.Errorf("id = %q, want 123", r.URL.Query().Get("id"))
				http.Error(w, "unexpected track id", http.StatusBadRequest)
				return
			}
			gotManifestType = r.URL.Query().Get("manifestType")
			gotFormats = r.URL.Query()["formats"]
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"2.10","data":{"data":{"attributes":{"trackPresentation":"FULL","uri":"` + wantURL + `","formats":["FLAC"]}}}}`))
		case "/track/":
			trackCalled = true
			http.Error(w, "should not fallback", http.StatusInternalServerError)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	got, _, err := c.streamURL(context.Background(), "123")
	if err != nil {
		t.Fatalf("streamURL returned error: %v", err)
	}
	if got != wantURL {
		t.Fatalf("streamURL = %q, want %q", got, wantURL)
	}
	if gotManifestType != "HLS" {
		t.Fatalf("manifestType = %q, want HLS", gotManifestType)
	}
	if strings.Join(gotFormats, ",") != "FLAC,AACLC,HEAACV1" {
		t.Fatalf("formats = %v", gotFormats)
	}
	if trackCalled {
		t.Fatal("/track/ fallback was called")
	}
}

func TestStreamURLCollapsesConcurrentCacheMisses(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"data":{"attributes":{"trackPresentation":"FULL","uri":"https://audio.tidal.com/test.m3u8","formats":["FLAC"]}}}}`))
	}))
	defer srv.Close()

	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, _, err := c.streamURL(context.Background(), "123")
			if err == nil && got != "https://audio.tidal.com/test.m3u8" {
				err = fmt.Errorf("streamURL = %q", got)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("resolver calls = %d, want 1", got)
	}
}

func TestStreamCacheIsBoundedAndDropsExpiredEntries(t *testing.T) {
	c := NewClient(Config{})
	now := time.Now()
	for i := 0; i < streamCacheMaxEntries+25; i++ {
		c.storeCachedStream(fmt.Sprintf("key-%d", i), cachedStream{URL: fmt.Sprintf("url-%d", i)}, streamCacheTTL, now)
	}
	if got := len(c.streamCache); got != streamCacheMaxEntries {
		t.Fatalf("cache size = %d, want %d", got, streamCacheMaxEntries)
	}
	c.streamCache["expired"] = cachedStream{URL: "old", ExpiresAt: now.Add(-time.Second)}
	if _, ok := c.cachedStreamURL("expired", now); ok {
		t.Fatal("expired cache entry was returned")
	}
	if _, ok := c.streamCache["expired"]; ok {
		t.Fatal("expired cache entry was not deleted")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHifiResolverExtractsStreamURL(t *testing.T) {
	wantURL := "https://lgf.audio.tidal.com/mediatracks/test/0.flac?token=abc"
	manifest := base64.StdEncoding.EncodeToString([]byte(`{"urls":["` + wantURL + `"]}`))
	var gotQuality string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/trackManifests/" {
			http.Error(w, "hls unavailable", http.StatusBadGateway)
			return
		}
		if r.URL.Path != "/track/" {
			t.Errorf("path = %q, want /track/", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("id") != "123" {
			t.Errorf("id = %q, want 123", r.URL.Query().Get("id"))
			http.Error(w, "unexpected track id", http.StatusBadRequest)
			return
		}
		gotQuality = r.URL.Query().Get("quality")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"2.10","data":{"assetPresentation":"FULL","audioQuality":"LOSSLESS","manifestMimeType":"application/vnd.tidal.bts","manifest":"` + manifest + `"}}`))
	}))
	defer srv.Close()

	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	got, _, err := c.streamURL(context.Background(), "123")
	if err != nil {
		t.Fatalf("streamURL returned error: %v", err)
	}
	if got != wantURL {
		t.Fatalf("streamURL = %q, want %q", got, wantURL)
	}
	if gotQuality != "LOSSLESS" {
		t.Fatalf("quality = %q, want LOSSLESS", gotQuality)
	}
	// The tier TIDAL served is kept with the stream for the track info view.
	if served := c.streamedQuality("123"); served != "LOSSLESS" {
		t.Fatalf("streamed quality = %q, want LOSSLESS", served)
	}
	// Playback info can point straight to a file. GET streams its bytes,
	// and HEAD closes it without reading any of them.
	const audio = "fLaC\x00\xff\nraw audio"
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		input := strings.NewReader(audio)
		upstream := &segmentTestBody{read: input.Read}
		c.stream = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != wantURL || r.Header.Get("Range") != "" || r.Header.Get("If-Range") != "" {
				return nil, fmt.Errorf("unexpected media request: %s %v", r.URL, r.Header)
			}
			return &http.Response{
				StatusCode: http.StatusOK, Body: upstream, ContentLength: int64(len(audio)),
				Header: http.Header{"Content-Type": {"audio/flac"}, "Accept-Ranges": {"bytes"}},
			}, nil
		})}
		req := httptest.NewRequest(method, "/", nil)
		req.Header.Set("Range", "bytes=0-1")
		req.Header.Set("If-Range", "etag")
		resp, err := c.FileResponse(context.Background(), "123", req)
		if err != nil {
			t.Fatal(err)
		}
		if input.Len() != len(audio) || upstream.closed != (method == http.MethodHead) {
			t.Errorf("%s: %d bytes left unread, closed %v", method, input.Len(), upstream.closed)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !upstream.closed {
			t.Error("media response left open")
		}
		if resp.Header.Get("Content-Type") != "audio/flac" || resp.Header.Get("Accept-Ranges") != "none" || resp.ContentLength != int64(len(audio)) {
			t.Errorf("%s: unexpected file headers %v, length %d", method, resp.Header, resp.ContentLength)
		}
		want := audio
		if method == http.MethodHead {
			want = ""
		}
		if err != nil || string(body) != want {
			t.Errorf("%s: body %q, %v, want %q", method, body, err, want)
		}
	}
}

func TestHifiSearchTracks(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/" {
			t.Errorf("path = %q, want /search/", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.Query().Get("s")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"2.10","data":{"items":[{"id":487833029,"title":"Nakamura","duration":185,"trackNumber":1,"volumeNumber":1,"artist":{"name":"Lil Uzi Vert"},"artists":[{"name":"Lil Uzi Vert"}],"album":{"id":123,"title":"Eternal Atake 2","cover":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}}]}}`))
	}))
	defer srv.Close()

	c := NewClient(Config{HifiAPIURL: srv.URL})
	tracks, err := c.SearchTracks(context.Background(), "Nakamura", 25, 0)
	if err != nil {
		t.Fatalf("SearchTracks returned error: %v", err)
	}
	if gotQuery != "Nakamura" {
		t.Fatalf("query = %q, want Nakamura", gotQuery)
	}
	if len(tracks) != 1 {
		t.Fatalf("len(tracks) = %d, want 1", len(tracks))
	}
	if tracks[0].ID != "487833029" || tracks[0].Title != "Nakamura" || tracks[0].Artists[0] != "Lil Uzi Vert" {
		t.Fatalf("unexpected track: %+v", tracks[0])
	}
}

func TestHifiAlbum(t *testing.T) {
	var gotID, gotLimit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/album/" {
			t.Errorf("path = %q, want /album/", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		gotID = r.URL.Query().Get("id")
		gotLimit = r.URL.Query().Get("limit")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"2.10","data":{"id":58990510,"title":"OK Computer","duration":3216,"numberOfTracks":12,"releaseDate":"1997-07-01","copyright":" ℗ 1997 Parlophone Records Ltd ","cover":"e77e4cc0-6cd0-4522-807d-88aeac488065","artist":{"name":"Radiohead"},"items":[{"type":"track","item":{"id":58990511,"title":"Airbag","duration":287,"trackNumber":1,"volumeNumber":1,"artist":{"name":"Radiohead"},"artists":[{"name":"Radiohead"}],"album":{"id":58990510,"title":"OK Computer","cover":"e77e4cc0-6cd0-4522-807d-88aeac488065"}}}]}}`))
	}))
	defer srv.Close()

	c := NewClient(Config{HifiAPIURL: srv.URL})
	album, err := c.Album(context.Background(), "58990510", 100, 0)
	if err != nil {
		t.Fatalf("Album returned error: %v", err)
	}
	if gotID != "58990510" || gotLimit != "100" {
		t.Fatalf("query id=%q limit=%q, want id=58990510 limit=100", gotID, gotLimit)
	}
	if album.ID != "58990510" || album.Title != "OK Computer" || album.Artist != "Radiohead" {
		t.Fatalf("unexpected album: %+v", album)
	}
	if album.ReleaseYear != 1997 || album.ReleaseDate != "1997-07-01" || album.Copyright != "℗ 1997 Parlophone Records Ltd" {
		t.Fatalf("release facts = %d %q %q", album.ReleaseYear, album.ReleaseDate, album.Copyright)
	}
	if len(album.Tracks) != 1 || album.Tracks[0].ID != "58990511" || album.Tracks[0].AlbumID != "58990510" {
		t.Fatalf("unexpected album tracks: %+v", album.Tracks)
	}
}

func TestHifiStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Errorf("path = %q, want /", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"2.10","Repo":"https://github.com/binimum/hifi-api"}`))
	}))
	defer srv.Close()

	c := NewClient(Config{HifiAPIURL: srv.URL, CountryCode: "PL", Quality: "LOSSLESS"})
	status := c.Status(context.Background())
	if !status.Connected {
		t.Fatal("status.Connected = false, want true")
	}
	if status.Version != "2.10" || status.CountryCode != "PL" || status.Quality != "LOSSLESS" {
		t.Fatalf("unexpected status: %+v", status)
	}
}

type hifiMediaFile struct {
	contentType string
	body        []byte
}

// hifiMediaServer serves a hifi-api manifest, its playlist and the files
// referenced by that playlist. An omitted formats list stays absent.
func hifiMediaServer(t *testing.T, playlist string, files map[string]hifiMediaFile, formats ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackManifests/":
			attrs := map[string]any{"trackPresentation": "FULL", "uri": "http://" + r.Host + "/media/playlist.m3u8"}
			if len(formats) > 0 {
				attrs["formats"] = formats
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "2.10",
				"data":    map[string]any{"data": map[string]any{"attributes": attrs}},
			})
		case "/media/playlist.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, playlist)
		case "/track/":
			http.Error(w, "should not fallback", http.StatusInternalServerError)
		default:
			file, ok := files[r.URL.Path]
			if !ok {
				t.Errorf("unexpected path: %s", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", file.contentType)
			_, _ = w.Write(file.body)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func readMediaBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read media after %d bytes: %v", len(body), err)
	}
	return body
}

var aesKeyFixture = []byte("0123456789abcdef") // 16 bytes

// allowLoopbackMedia swaps the package-level media policy + host allowlist so
// the client can fetch playlists/segments/keys from httptest's loopback
// origin. It returns an HTTP client whose dialer permits loopback (to assign
// onto Client.stream) and a restore func.
func allowLoopbackMedia() (*http.Client, func()) {
	prevPolicy := mediaDownloadPolicy
	prevHost := mediaHostAllowed
	mediaDownloadPolicy = httpx.DownloadPolicy{AllowLoopback: true}
	mediaHostAllowed = func(string) bool { return true }
	client := httpx.NewDownloadClient(httpx.DownloadPolicy{AllowLoopback: true}, net.DefaultResolver)
	return client, func() {
		mediaDownloadPolicy = prevPolicy
		mediaHostAllowed = prevHost
	}
}

func TestFileResponseConcatenatesSegments(t *testing.T) {
	streamClient, restore := allowLoopbackMedia()
	defer restore()

	playlist := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:3",
		"#EXT-X-TARGETDURATION:10",
		"#EXTINF:10.0,",
		"seg1.aac",
		"#EXTINF:10.0,",
		"seg2.aac",
		"#EXT-X-ENDLIST",
		"",
	}, "\n")
	srv := hifiMediaServer(t, playlist, map[string]hifiMediaFile{
		"/media/seg1.aac": {"audio/mp4", []byte("seg1.aac")},
		"/media/seg2.aac": {"audio/mp4", []byte("seg2.aac")},
	}, "FLAC")

	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	c.stream = streamClient
	resp, err := c.FileResponse(context.Background(), "123", nil)
	if err != nil {
		t.Fatalf("FileResponse returned error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mp4" {
		t.Fatalf("Content-Type = %q, want audio/mp4", ct)
	}
	if ar := resp.Header.Get("Accept-Ranges"); ar != "none" {
		t.Fatalf("Accept-Ranges = %q, want none", ar)
	}
	body := readMediaBody(t, resp)
	want := "seg1.aacseg2.aac"
	if string(body) != want {
		t.Fatalf("body = %q, want %q", string(body), want)
	}
}

func TestFileResponseMasterPlaylistPicksHighestBandwidth(t *testing.T) {
	streamClient, restore := allowLoopbackMedia()
	defer restore()

	master := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-STREAM-INF:BANDWIDTH=1000",
		"low.m3u8",
		"#EXT-X-STREAM-INF:BANDWIDTH=5000",
		"high.m3u8",
		"",
	}, "\n")
	lowMedia := strings.Join([]string{"#EXTM3U", "#EXTINF:1.0,", "lowseg.aac", "#EXT-X-ENDLIST", ""}, "\n")
	highMedia := strings.Join([]string{"#EXTM3U", "#EXTINF:1.0,", "highseg.aac", "#EXT-X-ENDLIST", ""}, "\n")

	srv := hifiMediaServer(t, master, map[string]hifiMediaFile{
		"/media/low.m3u8":    {"application/vnd.apple.mpegurl", []byte(lowMedia)},
		"/media/high.m3u8":   {"application/vnd.apple.mpegurl", []byte(highMedia)},
		"/media/lowseg.aac":  {"audio/mp4", []byte("lowseg.aac")},
		"/media/highseg.aac": {"audio/mp4", []byte("highseg.aac")},
	})

	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	c.stream = streamClient
	resp, err := c.FileResponse(context.Background(), "123", nil)
	if err != nil {
		t.Fatalf("FileResponse returned error: %v", err)
	}
	defer resp.Body.Close()
	body := readMediaBody(t, resp)
	if string(body) != "highseg.aac" {
		t.Fatalf("body = %q, want highseg.aac (highest bandwidth)", string(body))
	}
}

func TestFileResponseAES128Decrypts(t *testing.T) {
	streamClient, restore := allowLoopbackMedia()
	defer restore()

	key := aesKeyFixture
	iv, _ := hex.DecodeString("00000000000000000000000000000001")
	plain1 := []byte("the quick brown fox jumps over the lazy dog") // 43 bytes
	plain2 := []byte("final segment!")                              // 14 bytes

	enc1 := encryptAES128CBC(plain1, key, iv)
	enc2 := encryptAES128CBC(plain2, key, iv)

	playlist := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:3",
		`#EXT-X-KEY:METHOD=AES-128,URI="keys/1.key",IV=0x` + hex.EncodeToString(iv),
		"#EXTINF:10.0,",
		"seg1.aac",
		"#EXTINF:10.0,",
		"seg2.aac",
		"#EXT-X-ENDLIST",
		"",
	}, "\n")

	srv := hifiMediaServer(t, playlist, map[string]hifiMediaFile{
		"/media/seg1.aac":   {"audio/mp4", enc1},
		"/media/seg2.aac":   {"audio/mp4", enc2},
		"/media/keys/1.key": {"application/octet-stream", key},
	})

	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	c.stream = streamClient
	resp, err := c.FileResponse(context.Background(), "123", nil)
	if err != nil {
		t.Fatalf("FileResponse returned error: %v", err)
	}
	defer resp.Body.Close()
	body := readMediaBody(t, resp)
	want := append(append([]byte{}, plain1...), plain2...)
	if !bytes.Equal(body, want) {
		t.Fatalf("decrypted body = %q, want %q", string(body), string(want))
	}
}

func TestFileResponsePreviewRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trackManifests/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"2.10","data":{"data":{"attributes":{"trackPresentation":"PREVIEW","previewReason":"no subscription"}}}}`))
		case "/track/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"2.10","data":{"assetPresentation":"PREVIEW","manifest":""}}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	_, err := c.FileResponse(context.Background(), "123", nil)
	if !errors.Is(err, ErrPreviewManifest) {
		t.Fatalf("err = %v, want ErrPreviewManifest", err)
	}
}

func encryptAES128CBC(plain, key, iv []byte) []byte {
	block, _ := aes.NewCipher(key)
	pad := 16 - len(plain)%16
	padded := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

// TestFileResponseFMP4InitSegment verifies the #EXT-X-MAP init section is
// fetched and prepended so the concatenated file has valid ftyp/moov boxes.
// Without this, downloaded .m4a files are orphaned moof/mdat fragments and
// are unplayable.
func TestFileResponseFMP4InitSegment(t *testing.T) {
	streamClient, restore := allowLoopbackMedia()
	defer restore()

	initBytes := []byte{0x00, 0x00, 0x00, 0x20, 'f', 't', 'y', 'p'} // ftyp box header
	seg1 := []byte("moofmdat-segment-1-payload")
	seg2 := []byte("moofmdat-segment-2-payload")

	playlist := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:6",
		"#EXT-X-TARGETDURATION:10",
		`#EXT-X-MAP:URI="init.mp4"`,
		"#EXTINF:10.0,",
		"seg1.m4s",
		"#EXTINF:10.0,",
		"seg2.m4s",
		"#EXT-X-ENDLIST",
		"",
	}, "\n")

	srv := hifiMediaServer(t, playlist, map[string]hifiMediaFile{
		"/media/init.mp4": {"audio/mp4", initBytes},
		"/media/seg1.m4s": {"audio/mp4", seg1},
		"/media/seg2.m4s": {"audio/mp4", seg2},
	})

	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	c.stream = streamClient
	resp, err := c.FileResponse(context.Background(), "123", nil)
	if err != nil {
		t.Fatalf("FileResponse returned error: %v", err)
	}
	defer resp.Body.Close()
	body := readMediaBody(t, resp)

	want := append(append(append([]byte{}, initBytes...), seg1...), seg2...)
	if !bytes.Equal(body, want) {
		t.Fatalf("body = %q, want init+seg1+seg2 = %q", string(body), string(want))
	}
}

func TestFullAlbumPagesByRawItems(t *testing.T) {
	// The proxy serves two items per page whatever the limit, and the first
	// page holds a video, which Album filters out.
	items := []string{
		`{"type":"track","item":{"id":1,"title":"One","trackNumber":1}}`,
		`{"type":"video","item":{"id":90,"title":"Clip"}}`,
		`{"type":"track","item":{"id":2,"title":"Two","trackNumber":2}}`,
		`{"type":"track","item":{"id":3,"title":"Three","trackNumber":3}}`,
	}
	for id, want := range map[string][]int{
		"7": {0, 2},
		"8": {0, 2, 4}, // no total, so fetch a final empty page
	} {
		var offsets []int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
			if err != nil || offset < 0 {
				t.Errorf("invalid offset %q", r.URL.Query().Get("offset"))
				http.Error(w, "invalid offset", http.StatusBadRequest)
				return
			}
			offsets = append(offsets, offset)
			page := []string{}
			for i := offset; i < len(items) && i < offset+2; i++ {
				page = append(page, items[i])
			}
			w.Header().Set("Content-Type", "application/json")
			total := `"numberOfTracks":3,`
			if r.URL.Query().Get("id") == "8" {
				total = ""
			}
			_, _ = fmt.Fprintf(w, `{"data":{"id":%s,"title":"Record",%s"items":[%s]}}`, r.URL.Query().Get("id"), total, strings.Join(page, ","))
		}))
		album, err := NewClient(Config{HifiAPIURL: srv.URL}).FullAlbum(context.Background(), id)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(offsets, want) {
			t.Errorf("album %s requested offsets %v, want %v", id, offsets, want)
		}
		var ids []string
		for _, tr := range album.Tracks {
			ids = append(ids, tr.ID)
		}
		if strings.Join(ids, ",") != "1,2,3" || album.TrackCount != 3 {
			t.Errorf("album %s: tracks = %v, count = %d, want 1,2,3 and 3", id, ids, album.TrackCount)
		}
	}
}

func TestFullAlbumUnknownTotalNeedsAnEnd(t *testing.T) {
	for _, tc := range []struct {
		name   string
		size   int
		repeat bool
	}{
		{"repeated page", 100, true},
		{"track cap", 100, false},
		{"page cap", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
				if tc.repeat {
					offset = 0
				}
				items := make([]string, tc.size)
				for i := range items {
					items[i] = fmt.Sprintf(`{"item":{"id":%d,"title":"T"}}`, offset+i+1)
				}
				fmt.Fprintf(w, `{"data":{"id":7,"items":[%s]}}`, strings.Join(items, ","))
			}))
			defer srv.Close()
			_, err := NewClient(Config{HifiAPIURL: srv.URL}).FullAlbum(context.Background(), "7")
			if !errors.Is(err, ErrIncompleteAlbum) {
				t.Fatalf("err = %v, want ErrIncompleteAlbum", err)
			}
		})
	}
}

func TestFullAlbumStopsWhenAProxyRepeatsItself(t *testing.T) {
	requests := 0
	// Ignores offset: always the same full page of 100, claiming 150 tracks.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		items := make([]string, 100)
		for i := range items {
			items[i] = `{"type":"track","item":{"id":` + strconv.Itoa(i+1) + `,"title":"T"}}`
		}
		_, _ = w.Write([]byte(`{"data":{"id":7,"title":"Loop","numberOfTracks":150,"items":[` + strings.Join(items, ",") + `]}}`))
	}))
	defer srv.Close()

	_, err := NewClient(Config{HifiAPIURL: srv.URL}).FullAlbum(context.Background(), "7")
	// 100 of 150 tracks is not the release: it must not be stored as one.
	if !errors.Is(err, ErrIncompleteAlbum) || requests > 2 {
		t.Fatalf("err = %v after %d requests, want ErrIncompleteAlbum", err, requests)
	}
}

func TestFullAlbumTrackCapIsIncomplete(t *testing.T) {
	// 1500 distinct tracks, 100 per page: more than FullAlbum will hold.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		items := []string{}
		for i := offset; i < 1500 && i < offset+100; i++ {
			items = append(items, `{"type":"track","item":{"id":`+strconv.Itoa(i+1)+`,"title":"T"}}`)
		}
		_, _ = w.Write([]byte(`{"data":{"id":7,"title":"Huge","numberOfTracks":1500,"items":[` + strings.Join(items, ",") + `]}}`))
	}))
	defer srv.Close()

	if _, err := NewClient(Config{HifiAPIURL: srv.URL}).FullAlbum(context.Background(), "7"); !errors.Is(err, ErrIncompleteAlbum) {
		t.Fatalf("err = %v, want ErrIncompleteAlbum", err)
	}
}

func TestFullAlbumWithTitlelessTrackIsIncomplete(t *testing.T) {
	var offsets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offsets = append(offsets, r.URL.Query().Get("offset"))
		if len(offsets) > 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"id":7,"title":"R","numberOfTracks":2,"items":[` +
			`{"type":"track","item":{"id":1,"title":"One"}},{"type":"track","item":{"id":2,"title":""}}]}}`))
	}))
	_, err := NewClient(Config{HifiAPIURL: srv.URL}).FullAlbum(t.Context(), "7")
	srv.Close()
	if !errors.Is(err, ErrIncompleteAlbum) || !slices.Equal(offsets, []string{"0", "0"}) {
		t.Fatalf("err = %v, offsets = %v, want ErrIncompleteAlbum after one retry", err, offsets)
	}
}

func TestCompleteAlbumRetriesAnIncompleteFirstPage(t *testing.T) {
	for total, want := range map[int][]int{3: {0, 0}, 150: {0, 0, 100}} {
		var offsets []int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			offsets = append(offsets, offset)
			var items []string
			for i := offset; i < min(total, offset+albumPageSize); i++ {
				title := fmt.Sprintf("Track %d", i+1)
				if len(offsets) == 1 && i == 1 {
					title = ""
				}
				items = append(items, fmt.Sprintf(`{"item":{"id":%d,"title":%q}}`, i+1, title))
			}
			fmt.Fprintf(w, `{"data":{"id":7,"numberOfTracks":%d,"items":[%s]}}`, total, strings.Join(items, ","))
		}))
		c := NewClient(Config{HifiAPIURL: srv.URL})
		page, err := c.Album(t.Context(), "7", 0, 0)
		if err != nil || page.HasAllTracks() {
			srv.Close()
			t.Fatalf("expected a partial first page, got %v", err)
		}
		album, err := c.CompleteAlbum(t.Context(), "7", page)
		srv.Close()
		if err != nil || !album.HasAllTracks() || len(album.Tracks) != total || album.Tracks[1].Title != "Track 2" {
			t.Errorf("%d tracks: got %d, complete = %v, err = %v", total, len(album.Tracks), album.HasAllTracks(), err)
		}
		if !slices.Equal(offsets, want) {
			t.Errorf("%d tracks: offsets = %v, want %v", total, offsets, want)
		}
	}
}

func TestReleaseDateKeepsOnlyACalendarDate(t *testing.T) {
	for raw, want := range map[string]string{
		"2020-03-27":           "2020-03-27",
		" 2020-03-27T00:00:00": "2020-03-27",
		"2020":                 "",
		"2020-13-01":           "",
		"0001-01-01":           "",
		"0000-01-01":           "",
		"":                     "",
	} {
		if got := releaseDate(raw); got != want {
			t.Errorf("releaseDate(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestAlbumKeepsNoYearFromAPlaceholderDate(t *testing.T) {
	for _, raw := range []string{"0001-01-01", "0001"} {
		if got := (apiAlbum{ID: "1", Title: "Record", ReleaseDate: raw}).album(); got.ReleaseYear != 0 || got.ReleaseDate != "" {
			t.Fatalf("%q: year %d date %q, want neither", raw, got.ReleaseYear, got.ReleaseDate)
		}
	}
	if got := (apiAlbum{ID: "1", Title: "Record", ReleaseDate: "2020"}).album(); got.ReleaseYear != 2020 || got.ReleaseDate != "" {
		t.Fatalf("year-only: year %d date %q", got.ReleaseYear, got.ReleaseDate)
	}
}

func TestTrackKeepsNoYearFromAPlaceholderDate(t *testing.T) {
	placeholder := apiTrack{ID: "1", Title: "Song", Album: apiAlbum{ID: "2", ReleaseDate: "0001-01-01T00:00:00.000+0000"}}
	if got := placeholder.track(); got.Year != 0 {
		t.Fatalf("placeholder year = %d, want 0", got.Year)
	}
	dated := apiTrack{ID: "1", Title: "Song", Album: apiAlbum{ID: "2", ReleaseDate: " 2020-03-27"}}
	if got := dated.track(); got.Year != 2020 {
		t.Fatalf("year = %d, want 2020", got.Year)
	}
}

func TestAlbumReadsTheYearFromAPaddedDate(t *testing.T) {
	got := apiAlbum{ID: "1", Title: "Record", ReleaseDate: " 2020-03-27T00:00:00"}.album()
	if got.ReleaseYear != 2020 || got.ReleaseDate != "2020-03-27" {
		t.Fatalf("year %d date %q", got.ReleaseYear, got.ReleaseDate)
	}
}

func TestDateInYear(t *testing.T) {
	if !DateInYear("2020-03-27", 2020) || DateInYear("2020-03-27", 2021) || DateInYear("", 2020) || DateInYear("0999-01-01", 999) == false {
		t.Fatal("DateInYear disagrees with the date's own year")
	}
}

func TestTrackQualityCeilingForDownloads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":123,"audioQuality":"LOSSLESS","mediaMetadata":{"tags":["HIRES_LOSSLESS"]}}}`)
	}))
	defer srv.Close()
	for _, quality := range []string{"LOSSLESS", "HI_RES_LOSSLESS", "HIGH"} {
		track, err := NewClient(Config{HifiAPIURL: srv.URL, Quality: quality}).Track(t.Context(), "123")
		if err != nil || track.MaxQuality != quality {
			t.Errorf("%s: got %q, %v", quality, track.MaxQuality, err)
		}
	}
}

func TestTrackDisplayTitle(t *testing.T) {
	for _, tc := range [][3]string{
		{"Song", "Live", "Song (Live)"},
		{"Alive", "Live", "Alive (Live)"},
		{"Song (feat. Clive)", "Live", "Song (feat. Clive) (Live)"},
		{"Song (Live) [feat. A]", "Live", "Song (Live) [feat. A]"},
		{"Song [Live]", "live", "Song [Live]"},
		{"Song (Live at Wembley)", "Live", "Song (Live at Wembley)"},
		{"Song (Remastered 2011)", "Remastered", "Song (Remastered 2011)"},
		{"Song - 2011 Remaster", "Remaster", "Song - 2011 Remaster"},
		{"Song (2011 Remaster)", "Remaster", "Song (2011 Remaster)"},
	} {
		if got := (Track{Title: tc[0], Version: tc[1]}).DisplayTitle(); got != tc[2] {
			t.Errorf("%s / %s: %s", tc[0], tc[1], got)
		}
	}
}

func TestMalformedHifiAPIURL(t *testing.T) {
	c := NewClient(Config{HifiAPIURL: "http://["})
	if status := c.Status(t.Context()); c.Configured() || status.Connected || !strings.Contains(status.Error, "TIDAL_HIFI_API_URL") {
		t.Errorf("status = %+v", status)
	}
	if _, err := c.SearchTracks(t.Context(), "song", 25, 0); err == nil || !strings.Contains(err.Error(), "TIDAL_HIFI_API_URL") {
		t.Errorf("track search returned %v", err)
	}
}
