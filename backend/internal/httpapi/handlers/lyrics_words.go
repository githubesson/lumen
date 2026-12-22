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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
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

// Times are in milliseconds, and nil when the reply leaves them out.
type lyricsPlusSyllable struct {
	Time         *float64 `json:"time"`
	Text         string   `json:"text"`
	IsBackground bool     `json:"isBackground"`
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
		Time     *float64             `json:"time"`
		Text     string               `json:"text"`
		Syllabus []lyricsPlusSyllable `json:"syllabus"`
	} `json:"lyrics"`
}

// wordLyricsLine is a line with the start, in seconds, of each of its
// space-separated words. A word is nil when it is a backing vocal sung under
// the lead, and Words is left out when the line has no usable times.
type wordLyricsLine struct {
	Time  float64    `json:"time"`
	Text  string     `json:"text"`
	Words []*float64 `json:"words,omitempty"`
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

	key := strings.Join([]string{query.Get("track_name"), query.Get("artist_name"), query.Get("album_name"), query.Get("duration")}, "\x00")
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
	length, ok := matchRecording(source, query)
	if source.Type != "Word" || !ok {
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
		if text == "" {
			continue
		}
		// A line that can't be placed in the song would be lost, and puts the
		// rest in doubt.
		if line.Time == nil || *line.Time < 0 || *line.Time/1000 > length {
			return nil, errLyricsNotFound
		}
		start := *line.Time / 1000
		words := wordStartTimes(text, line.Syllabus, start, length)
		timed = timed || words != nil
		result.WordLyrics = append(result.WordLyrics, wordLyricsLine{Time: start, Text: text, Words: words})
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

// matchRecording checks a reply against the track asked for and returns the
// song's length in seconds. LyricsPlus returns its closest hit whatever the
// length, which can be a live take or a DJ mix, and some of its sources name
// neither song nor artist (and list the credits as lyrics), so nothing is taken
// on trust. A reply is only used when a length is known on at least one side.
func matchRecording(source lyricsPlusResponse, query url.Values) (float64, bool) {
	wanted, wantedKnown := parseClock(query.Get("duration"))
	actual, actualKnown := parseClock(source.Metadata.TotalDuration)
	length := actual
	if !actualKnown {
		length = wanted
	}
	bothKnown := wantedKnown && actualKnown
	if (!wantedKnown && !actualKnown) || (bothKnown && math.Abs(actual-wanted) > lyricsPlusDurationTolerance) {
		return 0, false
	}
	return length, sameRecordingTitle(source.Metadata.Title, query.Get("track_name")) &&
		sameArtist(source.Metadata.Artist, query.Get("artist_name"), bothKnown)
}

var (
	titlePartPattern = regexp.MustCompile(`[\[\]()]|\s[-\x{2013}\x{2014}]\s`)
	// Parts of a title that don't tell recordings apart. Any other, such as
	// "Live", "Instrumental" or "Remix", has to be in both titles.
	sameRecordingPattern = regexp.MustCompile(`(?i)^\s*(?:explicit|album version|bonus track|` +
		`(?:(?:\d{4}|digital(?:ly)?)\s+)*remaster(?:ed)?(?:\s+(?:\d{4}|version|edition))*)\s*$`)
	titleCreditPattern = regexp.MustCompile(`(?i)^\s*(?:feat|ft|featuring|prod)\b.*$|\s(?:feat\.?|ft\.|featuring)\s.*$`)
	// A credit that runs on into one of these isn't only a credit.
	recordingWordPattern = regexp.MustCompile(`(?i)\b(?:live|instrumental|karaoke|acoustic|demo|cover|(?:re)?mix(?:ed)?|edit|version|slowed|sped)\b`)

	guestPattern           = regexp.MustCompile(`(?i)\s(?:feat|ft|featuring)\b\.?`)
	artistSeparatorPattern = regexp.MustCompile(`(?i)[,&+;]|\s(?:/|and|with|(?-i:x))\s`)
)

// sameRecordingTitle reports whether two titles name one recording. It is
// stricter than the Genius matching, where any version of a song will do.
func sameRecordingTitle(a, b string) bool {
	comparable := func(title string) string {
		var kept []string
		for _, part := range titlePartPattern.Split(norm.NFKC.String(title), -1) {
			part = titleCreditPattern.ReplaceAllStringFunc(part, func(credit string) string {
				if recordingWordPattern.MatchString(credit) {
					return credit
				}
				return ""
			})
			if !sameRecordingPattern.MatchString(part) {
				kept = append(kept, part)
			}
		}
		return comparableText(strings.Join(kept, " "))
	}
	title := comparable(a)
	return title != "" && title == comparable(b)
}

// sameArtist reports whether two artist credits agree. Sources differ on which
// artists they credit, so one may leave out names that the other lists. When
// those aren't marked as guests, "Kendrick Lamar & SZA" can't be told from
// "Simon & Garfunkel", so that needs partial, for a match backed by the length.
func sameArtist(a, b string, partial bool) bool {
	parse := func(credit string) (lead string, names []string) {
		credit = norm.NFKC.String(credit)
		comparable := func(name string) string { return strings.TrimPrefix(comparableText(name), "the ") }
		for i, section := range guestPattern.Split(credit, -1) {
			if i == 0 {
				lead = comparable(section)
			}
			for _, name := range artistSeparatorPattern.Split(section, -1) {
				if name = comparable(name); name != "" {
					names = append(names, name)
				}
			}
		}
		return lead, names
	}
	leadA, namesA := parse(a)
	leadB, namesB := parse(b)
	if leadA == "" || leadB == "" {
		return false
	}
	within := func(names, others []string) bool {
		return !slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(others, name) })
	}
	return leadA == leadB || (partial && (within(namesA, namesB) || within(namesB, namesA)))
}

// maxSongLength is far past any song, and keeps every time in range.
const maxSongLength = 24 * 60 * 60

// parseClock reads "3:49.760" or "1:02:03" as seconds.
func parseClock(value string) (float64, bool) {
	if value == "" {
		return 0, false
	}
	total := 0.0
	for _, part := range strings.Split(value, ":") {
		n, err := strconv.ParseFloat(part, 64)
		if err != nil || !(n >= 0) {
			return 0, false
		}
		total = total*60 + n
	}
	return total, total > 0 && total <= maxSongLength
}

// wordStartTimes gives the start, in seconds, of each space-separated word of
// text. Syllables can split a word or run two together, so they are matched to
// the text letter by letter. It returns nil when they don't spell the text out,
// cover several words at once, or have times that don't fit a line that starts
// at start in a song that ends at end.
//
// Backing vocals can be sung over the lead. The highlight moves forward through
// the line and belongs to the lead, so a backing word that would take it back,
// or past a lead word sung before it, has no time.
func wordStartTimes(text string, syllables []lyricsPlusSyllable, start, end float64) []*float64 {
	type letter struct {
		r    rune
		time float64
		lead bool
	}
	var letters []letter
	for _, syllable := range syllables {
		if len(strings.Fields(syllable.Text)) > 1 {
			return nil
		}
		for _, r := range syllable.Text {
			if unicode.IsSpace(r) {
				continue
			}
			if syllable.Time == nil || *syllable.Time/1000 < start || *syllable.Time/1000 > end {
				return nil
			}
			letters = append(letters, letter{r, *syllable.Time / 1000, !syllable.IsBackground})
		}
	}

	var times []*float64
	var lead []bool
	next := 0
	for _, word := range strings.Fields(text) {
		first, sungByLead := next, false
		for _, r := range word {
			if next >= len(letters) || letters[next].r != r {
				return nil
			}
			sungByLead = sungByLead || letters[next].lead
			next++
		}
		times = append(times, &letters[first].time)
		lead = append(lead, sungByLead)
	}
	if next != len(letters) {
		return nil
	}

	// Going back from the end finds the lead word that each backing word has to
	// come before; going forward, the word it has to come after.
	upcoming := math.Inf(1)
	for i := len(times) - 1; i >= 0; i-- {
		switch {
		case !lead[i]:
			if *times[i] >= upcoming {
				times[i] = nil
			}
		case *times[i] > upcoming:
			return nil
		default:
			upcoming = *times[i]
		}
	}
	latest := math.Inf(-1)
	for i, time := range times {
		switch {
		case time == nil:
		case !lead[i] && *time <= latest:
			times[i] = nil
		default:
			latest = *time
		}
	}
	return times
}
