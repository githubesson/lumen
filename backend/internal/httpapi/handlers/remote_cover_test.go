package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/trackref"
)

func TestAllowedRemoteCoverURLOnlyAllowsTIDALResources(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{
			name: "tidal resources https",
			raw:  "https://resources.tidal.com/images/aa/bb/cc/640x640.jpg",
		},
		{
			name:    "tidal resources http",
			raw:     "http://resources.tidal.com/images/aa/bb/cc/640x640.jpg",
			wantErr: true,
		},
		{
			name:    "other tidal host",
			raw:     "https://listen.tidal.com/images/aa/bb/cc/640x640.jpg",
			wantErr: true,
		},
		{
			name:    "other host",
			raw:     "https://example.com/cover.jpg",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := allowedRemoteCoverURL(tt.raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("allowedRemoteCoverURL() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestRemoteCoverURLForSizePrefersStoredCoverURL(t *testing.T) {
	got := remoteCoverURLForSize(library.RemoteCover{
		Source:   trackref.SourceTIDAL,
		CoverID:  "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		CoverURL: "https://resources.tidal.com/images/aa/bb/cc/640x640.jpg",
	}, 1024)
	if got != "https://resources.tidal.com/images/aa/bb/cc/640x640.jpg" {
		t.Fatalf("remoteCoverURLForSize() = %q, want stored cover_url", got)
	}
}

func TestRemoteCoverURLForSizeDerivesKnownTIDALSize(t *testing.T) {
	got := remoteCoverURLForSize(library.RemoteCover{
		Source:  trackref.SourceTIDAL,
		CoverID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	}, 1024)
	if !strings.HasSuffix(got, "/1280x1280.jpg") {
		t.Fatalf("remoteCoverURLForSize() = %q, want hifi-api known size", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// resetCoverCache swaps in a fresh RAM cover cache so tests don't observe
// entries (or inflight warms) left behind by earlier tests.
func resetCoverCache(t *testing.T) {
	t.Helper()
	old := coverCache
	coverCache = newCoverCacheStore()
	t.Cleanup(func() { coverCache = old })
}

// waitForCachedCover polls until the warm goroutine lands the URL in the
// cache, failing the test after a generous deadline.
func waitForCachedCover(t *testing.T, url string) []byte {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, _, ok := coverCache.get(url); ok {
			return data
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("cover %q never landed in the cache", url)
	return nil
}

func TestServeRemoteCoverFetchesTIDALArtworkWithBrowserHeaders(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	defer func() { remoteCoverHTTPClient = oldClient }()

	target := "https://resources.tidal.com/images/aa/bb/cc/640x640.jpg"
	remoteCoverHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != target {
				t.Fatalf("remote cover request URL = %q, want %q", req.URL.String(), target)
			}
			if got := req.Header.Get("User-Agent"); got == "" {
				t.Fatalf("remote cover request missing User-Agent")
			}
			if got := req.Header.Get("Accept"); !strings.Contains(got, "image/") {
				t.Fatalf("remote cover request Accept = %q, want image accept", got)
			}
			if got := req.Header.Get("Referer"); got != "https://tidal.com/" {
				t.Fatalf("remote cover request Referer = %q, want tidal referer", got)
			}
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(strings.NewReader("jpg")),
				ContentLength: 3,
				Request:       req,
			}, nil
		}),
	}
	req := httptest.NewRequest(http.MethodGet, "/api/albums/test/cover", nil)
	rec := httptest.NewRecorder()

	(&Tracks{}).serveRemoteCover(rec, req, target)

	if rec.Code != http.StatusOK {
		t.Fatalf("serveRemoteCover() status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("serveRemoteCover() Content-Type = %q, want image/jpeg", got)
	}
	if got := rec.Body.String(); got != "jpg" {
		t.Fatalf("serveRemoteCover() body = %q, want image bytes", got)
	}
}

func TestServeRemoteCoverRedirectsWhenBackendFetchIsBlocked(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	defer func() { remoteCoverHTTPClient = oldClient }()

	target := "https://resources.tidal.com/images/aa/bb/cc/640x640.jpg"
	remoteCoverHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     "403 Forbidden",
				Body:       io.NopCloser(strings.NewReader("forbidden")),
				Request:    req,
			}, nil
		}),
	}
	req := httptest.NewRequest(http.MethodGet, "/api/albums/test/cover", nil)
	rec := httptest.NewRecorder()

	(&Tracks{}).serveRemoteCover(rec, req, target)

	if rec.Code != http.StatusFound {
		t.Fatalf("serveRemoteCover() status = %d, want %d", rec.Code, http.StatusFound)
	}
	if got := rec.Header().Get("Location"); got != target {
		t.Fatalf("serveRemoteCover() Location = %q, want %q", got, target)
	}
}

func TestServeRemoteCoverServesSecondRequestFromRAMCache(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	defer func() { remoteCoverHTTPClient = oldClient }()

	target := "https://resources.tidal.com/images/dd/ee/ff/640x640.jpg"
	fetches := 0
	remoteCoverHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			fetches++
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(strings.NewReader("jpg")),
				ContentLength: 3,
				Request:       req,
			}, nil
		}),
	}

	for i := range 2 {
		req := httptest.NewRequest(http.MethodGet, "/api/covers/remote", nil)
		rec := httptest.NewRecorder()
		(&Tracks{}).serveRemoteCover(rec, req, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d, want %d", i, rec.Code, http.StatusOK)
		}
		if got := rec.Body.String(); got != "jpg" {
			t.Fatalf("request %d: body = %q, want image bytes", i, got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("request %d: Access-Control-Allow-Origin = %q, want *", i, got)
		}
	}
	if fetches != 1 {
		t.Fatalf("upstream fetches = %d, want 1 (second request should hit the RAM cache)", fetches)
	}
}

// A client that still holds a remote cover gets a 304 without a fetch from
// the CDN, even once the server's own copy is gone. Another size is another
// image.
func TestServeRemoteCoverRevalidatesWithoutFetching(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	defer func() { remoteCoverHTTPClient = oldClient }()
	fetches := 0
	remoteCoverHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		fetches++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("jpg")), Request: req}, nil
	})}
	get := func(target, size, held string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/covers/remote?size="+size, nil)
		req.Header.Set("If-None-Match", held)
		rec := httptest.NewRecorder()
		(&Tracks{}).serveRemoteCover(rec, req, target)
		return rec
	}
	const target = "https://resources.tidal.com/images/aa/bb/1280x1280.jpg"
	full := get(target, "64", "")
	tag := full.Header().Get("ETag")
	if full.Code != http.StatusOK || tag == "" || fetches != 1 {
		t.Fatalf("first request: status %d, tag %q, %d fetches", full.Code, tag, fetches)
	}

	resetCoverCache(t)
	held := get(target, "64", tag)
	if held.Code != http.StatusNotModified || held.Body.Len() != 0 || fetches != 1 {
		t.Fatalf("held cover: status %d, %d bytes, %d fetches", held.Code, held.Body.Len(), fetches)
	}
	for _, name := range []string{"ETag", "Cache-Control", "Access-Control-Allow-Origin"} {
		if got, want := held.Header().Get(name), full.Header().Get(name); got == "" || got != want {
			t.Fatalf("304 has %s %q, a full response %q", name, got, want)
		}
	}

	// What only the whole image can answer: any version will do, and failed or
	// partial requests. A URL's bytes aren't ours to promise, so a client never
	// gets the rest of a download that broke off.
	for _, tc := range []struct {
		header map[string]string
		status int
	}{
		{map[string]string{"If-None-Match": "*"}, http.StatusNotModified},
		{map[string]string{"If-None-Match": tag, "If-Match": `"wrong"`}, http.StatusPreconditionFailed},
		{map[string]string{"Range": "bytes=1-", "If-Range": tag}, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/covers/remote?size=64", nil)
		for name, value := range tc.header {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		(&Tracks{}).serveRemoteCover(rec, req, target)
		if rec.Code != tc.status || (tc.status == http.StatusOK) != (rec.Body.String() == "jpg") {
			t.Fatalf("%v: status %d, body %q, want %d", tc.header, rec.Code, rec.Body, tc.status)
		}
	}
	for _, rec := range []*httptest.ResponseRecorder{
		get(target, "1024", tag),
		get("https://resources.tidal.com/images/cc/dd/1280x1280.jpg", "64", tag),
	} {
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") == tag {
			t.Fatalf("another image: status %d, tag %q", rec.Code, rec.Header().Get("ETag"))
		}
	}
}

func TestServeRemoteCoverFetchesThumbnailVariant(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	defer func() { remoteCoverHTTPClient = oldClient }()
	var fetchedPath string
	remoteCoverHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		fetchedPath = req.URL.Path
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("jpg")), Request: req}, nil
	})}
	req := httptest.NewRequest(http.MethodGet, "/api/covers/remote?size=64", nil)
	rec := httptest.NewRecorder()
	(&Tracks{}).serveRemoteCover(rec, req, "https://resources.tidal.com/images/aa/bb/1280x1280.jpg")
	if rec.Code != http.StatusOK || fetchedPath != "/images/aa/bb/80x80.jpg" {
		t.Fatalf("thumbnail status %d, fetched path %q", rec.Code, fetchedPath)
	}
}

// Artist pictures (linked at 750 px) don't come at the album sizes 80 and
// 640: those answer 403, which left the command palette's artist rows blank.
func TestRemoteCoverVariantPicksArtistPictureSizes(t *testing.T) {
	picture, _ := url.Parse("https://resources.tidal.com/images/aa/bb/750x750.jpg")
	for maxSize, want := range map[int]string{
		64:   "160x160",
		128:  "160x160",
		256:  "320x320",
		384:  "480x480",
		512:  "750x750",
		1024: "750x750",
	} {
		if got := path.Base(remoteCoverVariant(picture, maxSize).Path); got != want+".jpg" {
			t.Errorf("size %d: variant %q, want %s.jpg", maxSize, got, want)
		}
	}
}

func TestServeRemoteCoverCoalescesConcurrentFetches(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	defer func() { remoteCoverHTTPClient = oldClient }()

	target := "https://resources.tidal.com/images/co/al/esce/640x640.jpg"
	var fetches atomic.Int32
	remoteCoverHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			fetches.Add(1)
			// Hold the flight open long enough for every concurrent request
			// to join it instead of starting its own.
			time.Sleep(150 * time.Millisecond)
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(strings.NewReader("jpg")),
				ContentLength: 3,
				Request:       req,
			}, nil
		}),
	}

	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/covers/remote", nil)
			rec := httptest.NewRecorder()
			(&Tracks{}).serveRemoteCover(rec, req, target)
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if got := rec.Body.String(); got != "jpg" {
				t.Errorf("body = %q, want image bytes", got)
			}
		}()
	}
	wg.Wait()
	if got := fetches.Load(); got != 1 {
		t.Fatalf("upstream fetches = %d, want 1 (concurrent requests should share one flight)", got)
	}
}

func TestCoverCacheEvictsLeastRecentlyUsedBeyondCap(t *testing.T) {
	c := newCoverCacheStore()
	for i := range coverCacheMaxEntries + 1 {
		c.put("https://resources.tidal.com/images/"+strconv.Itoa(i), []byte("x"), "image/jpeg")
	}
	if _, _, ok := c.get("https://resources.tidal.com/images/0"); ok {
		t.Fatal("oldest entry survived past the cache cap")
	}
	if _, _, ok := c.get("https://resources.tidal.com/images/1"); !ok {
		t.Fatal("second-oldest entry should still be cached")
	}
	if c.order.Len() != coverCacheMaxEntries {
		t.Fatalf("cache size = %d, want %d", c.order.Len(), coverCacheMaxEntries)
	}
}

func TestCoverCacheBoundsTotalBytes(t *testing.T) {
	c := newCoverCacheStore()
	big := make([]byte, coverCacheMaxEntryBytes) // shared: the cache keeps references
	n := 2 * coverCacheMaxBytes / coverCacheMaxEntryBytes
	for i := range n {
		c.put("https://resources.tidal.com/images/"+strconv.Itoa(i), big, "image/jpeg")
	}
	if c.bytes > coverCacheMaxBytes {
		t.Fatalf("cache holds %d bytes, over the %d cap", c.bytes, coverCacheMaxBytes)
	}
	if _, _, ok := c.get("https://resources.tidal.com/images/" + strconv.Itoa(n-1)); !ok {
		t.Fatal("newest entry evicted")
	}
	if _, _, ok := c.get("https://resources.tidal.com/images/0"); ok {
		t.Fatal("oldest entry survived past the byte cap")
	}
	// The count tracks what is actually held, through replacement and expiry.
	c.put("https://resources.tidal.com/images/"+strconv.Itoa(n-1), []byte("x"), "image/jpeg")
	sum := 0
	for el := c.order.Front(); el != nil; el = el.Next() {
		sum += len(el.Value.(*coverCacheEntry).data)
	}
	if c.bytes != sum {
		t.Fatalf("byte count = %d, entries hold %d", c.bytes, sum)
	}
}

func TestCoverFetchesInFlightAreBounded(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	defer func() { remoteCoverHTTPClient = oldClient }()

	var inFlight, peak atomic.Int32
	remoteCoverHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:       io.NopCloser(strings.NewReader("jpg")),
				Request:    req,
			}, nil
		}),
	}

	// Distinct URLs: each is a cache miss with a flight of its own.
	var wg sync.WaitGroup
	for i := range 3 * coverFetchConcurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, _ := url.Parse("https://resources.tidal.com/images/" + strconv.Itoa(i) + "/640x640.jpg")
			if _, _, err := coverCache.fetchCached(u); err != nil {
				t.Errorf("fetch %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > coverFetchConcurrency {
		t.Fatalf("%d fetches in flight at once, want at most %d", got, coverFetchConcurrency)
	}
}

func TestCoverCacheExpiresEntriesAfterTTL(t *testing.T) {
	c := newCoverCacheStore()
	c.put("k", []byte("x"), "image/jpeg")
	c.entries["k"].Value.(*coverCacheEntry).fetchedAt = time.Now().Add(-coverCacheTTL - time.Second)
	if _, _, ok := c.get("k"); ok {
		t.Fatal("expired entry served from cache")
	}
}

func TestProxyRemoteCoverURLRewritesTIDALAndWarmsCache(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	remoteCoverHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(strings.NewReader("jpg")),
				ContentLength: 3,
				Request:       req,
			}, nil
		}),
	}

	target := "https://resources.tidal.com/images/11/22/33/640x640.jpg"
	got := proxyRemoteCoverURL(target, remoteCoverWarmFull)
	want := "/api/covers/remote?url=" + url.QueryEscape(target)
	if got != want {
		t.Fatalf("proxyRemoteCoverURL() = %q, want %q", got, want)
	}
	// The rewrite kicks off a background warm; wait for it so the stubbed
	// client isn't restored while the fetch goroutine still needs it.
	if data := waitForCachedCover(t, target); string(data) != "jpg" {
		t.Fatalf("warmed cover bytes = %q, want jpg", data)
	}
	remoteCoverHTTPClient = oldClient
}

func TestProxyRemoteCoverURLWarmsTheVariantRowsRequest(t *testing.T) {
	resetCoverCache(t)
	oldClient := remoteCoverHTTPClient
	defer func() { remoteCoverHTTPClient = oldClient }()
	var fetched []string
	var mu sync.Mutex
	remoteCoverHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		fetched = append(fetched, req.URL.Path)
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("jpg")), Request: req}, nil
	})}
	proxyRemoteCoverURL("https://resources.tidal.com/images/aa/bb/1280x1280.jpg", remoteCoverWarmRow)
	waitForCachedCover(t, "https://resources.tidal.com/images/aa/bb/80x80.jpg")
	// A row's `size=64` request is then served from the warmed entry.
	req := httptest.NewRequest(http.MethodGet, "/api/covers/remote?size=64", nil)
	rec := httptest.NewRecorder()
	(&Tracks{}).serveRemoteCover(rec, req, "https://resources.tidal.com/images/aa/bb/1280x1280.jpg")
	mu.Lock()
	defer mu.Unlock()
	if rec.Code != http.StatusOK || len(fetched) != 1 || fetched[0] != "/images/aa/bb/80x80.jpg" {
		t.Fatalf("status %d, upstream fetches %q; want one fetch of the 80x80 variant", rec.Code, fetched)
	}
}

func TestProxyRemoteCoverURLLeavesNonTIDALAndRelativeURLsAlone(t *testing.T) {
	resetCoverCache(t)
	for _, raw := range []string{
		"",
		"/api/tracks/abc/cover",
		"https://example.com/cover.jpg",
		"http://resources.tidal.com/images/aa/640x640.jpg",
	} {
		if got := proxyRemoteCoverURL(raw, remoteCoverWarmRow); got != raw {
			t.Fatalf("proxyRemoteCoverURL(%q) = %q, want unchanged", raw, got)
		}
	}
}
