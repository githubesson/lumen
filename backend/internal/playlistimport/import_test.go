package playlistimport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/tidal"
)

func TestPublicURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://open.spotify.com/intl-de/playlist/37i9dQZF1DXcBWIGoYBM5M?si=secret#more": "https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M",
		"https://music.apple.com/gb/playlist/night%20drive/pl.u-X123?l=en":                "https://music.apple.com/gb/playlist/pl.u-X123",
		"https://music.apple.com/us/playlist/pl.123":                                      "https://music.apple.com/us/playlist/pl.123",
		"https://music.youtube.com/playlist?list=PLabcdefghij&si=ignore":                  "https://www.youtube.com/playlist?list=PLabcdefghij",
		"https://www.deezer.com/fr/playlist/123":                                          "https://www.deezer.com/playlist/123",
		"https://listen.tidal.com/playlist/e4707911-5140-406d-b59f-3ea10046db56":          "https://tidal.com/playlist/e4707911-5140-406d-b59f-3ea10046db56",
		"https://open.spotify.com.evil.test/playlist/37i9dQZF1DXcBWIGoYBM5M":              "",
		"http://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M":                         "",
		"https://guest@music.apple.com/gb/playlist/pl.secret":                             "",
		"https://music.apple.com:4000/gb/playlist/pl.secret":                              "",
		"https://music.apple.com/gb/album/pl.123":                                         "",
		"https://open.spotify.com/track/37i9dQZF1DXcBWIGoYBM5M":                           "",
	} {
		if got := PublicURL(in); got != want {
			t.Errorf("%s => %q, want %q", in, got, want)
		}
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRejectBrokenShare(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{403, "", ErrUnavailable},
		{422, "", ErrUnavailable},
		{302, "", ErrProvider},
		{200, `{"success":true,"data":{"shareId":"../abc","trackCount":1}}`, ErrProvider},
		{200, `{"success":true,"data":{"shareId":"abc","trackCount":1001}}`, ErrTooLarge},
		{200, `{"success":true,"data":{"shareId":"abc","trackCount":1}}`, ErrProvider},
		{200, `{"success":true,"data":{"shareId":"abc","trackCount":1}}{}`, ErrProvider},
	} {
		l := Lab86{Transport: transport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "music.lab86.io" {
				t.Fatal("followed redirect")
			}
			return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"https://example.com"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		if _, err := l.Read(context.Background(), ""); err != tc.want {
			t.Errorf("%d %s: %v", tc.status, tc.body, err)
		}
	}
}

func TestMatch(t *testing.T) {
	song := Song{Title: "Don't stop", Artist: "Artist", Album: "Record", DurationMS: 102000, ISRC: "GBABC1200001"}
	exact := Match{ID: "exact", Song: Song{Title: "Different", ISRC: song.ISRC}}
	likely := Match{ID: "likely", Song: Song{Title: "DONT STOP", Artist: "artist", DurationMS: 101000}}
	other := likely
	other.ID = "other"
	conflict := likely
	conflict.ISRC = "GBABC1200002"
	long := likely
	long.DurationMS = 110000
	duet := likely
	duet.Artist += ", Guest"
	live := likely
	live.Title += " (Live)"
	for _, tc := range []struct {
		choices []Match
		want    string
		review  bool
	}{
		{[]Match{likely, exact}, "exact", false},
		{[]Match{likely}, "likely", false},
		{[]Match{likely, other}, "likely", true},
		{[]Match{conflict}, "likely", true},
		{[]Match{long}, "likely", true},
		{[]Match{live}, "", false},
		{[]Match{duet}, "likely", true},
	} {
		got := best(song, tc.choices)
		id := ""
		if got.Match != nil {
			id = got.Match.ID
		}
		if id != tc.want || got.Review != tc.review {
			t.Errorf("choices %+v => %+v", tc.choices, got)
		}
	}
}

// Mirrors Lab86's lib/share.ts and app/api/share/[id]/route.ts. These
// endpoints use camelCase for the share and duration_ms for each song.
func TestPublicPlaylistShare(t *testing.T) {
	for _, link := range []string{"https://open.spotify.com/playlist/37i9dQZF1DXcBWIGoYBM5M", "https://music.apple.com/gb/playlist/pl.u-123"} {
		lab := Lab86{Transport: transport(func(r *http.Request) (*http.Response, error) {
			body := `{"success":true,"data":{"shareId":"Abcd_12345","playlistName":"Drive","trackCount":1}}`
			if r.Method == "GET" {
				body = `{"success":true,"data":{"id":"Abcd_12345","playlistName":"Drive","trackCount":1,"tracks":[{"name":"Song","artist":"Band","album":"Record","duration_ms":182200,"isrc":"USABC2200001"}]}}`
			} else if raw, _ := io.ReadAll(r.Body); string(raw) != `{"url":"`+link+`"}` {
				t.Fatal(string(raw))
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		p, err := lab.Read(context.Background(), PublicURL(link))
		if err != nil || len(p.Tracks) != 1 || p.Name != "Drive" || p.Tracks[0].DurationMS != 182200 || p.Tracks[0].ISRC != "USABC2200001" {
			t.Fatalf("%s: %+v %v", link, p, err)
		}
	}
}

type catalogFunc func(string) ([]tidal.Track, error)

func (f catalogFunc) SearchTracks(_ context.Context, q string, _, _ int) ([]tidal.Track, error) {
	return f(q)
}

func TestMatchSearch(t *testing.T) {
	var songs []Song
	missing := map[Song][]int{}
	for i := range 15 {
		s := Song{Title: fmt.Sprint(i), Artist: "Band", DurationMS: 100000}
		songs = append(songs, s)
		missing[s] = []int{i}
	}
	search := func(ctx context.Context, catalog catalogFunc) (Preview, int, error) {
		p := Preview{Rows: make([]Row, len(songs)), Remote: map[string]tidal.Track{}}
		count := 0
		err := p.search(ctx, catalog, songs, missing, func(done, total int) bool { count = done; return true })
		return p, count, err
	}
	catalog := func(q string) ([]tidal.Track, error) {
		title, _, _ := strings.Cut(q, " ")
		if strings.Contains("02468", title) || title == "10" {
			return nil, errors.New("temporary failure")
		}
		track := tidal.Track{ID: title, Title: title, Artists: []string{"Band"}, DurationMS: 100000}
		if title == "1" {
			track.Version = "Live"
		}
		return []tidal.Track{track}, nil
	}
	partial := Preview{Rows: make([]Row, len(songs)), Remote: map[string]tidal.Track{}}
	if err := partial.search(context.Background(), catalogFunc(catalog), songs, missing, func(done, _ int) bool { return done < 6 }); err != nil ||
		!strings.Contains(partial.Warning, "connection") || partial.Rows[3].Match == nil || partial.Rows[7].Match != nil {
		t.Fatalf("interrupted review: %v, %q", err, partial.Warning)
	}
	p, n, err := search(context.Background(), catalog)
	if err != nil || n != len(songs) || p.Warning == "" || p.Rows[1].Match != nil || p.Rows[14].Match == nil {
		t.Fatalf("intermittent failures or alternate versions: %+v %d %v", p, n, err)
	}
	p, n, err = search(context.Background(), func(string) ([]tidal.Track, error) { return nil, errors.New("offline") })
	if err != nil || n != 6 || p.Warning == "" {
		t.Fatalf("consecutive failures: %d %v %q", n, err, p.Warning)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if p, _, err := search(ctx, catalog); err != nil || !strings.Contains(p.Warning, "timed out") {
		t.Fatal("expected a partial preview on timeout")
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if _, _, err := search(ctx, catalog); !errors.Is(err, context.Canceled) {
		t.Fatal("expected cancellation")
	}
}
