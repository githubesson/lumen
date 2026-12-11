package sourceurl

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestResolveHostRouting(t *testing.T) {
	for _, tc := range []struct{ source, want, imgurID string }{
		{"https://pillows.su/f/abc", "https://api.pillows.su/api/download/abc", ""},
		{"https://sub.pillows.su/f/abc", "https://api.pillows.su/api/download/abc", ""},
		{"https://pillows.su.evil.test/f/abc", "https://pillows.su.evil.test/f/abc", ""},
		{"https://imgur.gg/f/abc", "https://cdn.test/song.mp3", "abc"},
		{"https://imgur.gg/abc", "https://cdn.test/song.mp3", "abc"},
		{"https://imgur.gg/", "https://imgur.gg/", ""},
		{"https://pixeldrain.com/u/AXCPM2gM", "https://pixeldrain.com/api/file/AXCPM2gM", ""},
		{"https://pixeldra.in/u/AXCPM2gM", "https://pixeldrain.com/api/file/AXCPM2gM", ""},
		{"https://cdn40.pixeldrain.eu.cc/api/file/AXCPM2gM", "https://pixeldrain.com/api/file/AXCPM2gM", ""},
		{"https://pixeldrain.com/d/folder", "https://pixeldrain.com/d/folder", ""},
	} {
		t.Run(tc.source, func(t *testing.T) {
			var called string
			got, err := Resolve(context.Background(), tc.source, func(_ context.Context, id string) (string, error) {
				called = id
				return "https://cdn.test/song.mp3", nil
			})
			if err != nil || got != tc.want || called != tc.imgurID {
				t.Fatalf("got %q, resolver id %q, error %v", got, called, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestImgurUsesInjectedClientAndContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Context() != ctx || r.Method != "POST" || r.URL.String() != "https://imgur.gg/api/file/abc/download" {
			t.Fatalf("unexpected request: %v", r)
		}
		if r.Header.Get("Origin") != "https://imgur.gg" || r.Header.Get("Referer") != "https://imgur.gg/f/abc" {
			t.Fatalf("lost host headers: %v", r.Header)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"url":"https://cdn.test/song.mp3"}`)), Header: make(http.Header)}, nil
	})}
	got, err := ResolveImgurGG(ctx, "abc", client)
	if err != nil || got != "https://cdn.test/song.mp3" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestResolveRefusesAnUnexpandedPixeldrainList(t *testing.T) {
	_, err := Resolve(context.Background(), "https://pixeldrain.com/l/ezRuCtHM", nil)
	if err == nil || !strings.Contains(err.Error(), "pixeldrain list") {
		t.Fatalf("got %v", err)
	}
}

func TestExpandPixeldrainList(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == "https://pixeldrain.com/api/list/missing" {
			return &http.Response{StatusCode: 404, Status: "404 Not Found", Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		}
		if r.URL.String() != "https://pixeldrain.com/api/list/ezRuCtHM" {
			t.Fatalf("unexpected request: %s", r.URL)
		}
		// The bad id is dropped, but "#item=N" still counts pixeldrain's
		// positions, so b2 stays item 3.
		body := `{"success":true,"files":[
			{"id":"a1","name":"one.mp3"},{"id":"c3","name":"cover.jpg"},{"id":"../x","name":"bad.mp3"},{"id":"b2","name":"two.flac"}]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	for _, tc := range []struct{ source, want, err string }{
		{"https://pixeldrain.com/l/ezRuCtHM", "https://pixeldrain.com/u/a1 https://pixeldrain.com/u/b2", ""},
		{"https://pixeldrain.com/l/ezRuCtHM#item=3", "https://pixeldrain.com/u/b2", ""},
		{"https://pixeldrain.com/api/list/ezRuCtHM#item=0", "https://pixeldrain.com/u/a1", ""},
		{"https://pixeldrain.com/l/ezRuCtHM#item=1", "", "item 1 is not an audio file"},
		{"https://pixeldrain.com/l/ezRuCtHM#item=2", "", "has no item 2"},
		{"https://pixeldrain.com/l/ezRuCtHM#item=4", "", "has no item 4"},
		{"https://pixeldrain.com/l/missing", "", "pixeldrain list missing not found"},
	} {
		got, err := Expand(context.Background(), tc.source, client)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: got %v, %v, want error %q", tc.source, got, err, tc.err)
			}
			continue
		}
		if err != nil || strings.Join(got, " ") != tc.want {
			t.Errorf("%s: got %v, %v, want %s", tc.source, got, err, tc.want)
		}
	}
}

func TestExpandPassesPixeldrainFilesThrough(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request: %s", r.URL)
		return nil, nil
	})}
	got, err := Expand(context.Background(), "https://pixeldrain.com/u/AXCPM2gM", client)
	if err != nil || len(got) != 1 || got[0] != "https://pixeldrain.com/u/AXCPM2gM" {
		t.Fatalf("got %v, %v", got, err)
	}
}
