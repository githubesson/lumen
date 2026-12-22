package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A split word, and a backing vocal that starts under the lead's last word.
const lyricsPlusSong = `{"type":"Word","metadata":{"title":"Song","artist":"Artist","album":"Album","totalDuration":"3:20.500"},"lyrics":[
	{"time":4000,"text":"Second line","syllabus":[{"time":4000,"text":"Second "},{"time":4500,"text":"line"}]},
	{"time":1000,"text":"A heartbeat, mad (Heartbeat)","syllabus":[
		{"time":1000,"text":"A "},{"time":1200,"text":"heart"},{"time":1700,"text":"beat, "},{"time":2400,"text":"mad "},
		{"time":1300,"text":"(Heart","isBackground":true},{"time":2600,"text":"beat)","isBackground":true}]}
]}`

func songQuery(duration string) url.Values {
	q := url.Values{"track_name": {"Song"}, "artist_name": {"Artist"}}
	if duration != "" {
		q.Set("duration", duration)
	}
	return q
}

func TestConvertLyricsPlusTimesWholeWords(t *testing.T) {
	t.Parallel()

	body, err := convertLyricsPlus([]byte(lyricsPlusSong), songQuery("200"))
	if err != nil {
		t.Fatal(err)
	}
	var got wordLyricsResult
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if want := "[00:01.000] A heartbeat, mad (Heartbeat)\n[00:04.000] Second line"; got.SyncedLyrics != want {
		t.Errorf("synced = %q, want %q", got.SyncedLyrics, want)
	}
	if got.TrackName != "Song" || got.ArtistName != "Artist" || got.Duration != 200.5 {
		t.Errorf("metadata = %#v", got)
	}
	if len(got.WordLyrics) != 2 {
		t.Fatalf("lines = %#v", got.WordLyrics)
	}
	// The backing word is held until the lead's last word has started.
	if want := []float64{1, 1.2, 2.4, 2.4}; !slices.Equal(got.WordLyrics[0].Words, want) {
		t.Errorf("word times = %v, want %v", got.WordLyrics[0].Words, want)
	}
}

func TestWordStartTimesRejectsUnusableSyllables(t *testing.T) {
	t.Parallel()

	for name, syllables := range map[string][]lyricsPlusSyllable{
		"none":              nil,
		"one for the line":  {{Time: 1000, Text: "Two words"}},
		"different text":    {{Time: 1000, Text: "Two "}, {Time: 1500, Text: "birds"}},
		"text missing":      {{Time: 1000, Text: "Two "}},
		"more than is sung": {{Time: 1000, Text: "Two "}, {Time: 1500, Text: "words "}, {Time: 1900, Text: "more"}},
	} {
		if got := wordStartTimes("Two words", syllables); got != nil {
			t.Errorf("%s: times = %v, want none", name, got)
		}
	}
}

func TestMatchesRequestedRecording(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, title, artist, length, wanted string
		want                                bool
	}{
		{"same length", "Song", "Artist", "3:21.500", "200", true},
		{"qualifier, same length", "Song (feat. Guest) [Remastered 2019]", "Artist", "3:20", "200", true},
		{"other recording", "Song", "Artist", "5:00", "200", false},
		{"DJ mix, no length asked", "Song (Mixed)", "Artist", "3:20", "", false},
		{"no length asked", "Song", "Artist", "3:20", "", true},
		{"no length given, lyrics fit", "Song", "Artist", "", "200", true},
		{"no length given, lyrics run past the end", "Song", "Artist", "", "3", false},
		{"no length given, qualifier", "Song (Live)", "Artist", "", "200", false},
		{"other song", "Another", "Artist", "3:20", "200", false},
		{"other artist", "Song", "Somebody", "3:20", "200", false},
		{"unnamed source", "", "", "", "200", false},
	} {
		var source lyricsPlusResponse
		if err := json.Unmarshal([]byte(lyricsPlusSong), &source); err != nil {
			t.Fatal(err)
		}
		source.Metadata.Title, source.Metadata.Artist, source.Metadata.TotalDuration = tt.title, tt.artist, tt.length
		if got := matchesRequestedRecording(source, songQuery(tt.wanted)); got != tt.want {
			t.Errorf("%s: match = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// lyricsProviders serves LRCLIB at once and LyricsPlus after a delay.
func lyricsProviders(lyricsPlus string, delay time.Duration, requests *atomic.Int32) *http.Client {
	return &http.Client{Transport: lyricsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusNotFound, ""
		switch r.URL.Path {
		case "/v2/lyrics/get":
			requests.Add(1)
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			if lyricsPlus != "" {
				status, body = http.StatusOK, lyricsPlus
			}
		case "/api/search":
			status, body = http.StatusOK, `[{"id":1,"trackName":"Song","artistName":"Artist","syncedLyrics":"[00:01.00] Line"}]`
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func TestLyricsPrefersWordTimings(t *testing.T) {
	for _, tt := range []struct {
		name, body, base, path string
		delay, longest         time.Duration
		provider               string
		requests               int32
	}{
		{name: "waits for word timings", body: lyricsPlusSong, delay: time.Second, longest: time.Second, provider: "lyricsplus", requests: 1},
		{name: "falls back on a miss", provider: "lrclib", requests: 2},
		{name: "falls back on another recording", body: strings.Replace(lyricsPlusSong, "3:20", "9:20", 1), provider: "lrclib", requests: 2},
		{name: "falls back on line timings", body: strings.Replace(lyricsPlusSong, `"Word"`, `"Line"`, 1), provider: "lrclib", requests: 2},
		{name: "falls back on an unreadable reply", body: "<html>", provider: "lrclib", requests: 2},
		{name: "gives up on a slow search", body: lyricsPlusSong, delay: time.Minute, longest: 2 * lyricsPlusTimeout, provider: "lrclib", requests: 2},
		{name: "can be turned off", body: lyricsPlusSong, base: "off", provider: "lrclib"},
		{name: "leaves text searches alone", body: lyricsPlusSong, path: "/api/lyrics?q=Song", provider: "lrclib"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var requests atomic.Int32
				handler := &Lyrics{LyricsPlusBaseURL: tt.base, Client: lyricsProviders(tt.body, tt.delay, &requests)}
				path := tt.path
				if path == "" {
					path = "/api/lyrics?" + songQuery("200").Encode()
				}
				start := time.Now()
				// The second request comes from the cache when the first had word timings.
				for range 2 {
					recorder := httptest.NewRecorder()
					handler.Handle(recorder, httptest.NewRequest(http.MethodGet, path, nil))
					if got := recorder.Header().Get("X-Lyrics-Provider"); recorder.Code != http.StatusOK || got != tt.provider {
						t.Fatalf("status = %d, provider = %q, want %q", recorder.Code, got, tt.provider)
					}
				}
				if got := requests.Load(); got != tt.requests {
					t.Errorf("LyricsPlus requests = %d, want %d", got, tt.requests)
				}
				if elapsed := time.Since(start); elapsed > tt.longest {
					t.Errorf("two lookups took %v, want at most %v", elapsed, tt.longest)
				}
			})
		})
	}
}

func TestWordLyricsCacheExpiresAndStaysBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache wordLyricsCache
		cache.put("first", nil)
		for i := range wordLyricsCacheMax {
			time.Sleep(time.Second)
			cache.put(string(rune('a'+i)), nil)
		}
		if len(cache.entries) != wordLyricsCacheMax {
			t.Errorf("entries = %d, want %d", len(cache.entries), wordLyricsCacheMax)
		}
		if _, ok := cache.get("first"); ok {
			t.Error("the oldest entry should have made room")
		}
		if _, ok := cache.get("a"); !ok {
			t.Error("a newer entry is missing")
		}
		time.Sleep(wordLyricsCacheTTL)
		if _, ok := cache.get("a"); ok {
			t.Error("an expired entry was served")
		}
	})
}

func TestLyricsPlusLive(t *testing.T) {
	if os.Getenv("LUMEN_TEST_LYRICSPLUS_LIVE") == "" {
		t.Skip("set LUMEN_TEST_LYRICSPLUS_LIVE=1 to exercise LyricsPlus over the network")
	}

	result := (&Lyrics{}).fetchLyricsPlus(context.Background(), url.Values{
		"track_name":  {getenvDefault("LUMEN_TEST_LYRICSPLUS_TRACK", "HUMBLE.")},
		"artist_name": {getenvDefault("LUMEN_TEST_LYRICSPLUS_ARTIST", "Kendrick Lamar")},
		"duration":    {getenvDefault("LUMEN_TEST_LYRICSPLUS_DURATION", "177")},
	})
	if result.err != nil {
		t.Fatal(result.err)
	}
	var got wordLyricsResult
	if err := json.Unmarshal(result.body, &got); err != nil {
		t.Fatal(err)
	}
	t.Logf("%q by %q, %d lines, %d bytes", got.TrackName, got.ArtistName, len(got.WordLyrics), len(result.body))
}
