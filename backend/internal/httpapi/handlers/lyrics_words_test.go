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
	"strconv"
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
	// The backing word starts under the lead's last word.
	if got, want := showWords(got.WordLyrics[0].Words), "1 1.2 2.4 -"; got != want {
		t.Errorf("word times = %s, want %s", got, want)
	}
}

// showWords writes word times out, with a dash for a word without one.
func showWords(times []*float64) string {
	shown := make([]string, len(times))
	for i, time := range times {
		shown[i] = "-"
		if time != nil {
			shown[i] = strconv.FormatFloat(*time, 'f', -1, 64)
		}
	}
	return strings.Join(shown, " ")
}

// syllables reads "1000 Two |1500* (ooh)": the time, a star for a backing vocal, the text.
func syllables(spec string) []lyricsPlusSyllable {
	var parsed []lyricsPlusSyllable
	for _, part := range strings.Split(spec, "|") {
		stamp, text, _ := strings.Cut(part, " ")
		stamp, background := strings.CutSuffix(stamp, "*")
		syllable := lyricsPlusSyllable{Text: text, IsBackground: background}
		if ms, err := strconv.ParseFloat(stamp, 64); err == nil {
			syllable.Time = &ms
		}
		parsed = append(parsed, syllable)
	}
	return parsed
}

func TestWordStartTimesKeepToTheLead(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ name, text, syllables, want string }{
		{"echo after the lead", "Hold on (hold on)", "1000 Hold |1500 on |2000* (hold |2500* on)", "1 1.5 2 2.5"},
		{"backing under the lead", "Hold on (ooh yeah)", "1000 Hold |2000 on |1200* (ooh |2500* yeah)", "1 2 - 2.5"},
		{"backing with the lead's last word", "Hold on (on)", "1000 Hold |2000 on |2000* (on)", "1 2 -"},
		// From "SICKO MODE", where the lead comes in under the backing that opens the line.
		{"lead over an opening backing line", "(up, now!) Aye, aye", "1000* (up, |2400* now!) |1700* A|1700 ye, |2800 aye", "1 - 1.7 2.8"},
		{"only backing", "(ooh ooh)", "1000* (ooh |1500* ooh)", "1 1.5"},
	} {
		if got := showWords(wordStartTimes(tt.text, syllables(tt.syllables), 1, 200)); got != tt.want {
			t.Errorf("%s: times = %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestWordStartTimesRejectsUnusableSyllables(t *testing.T) {
	t.Parallel()

	for name, spec := range map[string]string{
		"none":                "",
		"one for the line":    "1000 Two words",
		"different text":      "1000 Two |1500 birds",
		"text missing":        "1000 Two ",
		"more than is sung":   "1000 Two |1500 words |1900 more",
		"no times":            "? Two |? words",
		"one time missing":    "1000 Two |? words",
		"before the line":     "-5 Two |1500 words",
		"past the song's end": "1000 Two |999999 words",
		"lead goes backwards": "1500 Two |1000 words",
	} {
		if got := wordStartTimes("Two words", syllables(spec), 1, 200); got != nil {
			t.Errorf("%s: times = %s, want none", name, showWords(got))
		}
	}
}

func TestConvertLyricsPlusChecksTimes(t *testing.T) {
	t.Parallel()

	song := func(lines string) []byte {
		return []byte(`{"type":"Word","metadata":{"title":"Song","artist":"Artist","totalDuration":"3:20"},"lyrics":[` + lines + `]}`)
	}
	const good = `{"time":1000,"text":"Good","syllabus":[{"time":1000,"text":"Good"}]}`
	for name, lines := range map[string]string{
		"no line time":        good + `,{"text":"Bad","syllabus":[{"time":2000,"text":"Bad"}]}`,
		"negative line time":  good + `,{"time":-1,"text":"Bad"}`,
		"line past the end":   good + `,{"time":200001,"text":"Bad"}`,
		"no usable word time": `{"time":5000,"text":"Two words","syllabus":[{"text":"Two "},{"text":"words"}]}`,
		"no lines":            ``,
	} {
		if body, err := convertLyricsPlus(song(lines), songQuery("200")); !errors.Is(err, errLyricsNotFound) {
			t.Errorf("%s: body = %s, err = %v, want not found", name, body, err)
		}
	}

	// One line with bad word times is only line-timed; the rest keep theirs.
	body, err := convertLyricsPlus(song(good+`,{"time":2000,"text":"Bad","syllabus":[{"time":-5,"text":"Bad"}]}`), songQuery("200"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `"wordLyrics":[{"time":1,"text":"Good","words":[1]},{"time":2,"text":"Bad"}]`; !strings.Contains(string(body), want) {
		t.Errorf("body = %s, want %s", body, want)
	}
}

func TestMatchRecordingLength(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, length, wanted string
		end                  float64
		want                 bool
	}{
		{"same length", "3:21.500", "200", 201.5, true},
		{"other recording", "5:00", "200", 0, false},
		{"no length asked", "3:20", "", 200, true},
		{"no length given", "", "200", 200, true},
		{"no length at all", "", "", 0, false},
		{"unreadable lengths", "soon", "+Inf", 0, false},
		{"unreadable numbers", "NaN", "-200", 0, false},
		{"endless length", "1e25", "", 0, false},
	} {
		var source lyricsPlusResponse
		source.Metadata.Title, source.Metadata.Artist, source.Metadata.TotalDuration = "Song", "Artist", tt.length
		if end, ok := matchRecording(source, songQuery(tt.wanted)); ok != tt.want || (ok && end != tt.end) {
			t.Errorf("%s: match = %v, %v, want %v, %v", tt.name, end, ok, tt.end, tt.want)
		}
	}
}

func TestSameRecordingTitle(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"Song", "SONG!", true},
		{"Song (feat. Guest) [Remastered 2019]", "Song", true},
		{"Song - 2011 Remaster", "Song feat. Guest", true},
		{"Song featuring Guest", "Song", true},
		{"Song (prod. Producer)", "Song ft. Guest", true},
		{"Song (feat. Jay-Z)", "Song", true},
		{"Song [Explicit]", "Song", true},
		{"Song (Live)", "Song - Live", true},
		{"Beyonc\u00e9", "Beyonce\u0301", true},
		{"\u6b4c\uff08Live\uff09", "\u6b4c (Live)", true},
		{"Song", "Another Song", false},
		{"Song", "Song (Instrumental)", false},
		{"Song (Live)", "Song", false},
		{"Song (Mixed)", "Song", false},
		{"Song - Remix", "Song", false},
		{"Song (Taylor's Version)", "Song", false},
		{"Song (feat. Guest) [Live]", "Song (feat. Guest)", false},
		{"Song feat. Guest - Instrumental", "Song", false},
		{"Song ft. Guest - Live", "Song", false},
		{"Song - feat. Guest - Radio Edit", "Song", false},
		{"Song (feat. Guest - Remix)", "Song", false},
		{"Song (feat. Guest [Live])", "Song", false},
		{"Song feat. Guest Live", "Song", false},
		{"Song (feat. Guest, Acoustic)", "Song", false},
		{"Song (Live / Remastered 2011)", "Song", false},
		{"Song", "Song [V2]", false},
		{"", "", false},
		{"", "!!!", false},
	} {
		if got := sameRecordingTitle(tt.a, tt.b); got != tt.want {
			t.Errorf("%q, %q: same = %v, want %v", tt.a, tt.b, got, tt.want)
		}
		if got := sameRecordingTitle(tt.b, tt.a); got != tt.want {
			t.Errorf("%q, %q: same = %v, want %v", tt.b, tt.a, got, tt.want)
		}
	}
}

func TestSameArtist(t *testing.T) {
	t.Parallel()

	const always, withLength, never = "always", "with a matching length", "never"
	for _, tt := range []struct{ a, b, want string }{
		{"Artist", "ARTIST", always},
		{"Kendrick Lamar", "Kendrick Lamar feat. SZA", always},
		{"Lil Nas X", "Lil Nas X ft Billy Ray Cyrus", always},
		{"Tyler, The Creator", "Tyler, The Creator", always},
		{"The Beatles", "Beatles", always},
		{"Kendrick Lamar", "kendrick lamar & SZA", withLength},
		{"Metro Boomin, The Weeknd & 21 Savage", "The Weeknd, Metro Boomin", withLength},
		{"Zedd x Kehlani", "Kehlani", withLength},
		{"Simon & Garfunkel", "Simon", withLength},
		{"Drake & Future", "Drake & Rihanna", never},
		{"AC/DC", "DC", never},
		{"Queen", "Queens of the Stone Age", never},
		{"Queen", "Queen Latifah", never},
		{"Artist", "Somebody", never},
		{"", "Artist", never},
		{"", "!!!", never},
	} {
		for _, pair := range [][2]string{{tt.a, tt.b}, {tt.b, tt.a}} {
			got := never
			if sameArtist(pair[0], pair[1], false) {
				got = always
			} else if sameArtist(pair[0], pair[1], true) {
				got = withLength
			}
			if got != tt.want {
				t.Errorf("%q, %q: same %s, want %s", pair[0], pair[1], got, tt.want)
			}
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
