package pixeldrain

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFileID(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"https://pixeldrain.com/u/AXCPM2gM", "AXCPM2gM"},
		{"https://www.pixeldrain.com/u/AXCPM2gM/", "AXCPM2gM"},
		{"http://pixeldrain.net/u/AXCPM2gM?embed", "AXCPM2gM"},
		{" https://pixeldra.in/u/AXCPM2gM ", "AXCPM2gM"},
		{"https://PIXELDRAIN.COM/u/AXCPM2gM", "AXCPM2gM"},
		{"https://pixeldrain.com/api/file/AXCPM2gM?download", "AXCPM2gM"},
		{"https://cdn27.pixeldrain.eu.cc/api/file/AXCPM2gM", "AXCPM2gM"},
		{"https://cdn.pixeldrain.eu.cc/AXCPM2gM", "AXCPM2gM"},
		{"https://pixeldrain.com/api/file/AXCPM2gM/thumbnail", ""},
		{"https://pixeldrain.com/AXCPM2gM", ""},
		{"https://pixeldrain.com/l/ezRuCtHM", ""},
		{"https://pixeldrain.com/u/bad.id", ""},
		{"https://pixeldrain.com.evil.test/u/AXCPM2gM", ""},
		{"https://notpixeldrain.com/u/AXCPM2gM", ""},
		{"https://pixeldrain.xyz/u/AXCPM2gM", ""},
		{"ftp://pixeldrain.com/u/AXCPM2gM", ""},
		{"AXCPM2gM", ""},
	} {
		if got := FileID(tc.raw); got != tc.want {
			t.Errorf("FileID(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestListID(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		id   string
		item int
	}{
		{"https://pixeldrain.com/l/ezRuCtHM", "ezRuCtHM", -1},
		{"https://pixeldra.in/l/ezRuCtHM/", "ezRuCtHM", -1},
		{"https://pixeldrain.com/api/list/ezRuCtHM", "ezRuCtHM", -1},
		{"https://pixeldrain.com/l/ezRuCtHM#item=2", "ezRuCtHM", 2},
		{"https://pixeldrain.com/l/ezRuCtHM#item=0", "ezRuCtHM", 0},
		{"https://pixeldrain.com/l/ezRuCtHM#item=-1", "ezRuCtHM", -1},
		{"https://pixeldrain.com/l/ezRuCtHM#item=x", "ezRuCtHM", -1},
		{"https://pixeldrain.com/u/ezRuCtHM", "", -1},
		{"https://cdn18.pixeldrain.eu.cc/api/list/ezRuCtHM", "", -1},
		{"https://example.com/l/ezRuCtHM", "", -1},
	} {
		id, item := ListID(tc.raw)
		if id != tc.id || item != tc.item {
			t.Errorf("ListID(%q) = %q, %d, want %q, %d", tc.raw, id, item, tc.id, tc.item)
		}
	}
}

func TestMirrorsWrapFromRandomStart(t *testing.T) {
	pinStart(t, 32)
	got := mirrors(3)
	if len(got) != 3 || got[0] != 50 || got[1] != 18 || got[2] != 19 {
		t.Fatalf("mirrors = %v, want [50 18 19]", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func respond(status int, body string, header http.Header) *http.Response {
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func pinStart(t *testing.T, start int) {
	t.Helper()
	prev := randIntN
	randIntN = func(int) int { return start }
	t.Cleanup(func() { randIntN = prev })
}

// fakeHosts answers each request by its host and records the URLs asked.
func fakeHosts(t *testing.T, answers map[string]func(*http.Request) (*http.Response, error)) (*http.Client, *[]string) {
	t.Helper()
	var asked []string
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.String())
		if r.Host != "" && r.Host != r.URL.Host {
			t.Errorf("request to %s carries Host %q", r.URL, r.Host)
		}
		answer, ok := answers[r.URL.Host]
		if !ok {
			t.Fatalf("unexpected request to %s", r.URL)
		}
		return answer(r)
	})}, &asked
}

func status(code int) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) { return respond(code, `{"success":false}`, nil), nil }
}

func get(t *testing.T, ctx context.Context, rawURL string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Referer", "https://tracker.test/")
	return req
}

func TestDoMovesToTheNextMirrorWhenOneRefuses(t *testing.T) {
	pinStart(t, 0)
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": status(http.StatusTooManyRequests),
		"cdn19.pixeldrain.eu.cc": func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") },
		"cdn20.pixeldrain.eu.cc": func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Referer") != "https://tracker.test/" {
				t.Errorf("mirror request lost the caller's headers: %v", r.Header)
			}
			h := http.Header{"Content-Disposition": {`inline; filename="song.flac"`}}
			return respond(http.StatusOK, "audio", h), nil
		},
	})
	resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/api/file/AXCPM2gM"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "audio" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	want := []string{
		"https://cdn18.pixeldrain.eu.cc/api/file/AXCPM2gM",
		"https://cdn19.pixeldrain.eu.cc/api/file/AXCPM2gM",
		"https://cdn20.pixeldrain.eu.cc/api/file/AXCPM2gM",
	}
	if strings.Join(*asked, " ") != strings.Join(want, " ") {
		t.Fatalf("asked %v, want %v", *asked, want)
	}
}

func TestDoEndsAtPixeldrainWhenMirrorsFail(t *testing.T) {
	pinStart(t, 5)
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn23.pixeldrain.eu.cc": status(http.StatusBadGateway),
		"cdn24.pixeldrain.eu.cc": status(http.StatusForbidden),
		"cdn25.pixeldrain.eu.cc": status(http.StatusServiceUnavailable),
		"pixeldrain.com":         func(*http.Request) (*http.Response, error) { return respond(http.StatusOK, "audio", nil), nil },
	})
	resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(*asked) != mirrorTries+1 || (*asked)[mirrorTries] != "https://pixeldrain.com/api/file/AXCPM2gM" {
		t.Fatalf("asked %v, want %d mirrors then pixeldrain", *asked, mirrorTries)
	}
}

func TestDoTakesAMirrorNotFoundToPixeldrain(t *testing.T) {
	pinStart(t, 0)
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": status(http.StatusNotFound),
		"pixeldrain.com":         status(http.StatusNotFound),
	})
	resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want pixeldrain's 404 for the caller's check", resp.StatusCode)
	}
	if len(*asked) != 2 {
		t.Fatalf("asked %v, want one mirror then pixeldrain", *asked)
	}
}

func TestDoStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client, asked := fakeHosts(t, nil)
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		*asked = append(*asked, r.URL.String())
		cancel()
		return nil, r.Context().Err()
	})
	if _, err := Do(client, get(t, ctx, "https://pixeldrain.com/u/AXCPM2gM")); err == nil {
		t.Fatal("expected an error")
	}
	if len(*asked) != 1 {
		t.Fatalf("asked %v after the context ended", *asked)
	}
}

func TestDoPassesOtherURLsThrough(t *testing.T) {
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"files.test": status(http.StatusTeapot),
	})
	resp, err := Do(client, get(t, context.Background(), "https://files.test/song.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot || len(*asked) != 1 {
		t.Fatalf("got %d after %v", resp.StatusCode, *asked)
	}
}

func TestGetList(t *testing.T) {
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"pixeldrain.com": func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/list/missing" {
				return status(http.StatusNotFound)(r)
			}
			return respond(http.StatusOK, `{"success":true,"id":"ezRuCtHM","title":" Demos ","files":[
				{"id":"a1","name":"one.mp3","size":3},
				{"id":"../x","name":"bad.mp3"},
				{"id":"b2","name":" two.flac ","size":4}]}`, nil), nil
		},
	})
	list, err := GetList(context.Background(), client, "ezRuCtHM")
	if err != nil {
		t.Fatal(err)
	}
	if (*asked)[0] != "https://pixeldrain.com/api/list/ezRuCtHM" {
		t.Fatalf("asked %v", *asked)
	}
	if list.Title != "Demos" || len(list.Files) != 2 || list.Files[1] != (File{ID: "b2", Name: "two.flac", Size: 4}) {
		t.Fatalf("list = %+v", list)
	}
	if _, err := GetList(context.Background(), client, "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing list: %v", err)
	}
}
