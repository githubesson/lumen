package sourceurl

import (
	"context"
	"io"
	"net/http"
	"reflect"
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

func TestExpanderExpandsSharesAndLists(t *testing.T) {
	lists := map[string]string{
		// The bad id is dropped, but "#item=N" still counts pixeldrain's
		// positions, so b2 stays item 3.
		"/api/list/ezRuCtHM": `{"success":true,"files":[
			{"id":"a1","name":"one.mp3"},{"id":"c3","name":"cover.jpg"},{"id":"../x","name":"bad.mp3"},{"id":"b2","name":"two.flac"}]}`,
		"/api/list/solo":     `{"files":[{"id":"s1","name":"only.mp3"},{"id":"s2","name":"notes.txt"}]}`,
		"/api/list/pics":     `{"files":[{"id":"p1","name":"front.jpg"},{"id":"p2","name":"back.png"}]}`,
		"/api/shares/pack":   `{"name":"Pack","files":[{"id":"f1","name":"one.wav"},{"id":"f2","name":"art.png"},{"id":"f3","name":"two.mp3"}]}`,
		"/api/shares/single": `{"files":[{"id":"f1","name":"one.wav"},{"id":"f2","name":"art.png"}]}`,
		"/api/shares/art":    `{"files":[{"id":"f2","name":"art.png"}]}`,
	}
	fetches := map[string]int{}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		fetches[r.URL.Path]++
		body, ok := lists[r.URL.Path]
		if (r.URL.Host != "pixeldrain.com" && r.URL.Host != "lastshare.org") || !ok {
			return &http.Response{StatusCode: 404, Status: "404 Not Found", Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	expander := &Expander{HTTP: client}
	const list = "https://pixeldrain.com/l/ezRuCtHM"
	for _, tc := range []struct {
		source string
		want   []Link
		err    string
	}{
		{list, []Link{{URL: "https://pixeldrain.com/u/a1", OneOfMany: true}, {URL: "https://pixeldrain.com/u/b2", OneOfMany: true}}, ""},
		{list + "#item=3", []Link{{URL: "https://pixeldrain.com/u/b2"}}, ""},
		{"https://pixeldrain.com/api/list/ezRuCtHM#item=0", []Link{{URL: "https://pixeldrain.com/u/a1"}}, ""},
		{list + "#item=1", []Link{{URL: list + "#item=1", Skip: `unsupported file extension ".jpg"`}}, ""},
		// The list may have changed since the link was made, and may change
		// back, so these are skips the next scan looks at again.
		{list + "#item=2", []Link{{URL: list + "#item=2", Skip: "pixeldrain list has no item 2"}}, ""},
		{list + "#item=4", []Link{{URL: list + "#item=4", Skip: "pixeldrain list has no item 4"}}, ""},
		{"https://pixeldrain.com/l/solo", []Link{{URL: "https://pixeldrain.com/u/s1"}}, ""},
		{"https://pixeldrain.com/l/pics", []Link{{URL: "https://pixeldrain.com/l/pics", Skip: NoAudioFiles}}, ""},
		{"https://pixeldrain.com/l/missing", nil, "pixeldrain list missing not found"},
		{"https://pixeldrain.com/l/missing#item=0", nil, "pixeldrain list missing not found"},
		{"https://pixeldrain.com/u/AXCPM2gM", []Link{{URL: "https://pixeldrain.com/u/AXCPM2gM"}}, ""},
		{"https://lastshare.org/s/pack", []Link{
			{URL: "https://lastshare.org/api/shares/pack/files/f1", OneOfMany: true},
			{URL: "https://lastshare.org/api/shares/pack/files/f3", OneOfMany: true},
		}, ""},
		{"https://lastshare.org/s/single", []Link{{URL: "https://lastshare.org/api/shares/single/files/f1"}}, ""},
		{"https://lastshare.org/s/art", []Link{{URL: "https://lastshare.org/s/art", Skip: NoAudioFiles}}, ""},
		{"https://lastshare.org/s/gone", nil, "lastshare share gone not found"},
		{"https://files.test/song.mp3", []Link{{URL: "https://files.test/song.mp3"}}, ""},
	} {
		got, err := expander.Expand(context.Background(), tc.source)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: got %v, %v, want error %q", tc.source, got, err, tc.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, %v, want %+v", tc.source, got, err, tc.want)
		}
	}
	urls := []string{" ", " https://pixeldrain.com/l/missing ", list + "#item=3", "", " https://files.test/song.mp3"}
	want := []Link{
		{URL: "https://pixeldrain.com/l/missing"},
		{URL: "https://pixeldrain.com/u/b2"},
		{URL: "https://files.test/song.mp3"},
	}
	if got := expander.ExpandRecord(t.Context(), urls, nil, "test"); !reflect.DeepEqual(got, want) {
		t.Errorf("expanded row = %+v, want %+v", got, want)
	}
	// One scan's expander reads each list once, however many links name it.
	if fetches["/api/list/ezRuCtHM"] != 1 || fetches["/api/list/missing"] != 1 {
		t.Fatalf("list fetches = %v", fetches)
	}
}

func TestRecordOutdated(t *testing.T) {
	for _, tc := range []struct {
		source, resolved string
		want             bool
	}{
		// Scanned before pixeldrain support: the page, named after the row.
		{"https://pixeldrain.com/u/AXCPM2gM", "https://pixeldrain.com/u/AXCPM2gM", true},
		// Not a pixeldrain page: nothing says the record describes one.
		{"https://pixeldrain.com/u/AXCPM2gM", "", false},
		{"https://pixeldrain.com/u/AXCPM2gM", "https://files.test/song.mp3", false},
		// Scanned since: the file itself, from a mirror or pixeldrain.
		{"https://pixeldrain.com/u/AXCPM2gM", "https://pixeldrain.com/api/file/AXCPM2gM", false},
		{"https://pixeldrain.com/u/AXCPM2gM", "https://cdn20.pixeldrain.eu.cc/api/file/AXCPM2gM", false},
		{"https://files.test/song.mp3", "https://files.test/song.mp3", false},
		{"https://pixeldrain.com/l/ezRuCtHM#item=1", "", false},
		// The bypass site's page for a file, not the file.
		{"https://pixeldrain.eu.cc/AXCPM2gM", "https://pixeldrain.eu.cc/AXCPM2gM", true},
	} {
		if got := RecordOutdated(tc.source, tc.resolved); got != tc.want {
			t.Errorf("RecordOutdated(%q, %q) = %v", tc.source, tc.resolved, got)
		}
	}
}
