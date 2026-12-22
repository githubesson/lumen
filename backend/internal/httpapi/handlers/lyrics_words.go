package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultLyricsPlusBase = "https://lyricsplus.binimum.org"
	// LyricsPlus answers songs it already holds in about 100 ms, but can spend
	// over ten seconds searching for one it doesn't. Past this, the listener is
	// better served by the line-timed lyrics already in hand.
	lyricsPlusTimeout = 2 * time.Second
	// How far a result's length may be from the track's before its timings are
	// taken to belong to another recording.
	lyricsPlusDurationTolerance = 3.0

	wordLyricsCacheTTL = 24 * time.Hour
	wordLyricsCacheMax = 256
)

type lyricsPlusSyllable struct {
	Time         float64 `json:"time"`
	Text         string  `json:"text"`
	IsBackground bool    `json:"isBackground"`
}

type lyricsPlusResponse struct {
	Type     string `json:"type"`
	Metadata struct {
		Title         string `json:"title"`
		Artist        string `json:"artist"`
		Album         string `json:"album"`
		TotalDuration string `json:"totalDuration"`
	} `json:"metadata"`
	Lyrics []struct {
		Time     float64              `json:"time"`
		Text     string               `json:"text"`
		Syllabus []lyricsPlusSyllable `json:"syllabus"`
	} `json:"lyrics"`
}

// wordLyricsLine is a line with the start, in seconds, of each of its
// space-separated words. Words is left out when the line has no usable times.
type wordLyricsLine struct {
	Time  float64   `json:"time"`
	Text  string    `json:"text"`
	Words []float64 `json:"words,omitempty"`
}

// wordLyricsResult is the LRCLIB-shaped reply plus the word times, so clients
// that don't know about them still get ordinary synced lyrics.
type wordLyricsResult struct {
	ID           int64            `json:"id"`
	TrackName    string           `json:"trackName"`
	ArtistName   string           `json:"artistName"`
	AlbumName    string           `json:"albumName"`
	Duration     float64          `json:"duration,omitempty"`
	Instrumental bool             `json:"instrumental"`
	SyncedLyrics string           `json:"syncedLyrics"`
	PlainLyrics  string           `json:"plainLyrics"`
	WordLyrics   []wordLyricsLine `json:"wordLyrics"`
}

// wordLyricsCache keeps recent word-timed replies. Misses aren't kept:
// LyricsPlus often finds a song shortly after the first request for it.
type wordLyricsCache struct {
	mu      sync.Mutex
	entries map[string]wordLyricsEntry
}

type wordLyricsEntry struct {
	body    []byte
	expires time.Time
}

func (c *wordLyricsCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || time.Now().After(entry.expires) {
		return nil, false
	}
	return entry.body, true
}

func (c *wordLyricsCache) put(key string, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]wordLyricsEntry)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= wordLyricsCacheMax {
		oldest := ""
		for k, entry := range c.entries {
			if oldest == "" || entry.expires.Before(c.entries[oldest].expires) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = wordLyricsEntry{body: body, expires: time.Now().Add(wordLyricsCacheTTL)}
}

func (h *Lyrics) lyricsPlusBaseURL() string {
	if h.LyricsPlusBaseURL != "" {
		return strings.TrimRight(h.LyricsPlusBaseURL, "/")
	}
	return defaultLyricsPlusBase
}

// fetchLyricsPlus looks for word-timed lyrics of the requested recording.
func (h *Lyrics) fetchLyricsPlus(ctx context.Context, query url.Values) lyricsResponse {
	result := lyricsResponse{provider: "lyricsplus"}
	title := cleanLyricsSearchTerm(query.Get("track_name"))
	artist := cleanLyricsSearchTerm(query.Get("artist_name"))
	if h.LyricsPlusBaseURL == "off" || title == "" || artist == "" {
		result.err = errLyricsNotFound
		return result
	}

	key := strings.Join([]string{title, artist, query.Get("album_name"), query.Get("duration")}, "\x00")
	body, cached := h.words.get(key)
	if !cached {
		var err error
		body, err = h.requestLyricsPlus(ctx, title, artist, query)
		if err != nil {
			// A miss or a slow search is routine. Anything else may mean the
			// service has changed or gone, which nothing else would show.
			if !errors.Is(err, errLyricsNotFound) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				slog.Warn("lyrics proxy: word-timed lyrics unavailable", "err", err)
			}
			result.err = err
			return result
		}
		h.words.put(key, body)
	}
	result.status = http.StatusOK
	result.header = http.Header{"Content-Type": {"application/json"}}
	result.body = body
	return result
}

func (h *Lyrics) requestLyricsPlus(ctx context.Context, title, artist string, query url.Values) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, lyricsPlusTimeout)
	defer cancel()

	values := url.Values{"title": {title}, "artist": {artist}}
	for from, to := range map[string]string{"album_name": "album", "duration": "duration"} {
		if value := query.Get(from); value != "" {
			values.Set(to, value)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.lyricsPlusBaseURL()+"/v2/lyrics/get?"+values.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "lyrics-proxy")
	req.Header.Set("Accept", "application/json")
	resp, err := h.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errLyricsNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxLyricsBody+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxLyricsBody {
		return nil, errors.New("response exceeds size limit")
	}
	return convertLyricsPlus(raw, query)
}

// convertLyricsPlus turns a LyricsPlus reply into ours, or reports not found
// when it isn't word-timed or can't be shown to be the requested recording.
func convertLyricsPlus(raw []byte, query url.Values) ([]byte, error) {
	var source lyricsPlusResponse
	if err := json.Unmarshal(raw, &source); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if source.Type != "Word" || !matchesRequestedRecording(source, query) {
		return nil, errLyricsNotFound
	}

	duration, _ := parseClock(source.Metadata.TotalDuration)
	result := wordLyricsResult{
		TrackName:  source.Metadata.Title,
		ArtistName: source.Metadata.Artist,
		AlbumName:  source.Metadata.Album,
		Duration:   duration,
	}
	timed := false
	for _, line := range source.Lyrics {
		text := strings.Join(strings.Fields(line.Text), " ")
		if text == "" || line.Time < 0 {
			continue
		}
		words := wordStartTimes(text, line.Syllabus)
		timed = timed || words != nil
		result.WordLyrics = append(result.WordLyrics, wordLyricsLine{Time: line.Time / 1000, Text: text, Words: words})
	}
	if !timed {
		return nil, errLyricsNotFound
	}
	slices.SortStableFunc(result.WordLyrics, func(a, b wordLyricsLine) int {
		switch {
		case a.Time < b.Time:
			return -1
		case a.Time > b.Time:
			return 1
		}
		return 0
	})

	synced := make([]string, len(result.WordLyrics))
	plain := make([]string, len(result.WordLyrics))
	for i, line := range result.WordLyrics {
		ms := int(math.Round(line.Time * 1000))
		synced[i] = fmt.Sprintf("[%02d:%02d.%03d] %s", ms/60000, ms/1000%60, ms%1000, line.Text)
		plain[i] = line.Text
	}
	result.SyncedLyrics = strings.Join(synced, "\n")
	result.PlainLyrics = strings.Join(plain, "\n")
	return json.Marshal(result)
}

// matchesRequestedRecording checks a reply against the track asked for.
// LyricsPlus returns its closest hit whatever the length, which can be a live
// take or a DJ mix, and some of its sources name neither song nor artist (and
// list the credits as lyrics), so nothing is taken on trust.
func matchesRequestedRecording(source lyricsPlusResponse, query url.Values) bool {
	score := geniusMetadataMatchScore(
		geniusSong{Title: source.Metadata.Title, ArtistNames: source.Metadata.Artist},
		query.Get("track_name"), query.Get("artist_name"),
	)
	if score == 0 {
		return false
	}
	wanted, _ := strconv.ParseFloat(query.Get("duration"), 64)
	if wanted <= 0 {
		return score == 200
	}
	if actual, ok := parseClock(source.Metadata.TotalDuration); ok {
		return math.Abs(actual-wanted) <= lyricsPlusDurationTolerance
	}
	// Without a length to compare, ask for the exact title and lyrics that fit.
	for _, line := range source.Lyrics {
		if line.Time/1000 > wanted {
			return false
		}
	}
	return score == 200
}

// parseClock reads "3:49.760" or "1:02:03" as seconds.
func parseClock(value string) (float64, bool) {
	if value == "" {
		return 0, false
	}
	total := 0.0
	for _, part := range strings.Split(value, ":") {
		n, err := strconv.ParseFloat(part, 64)
		if err != nil || n < 0 || math.IsInf(n, 0) || math.IsNaN(n) {
			return 0, false
		}
		total = total*60 + n
	}
	return total, total > 0
}

// wordStartTimes gives the start, in seconds, of each space-separated word of
// text. Syllables can split a word or run two together, so they are matched to
// the text letter by letter. It returns nil when they don't spell the text out
// or cover several words at once.
//
// Backing vocals follow the lead in the text but can be sung over it. Their
// words never start before the ones they follow, so a highlight moving through
// the line keeps to the lead.
func wordStartTimes(text string, syllables []lyricsPlusSyllable) []float64 {
	type letter struct {
		r    rune
		time float64
	}
	var letters []letter
	for _, syllable := range syllables {
		if len(strings.Fields(syllable.Text)) > 1 {
			return nil
		}
		for _, r := range syllable.Text {
			if !unicode.IsSpace(r) {
				letters = append(letters, letter{r, syllable.Time / 1000})
			}
		}
	}

	var times []float64
	next, latest := 0, 0.0
	for _, word := range strings.Fields(text) {
		for i, r := range []rune(word) {
			if next >= len(letters) || letters[next].r != r {
				return nil
			}
			if i == 0 {
				latest = max(latest, letters[next].time)
				times = append(times, latest)
			}
			next++
		}
	}
	if next != len(letters) {
		return nil
	}
	return times
}
