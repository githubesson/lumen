package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// upstream is how one lyrics provider behaves: how long it takes and what it
// answers. The zero value is one that answers at once that it has nothing.
type upstream struct {
	delay  time.Duration
	status int
	body   string
}

const (
	hung        = 24 * time.Hour
	lrclibSong  = `[{"id":1,"trackName":"Song","artistName":"Artist","syncedLyrics":"[00:01.00] Line"}]`
	lrclibPlain = `[{"id":1,"trackName":"Song","artistName":"Artist","plainLyrics":"Line"}]`
	geniusPage  = `<div data-lyrics-container="true">Line</div>`
)

func has(body string, delay time.Duration) upstream { return upstream{delay, http.StatusOK, body} }

var broken = upstream{100 * time.Millisecond, http.StatusInternalServerError, "oops"}

// lyricsUpstreams answers for LyricsPlus, LRCLIB and Genius and counts what
// LRCLIB is asked and how many of its requests are still open.
type lyricsUpstreams struct {
	lyricsPlus, lrclib, genius upstream
	lrclibOnce                 bool // only the first lookup finds anything
	asked, open                atomic.Int32
}

func (u *lyricsUpstreams) RoundTrip(r *http.Request) (*http.Response, error) {
	var p upstream
	switch r.URL.Path {
	case "/v2/lyrics/get":
		p = u.lyricsPlus
	case "/api/search":
		p = u.lrclib
		if u.asked.Add(1) > 1 && u.lrclibOnce {
			p = upstream{}
		}
		u.open.Add(1)
		defer u.open.Add(-1)
	case "/api/search/multi":
		p = u.genius
		if p.status == http.StatusOK {
			p.body = `{"response":{"sections":[{"hits":[{"type":"song","result":{"id":3,"title":"Song","artist_names":"Artist","url":"https://genius.com/song"}}]}]}}`
		}
	case "/song":
		p = has(geniusPage, 0)
	}
	select {
	case <-time.After(p.delay):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	if p.status == 0 {
		p.status = http.StatusNotFound
	}
	return &http.Response{StatusCode: p.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(p.body))}, nil
}

type lyricsAnswer struct {
	status      int
	provider    string
	provisional bool
	took        time.Duration
}

func askLyrics(ctx context.Context, h *Lyrics, query string) lyricsAnswer {
	recorder := httptest.NewRecorder()
	start := time.Now()
	h.Handle(recorder, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/lyrics?"+query, nil))
	var body struct{ Provisional bool }
	_ = json.Unmarshal(recorder.Body.Bytes(), &body)
	return lyricsAnswer{recorder.Code, recorder.Header().Get("X-Lyrics-Provider"), body.Provisional, time.Since(start)}
}

// earlyQuery is what a client that takes provisional lyrics sends.
func earlyQuery(duration string) string { return songQuery(duration).Encode() + "&provisional=1" }

// lyricsBubble runs test on fake time, and lets a hung LRCLIB be given up on.
func lyricsBubble(t *testing.T, test func(t *testing.T)) {
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(lrclibTimeout)
		test(t)
	})
}

func TestLyricsWithSlowOrBrokenProviders(t *testing.T) {
	fast := 200 * time.Millisecond
	for _, tt := range []struct {
		name                       string
		lyricsPlus, lrclib, genius upstream
		want                       lyricsAnswer
	}{
		{"all have it", has(lyricsPlusSong, fast), has(lrclibSong, fast), has("", fast), lyricsAnswer{200, "lyricsplus", false, fast}},
		{"only Genius has it", upstream{}, upstream{delay: fast}, has("", fast), lyricsAnswer{200, "genius", false, fast}},
		{"LRCLIB a little later", upstream{}, has(lrclibSong, 2*time.Second), has("", fast), lyricsAnswer{200, "lrclib", false, 2 * time.Second}},
		{"LRCLIB a little later without times", upstream{}, has(lrclibPlain, 2*time.Second), has("", fast), lyricsAnswer{200, "lrclib", false, 2 * time.Second}},
		{"word timings a little later", has(lyricsPlusSong, 1900*time.Millisecond), has(lrclibSong, hung), has("", 0), lyricsAnswer{200, "lyricsplus", false, 1900 * time.Millisecond}},
		{"LRCLIB too late", upstream{}, has(lrclibSong, 5*time.Second), has("", fast), lyricsAnswer{200, "genius", true, 2200 * time.Millisecond}},
		{"LRCLIB hangs", upstream{}, upstream{delay: hung}, has("", fast), lyricsAnswer{200, "genius", true, 2200 * time.Millisecond}},
		{"LRCLIB and LyricsPlus hang", upstream{delay: hung}, upstream{delay: hung}, has("", fast), lyricsAnswer{200, "genius", true, 2200 * time.Millisecond}},
		{"LyricsPlus hangs after LRCLIB answered", upstream{delay: hung}, has(lrclibSong, time.Second), has("", 0), lyricsAnswer{200, "lrclib", false, 2 * time.Second}},
		{"LyricsPlus hangs after LRCLIB had nothing", upstream{delay: hung}, upstream{delay: time.Second}, has("", 0), lyricsAnswer{200, "genius", false, 2 * time.Second}},
		{"LRCLIB breaks", upstream{}, broken, has("", fast), lyricsAnswer{200, "genius", false, 600 * time.Millisecond}},
		{"Genius hangs", upstream{}, has(lrclibSong, fast), upstream{delay: hung}, lyricsAnswer{200, "lrclib", false, fast}},
		{"Genius breaks", upstream{}, has(lrclibSong, 5*time.Second), broken, lyricsAnswer{200, "lrclib", false, 5 * time.Second}},
		// With nothing in hand there is nothing to answer early with.
		{"only a slow LRCLIB has it", upstream{}, has(lrclibSong, 12*time.Second), upstream{}, lyricsAnswer{200, "lrclib", false, 12 * time.Second}},
		{"none has it", upstream{}, upstream{delay: fast}, upstream{}, lyricsAnswer{404, "", false, fast}},
		{"none has it and LRCLIB hangs", upstream{}, upstream{delay: hung}, upstream{}, lyricsAnswer{404, "", false, 30 * time.Second}},
		{"all break", broken, broken, broken, lyricsAnswer{404, "", false, 600 * time.Millisecond}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lyricsBubble(t, func(t *testing.T) {
				providers := &lyricsUpstreams{lyricsPlus: tt.lyricsPlus, lrclib: tt.lrclib, genius: tt.genius}
				h := &Lyrics{Client: &http.Client{Transport: providers, Timeout: 15 * time.Second}}
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				if got := askLyrics(ctx, h, earlyQuery("200")); got != tt.want {
					t.Errorf("got %+v, want %+v", got, tt.want)
				}
			})
		})
	}
}

// After provisional lyrics, clients ask again and wait. That has to give them
// what LRCLIB says to the first lookup, whenever it does.
func TestAskingAgainGetsTheLateLRCLibReply(t *testing.T) {
	for _, tt := range []struct {
		name        string
		lrclib, gap time.Duration
	}{
		{"still waiting", 13 * time.Second, 0},
		{"answered in between", 5 * time.Second, 10 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lyricsBubble(t, func(t *testing.T) {
				providers := &lyricsUpstreams{lrclib: has(lrclibSong, tt.lrclib), lrclibOnce: true, genius: has("", 0)}
				h := &Lyrics{Client: &http.Client{Transport: providers}}
				request, answered := context.WithCancel(t.Context())
				if got, want := askLyrics(request, h, earlyQuery("200")), (lyricsAnswer{200, "genius", true, 2 * time.Second}); got != want {
					t.Fatalf("first answer = %+v, want %+v", got, want)
				}
				answered() // as net/http does once the handler returns
				time.Sleep(tt.gap)
				wait := max(0, tt.lrclib-2*time.Second-tt.gap)
				if got, want := askLyrics(t.Context(), h, songQuery("200").Encode()), (lyricsAnswer{200, "lrclib", false, wait}); got != want {
					t.Errorf("next answer = %+v, want %+v", got, want)
				}
				if n := providers.asked.Load(); n != 1 {
					t.Errorf("LRCLIB was asked %d times, want once", n)
				}
				// It answers for this recording only.
				if got := askLyrics(t.Context(), h, songQuery("100").Encode()); got.provider != "genius" {
					t.Errorf("another recording got %+v", got)
				}
			})
		})
	}
}

func TestLyricsLetGoOfAHungLRCLib(t *testing.T) {
	lyricsBubble(t, func(t *testing.T) {
		providers := &lyricsUpstreams{lrclib: upstream{delay: hung}, genius: has("", 0)}
		h := &Lyrics{Client: &http.Client{Transport: providers}}
		ctx, leave := context.WithTimeout(t.Context(), time.Second)
		defer leave()
		if got := askLyrics(ctx, h, earlyQuery("200")); got.took != time.Second {
			t.Errorf("a listener who left was kept for %v", got.took)
		}
		time.Sleep(lrclibTimeout)
		if n := providers.open.Load(); n != 0 {
			t.Errorf("%d LRCLIB requests still open", n)
		}
	})
}

// Clients that don't know of provisional lyrics would keep them for good, and a
// text search answers with a list, which has no place for the mark.
func TestLyricsWaitForLRCLibUnlessAskedNotTo(t *testing.T) {
	lyricsBubble(t, func(t *testing.T) {
		providers := &lyricsUpstreams{lrclib: has(lrclibSong, 5*time.Second), genius: has("", 0)}
		h := &Lyrics{Client: &http.Client{Transport: providers}}
		for _, query := range []string{songQuery("200").Encode(), "q=Song&provisional=1"} {
			if got, want := askLyrics(t.Context(), h, query), (lyricsAnswer{200, "lrclib", false, 5 * time.Second}); got != want {
				t.Errorf("%s got %+v, want %+v", query, got, want)
			}
		}
		// Nor may a text search be answered with the one song kept for this.
		askLyrics(t.Context(), h, "q=Song&duration=&provisional=1")
		time.Sleep(10 * time.Second)
		if got := askLyrics(t.Context(), h, "q=Song"); got.took != 5*time.Second {
			t.Errorf("a text search was answered from the cache: %+v", got)
		}
	})
}
