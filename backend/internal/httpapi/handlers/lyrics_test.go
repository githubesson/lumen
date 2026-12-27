package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestGeniusTLSLiveChain(t *testing.T) {
	if os.Getenv("LUMEN_TEST_GENIUS_LIVE") == "" {
		t.Skip("set LUMEN_TEST_GENIUS_LIVE=1 to exercise Genius over the network")
	}

	handler := &Lyrics{GeniusProxyURL: os.Getenv("GENIUS_PROXY_URL")}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	track := getenvDefault("LUMEN_TEST_GENIUS_TRACK", "Creep")
	artist := getenvDefault("LUMEN_TEST_GENIUS_ARTIST", "Radiohead")
	result := handler.fetchGenius(ctx, url.Values{
		"track_name":  {track},
		"artist_name": {artist},
	})
	if result.err != nil {
		t.Fatal(result.err)
	}
	var lyrics geniusLyricsResult
	if err := json.Unmarshal(result.body, &lyrics); err != nil {
		t.Fatal(err)
	}
	if lyrics.TrackName == "" || lyrics.ArtistName == "" || lyrics.PlainLyrics == "" {
		t.Fatalf("incomplete Genius result: %#v", lyrics)
	}
	if strings.Contains(lyrics.PlainLyrics, "Contributors") {
		t.Fatalf("Genius page chrome leaked into lyrics: %q", lyrics.PlainLyrics[:min(len(lyrics.PlainLyrics), 120)])
	}
	t.Logf("lyrics preview: %q", lyrics.PlainLyrics[:min(len(lyrics.PlainLyrics), 160)])
}

func TestLRCLibLiveSelection(t *testing.T) {
	if os.Getenv("LUMEN_TEST_LRCLIB_LIVE") == "" {
		t.Skip("set LUMEN_TEST_LRCLIB_LIVE=1 to exercise LRCLIB over the network")
	}

	handler := &Lyrics{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	track := getenvDefault("LUMEN_TEST_LRCLIB_TRACK", "Ran To Atlanta")
	artist := getenvDefault("LUMEN_TEST_LRCLIB_ARTIST", "Drake")
	album := getenvDefault("LUMEN_TEST_LRCLIB_ALBUM", "ICEMAN")
	duration := getenvDefault("LUMEN_TEST_LRCLIB_DURATION", "247")
	result := handler.fetchLRCLib(ctx, url.Values{
		"track_name":  {track},
		"artist_name": {artist},
		"album_name":  {album},
		"duration":    {duration},
	})
	if result.err != nil {
		t.Fatal(result.err)
	}
	var selected struct {
		ID           int64   `json:"id"`
		TrackName    string  `json:"trackName"`
		ArtistName   string  `json:"artistName"`
		SyncedLyrics *string `json:"syncedLyrics"`
	}
	if err := json.Unmarshal(result.body, &selected); err != nil {
		t.Fatal(err)
	}
	if !nonEmpty(selected.SyncedLyrics) || !lrcTimestampPattern.MatchString(*selected.SyncedLyrics) {
		t.Fatalf("selected non-timestamped record: %#v", selected)
	}
	t.Logf("selected LRCLIB id=%d track=%q artist=%q", selected.ID, selected.TrackName, selected.ArtistName)
}

func getenvDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func TestGeniusSessionRetriesDroppedGET(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			return nil, io.EOF
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"response":{"sections":[]}}`)),
			Header:     make(http.Header),
		}, nil
	})}
	session := &geniusSession{standard: client}
	var response geniusSearchResponse
	if err := session.getJSON(context.Background(), "https://genius.test/search", &response); err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

func TestLRCLibRetriesTransientFailuresThreeTimes(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Query().Has("album_name") {
			t.Error("LRCLIB search must not filter candidates by album")
		}
		if attempts.Add(1) < 3 {
			return nil, io.EOF
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(
				`[{"id":9,"trackName":"Song","artistName":"Artist","plainLyrics":"Found"}]`,
			)),
			Header: make(http.Header),
		}, nil
	})}
	handler := &Lyrics{Client: client}
	result := handler.fetchLRCLib(context.Background(), url.Values{
		"track_name":  {"Song"},
		"artist_name": {"Artist"},
		"album_name":  {"Different Deluxe Edition"},
	})
	if result.err != nil {
		t.Fatal(result.err)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}

func TestLRCLibDoesNotRetryDefinitiveNotFound(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts.Add(1)
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
			Header:     make(http.Header),
		}, nil
	})}
	handler := &Lyrics{Client: client}
	result := handler.fetchLRCLib(context.Background(), url.Values{"track_name": {"Missing"}})
	if !errors.Is(result.err, errLyricsNotFound) {
		t.Fatalf("error = %v, want lyrics not found", result.err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestCleanLyricsSearchTerm(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"PINK (v1) 💗":         "PINK",
		"Everywhere [V 12] 🚀": "Everywhere",
		"Kosmita ✨ (Live)":    "Kosmita (Live)",
	}
	for input, want := range tests {
		if got := cleanLyricsSearchTerm(input); got != want {
			t.Errorf("cleanLyricsSearchTerm(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestComparableLyricsTitleOmitsFeaturedSuffix(t *testing.T) {
	t.Parallel()

	want := "ran to atlanta"
	for _, title := range []string{
		"Ran To Atlanta",
		"Ran To Atlanta (feat. Future & Molly Santana)",
		"Ran To Atlanta [ft. Future]",
		"Ran To Atlanta (feat. Future",
	} {
		if got := comparableLyricsTitle(title); got != want {
			t.Errorf("comparableLyricsTitle(%q) = %q, want %q", title, got, want)
		}
	}
}

func TestGeniusTitleMatchAllowsAliasesButPrefersExact(t *testing.T) {
	t.Parallel()

	if score := geniusTitleMatchScore("Herbo Flow (Rich Off Rap)", "Herbo Flow"); score != 100 {
		t.Fatalf("alias score = %d, want 100", score)
	}
	if score := geniusTitleMatchScore("Rental (Cha-Ching)", "Rental"); score != 100 {
		t.Fatalf("alias score = %d, want 100", score)
	}
	if score := geniusTitleMatchScore("Rental", "Rental"); score != 200 {
		t.Fatalf("exact score = %d, want 200", score)
	}
	if score := geniusTitleMatchScore("Rental Car", "Rental"); score != 0 {
		t.Fatalf("unrelated score = %d, want 0", score)
	}
}

func TestSelectLRCLibCandidateRequiresRequestedArtist(t *testing.T) {
	body := []byte(`[
		{"trackName":"Song","artistName":"Artist","plainLyrics":"Correct result"},
		{"trackName":"Song","artistName":"","syncedLyrics":"[00:03.00] Unknown"},
		{"trackName":"Song","artistName":"...","syncedLyrics":"[00:03.00] Unknown"}
	]`)
	query := url.Values{"track_name": {"Song"}, "artist_name": {"Artist"}}
	if got, ok := selectLRCLibCandidate(body, query); !ok || !strings.Contains(string(got), "Correct result") {
		t.Fatalf("selected %s, want the requested artist's plain lyrics", got)
	}
}

func TestSelectLRCLibCandidatePrefersTimestampedSyncedLyrics(t *testing.T) {
	t.Parallel()

	body := []byte(`[
		{"id":1,"trackName":"Song","artistName":"Artist","duration":200,"plainLyrics":"Plain"},
		{"id":2,"trackName":"Song","artistName":"Artist","duration":200,"syncedLyrics":"Synced but no timestamps"},
		{"id":3,"trackName":"Song","artistName":"Artist","duration":260,"syncedLyrics":"[00:01.00] Timed but wrong duration"},
		{"id":4,"trackName":"Song (feat. Guest & Another Artist)","artistName":"Artist - Guest","duration":201,"syncedLyrics":"[00:01.00] First\n[00:03.20] Second"},
		{"id":5,"trackName":"Different Song","artistName":"Artist","duration":200,"syncedLyrics":"[00:01.00] Wrong track"}
	]`)
	selected, ok := selectLRCLibCandidate(body, url.Values{
		"track_name":  {"Song"},
		"artist_name": {"Artist"},
		"duration":    {"200"},
	})
	if !ok {
		t.Fatal("expected an LRCLIB candidate")
	}
	var result struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(selected, &result); err != nil {
		t.Fatal(err)
	}
	if result.ID != 4 {
		t.Fatalf("selected id = %d, want timestamped duration match 4", result.ID)
	}
}

func serveLyrics(server *httptest.Server, target string) *httptest.ResponseRecorder {
	handler := &Lyrics{BaseURL: server.URL, GeniusBaseURL: server.URL, LyricsPlusBaseURL: server.URL, Client: server.Client()}
	recorder := httptest.NewRecorder()
	handler.Handle(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	return recorder
}

func TestLyricsSkipsWrongGeniusSongAndUsesNormalizedQuery(t *testing.T) {
	t.Parallel()

	var wrongPageRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/search":
			http.NotFound(w, r)
		case "/api/search/multi":
			if got := r.URL.Query().Get("q"); got != "Right Song Artist" {
				t.Errorf("Genius query = %q, want normalized query", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": map[string]any{"sections": []any{map[string]any{"hits": []any{
					map[string]any{"type": "song", "result": map[string]any{
						"id": 1, "title": "Wrong Song", "artist_names": "Artist", "url": serverURL(r) + "/wrong",
					}},
					map[string]any{"type": "song", "result": map[string]any{
						"id": 2, "title": "Right Song", "artist_names": "Artist", "url": serverURL(r) + "/right",
					}},
				}}}},
			})
		case "/wrong":
			wrongPageRequests.Add(1)
			_, _ = w.Write([]byte(`<div data-lyrics-container="true">Wrong lyrics</div>`))
		case "/right":
			_, _ = w.Write([]byte(`<div data-lyrics-container="true">Right lyrics</div>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	recorder := serveLyrics(server, "/api/lyrics?track_name=Right+Song+%28v1%29+%F0%9F%9A%80&artist_name=Artist")

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	if wrongPageRequests.Load() != 0 {
		t.Fatal("scraped a Genius result whose metadata did not match")
	}
	var result geniusLyricsResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.PlainLyrics != "Right lyrics" || result.ID != 2 {
		t.Fatalf("result = %#v", result)
	}
}

func TestLyricsWaitsForLRCLibBeforeUsingGenius(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, lastGeniusPath string
		genius               upstream
		lrclib, want         string
	}{
		{"Genius success", "/song", has(geniusPage, 0), lrclibSong, "[00:01.00] Line"},
		{"Genius miss", "/api/search/multi", upstream{}, lrclibPlain, "Line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				providers := &lyricsUpstreams{lrclib: has(tc.lrclib, 0), genius: tc.genius}
				release := make(chan struct{})
				var geniusReplied bool
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/search" {
						<-release
					}
					resp, err := providers.RoundTrip(r)
					if r.URL.Path == tc.lastGeniusPath {
						geniusReplied = true
					}
					return resp, err
				})
				h := &Lyrics{Client: &http.Client{Transport: transport}}
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					h.Handle(rec, httptest.NewRequest(http.MethodGet, "/api/lyrics?track_name=Song&artist_name=Artist", nil))
				}()
				// Let Genius finish while LRCLIB is still waiting.
				synctest.Wait()
				if !geniusReplied {
					t.Error("Genius did not finish its lookup")
				}
				select {
				case <-done:
					t.Error("handler returned before LRCLIB replied")
				default:
				}
				close(release)
				<-done
				if rec.Code != http.StatusOK || rec.Header().Get("X-Lyrics-Provider") != "lrclib" || !strings.Contains(rec.Body.String(), tc.want) {
					t.Fatalf("want LRCLIB response containing %q, got %d %v %s", tc.want, rec.Code, rec.Header(), rec.Body)
				}
			})
		})
	}
}

func TestLyricsGeniusSearchReturnsArray(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/search":
			_, _ = w.Write([]byte(`[]`))
		case "/api/search/multi":
			writeGeniusSearch(t, w, serverURL(r)+"/song")
		case "/song":
			_, _ = w.Write([]byte(`<div data-lyrics-container="true">Search result</div>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	recorder := serveLyrics(server, "/api/lyrics?q=Song+Artist")

	var results []geniusLyricsResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].PlainLyrics != "Search result" {
		t.Fatalf("results = %#v", results)
	}
}

func TestLyricsReturnsNotFoundWhenBothProvidersMiss(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/search/multi" {
			_, _ = w.Write([]byte(`{"response":{"sections":[]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	recorder := serveLyrics(server, "/api/lyrics?track_name=Missing")

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
}

func writeGeniusSearch(t *testing.T, w http.ResponseWriter, songURL string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{
		"response": map[string]any{
			"sections": []any{map[string]any{
				"hits": []any{map[string]any{
					"type": "song",
					"result": map[string]any{
						"id":           42,
						"title":        "Fast",
						"artist_names": "Artist",
						"url":          songURL,
					},
				}},
			}},
		},
	}); err != nil {
		t.Error(err)
	}
}

func serverURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func TestAllowedGeniusURL(t *testing.T) {
	h := &Lyrics{}
	for target, want := range map[string]bool{
		"https://genius.com/Artist-song-lyrics":    true,
		"https://images.genius.com/x":              true,
		"http://genius.com/Artist-song-lyrics":     false,
		"https://genius.com:8443/x":                false,
		"https://genius.com.evil.test/x":           false,
		"https://evilgenius.com/x":                 false,
		"http://169.254.169.254/latest/meta-data/": false,
		"http://127.0.0.1:5432/":                   false,
		"https://user@genius.com/x":                false,
		"file:///etc/passwd":                       false,
	} {
		if got := h.allowedGeniusURL(target); got != want {
			t.Errorf("allowedGeniusURL(%q) = %v, want %v", target, got, want)
		}
	}

	custom := &Lyrics{GeniusBaseURL: "http://127.0.0.1:9000"}
	if !custom.allowedGeniusURL("http://127.0.0.1:9000/song") {
		t.Error("configured GENIUS_BASE origin refused")
	}
	if custom.allowedGeniusURL("http://127.0.0.1:9001/song") {
		t.Error("different port on the GENIUS_BASE host allowed")
	}
}

func TestTIDALStreamErrorMessageHidesUpstreamDetail(t *testing.T) {
	err := errors.New("hifi api: dial tcp 172.18.0.3:8000: connect: connection refused")
	if got := tidalStreamErrorMessage(err); strings.Contains(got, "172.18") || strings.Contains(got, "dial") {
		t.Fatalf("upstream detail leaked: %q", got)
	}
}

func TestCopyLyricsHeadersKeepsOnlyContentType(t *testing.T) {
	src := http.Header{}
	src.Set("Content-Type", "application/json")
	src.Set("Set-Cookie", "session=upstream")
	src.Set("Content-Security-Policy", "default-src *")
	src.Set("Access-Control-Allow-Origin", "*")
	dst := http.Header{}
	copyLyricsHeaders(dst, src)
	if len(dst) != 1 || dst.Get("Content-Type") != "application/json" {
		t.Fatalf("copied headers = %v, want only Content-Type", dst)
	}
}
