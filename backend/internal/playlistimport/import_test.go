package playlistimport

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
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
