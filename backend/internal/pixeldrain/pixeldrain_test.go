package pixeldrain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestFileID(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"https://pixeldrain.com/u/AXCPM2gM", "AXCPM2gM"},
		{"https://www.pixeldrain.com/u/AXCPM2gM/", "AXCPM2gM"},
		{"http://pixeldrain.net/u/AXCPM2gM?embed", "AXCPM2gM"},
		{" https://pixeldra.in/u/AXCPM2gM ", "AXCPM2gM"},
		{"https://pixeldrain.dev/u/AXCPM2gM", "AXCPM2gM"},
		{"https://PIXELDRAIN.COM/u/AXCPM2gM", "AXCPM2gM"},
		{"https://pixeldrain.com./u/AXCPM2gM", "AXCPM2gM"},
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

func TestIsDirect(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://pixeldrain.com/api/file/AXCPM2gM":         true,
		"https://cdn20.pixeldrain.eu.cc/api/file/AXCPM2gM": true,
		"https://cdn.pixeldrain.eu.cc/AXCPM2gM":            false,
		"https://pixeldrain.eu.cc/AXCPM2gM":                false,
		"https://pixeldrain.dev/api/file/AXCPM2gM":         true,
		"https://pixeldrain.com/u/AXCPM2gM":                false,
		"https://pixeldrain.com/l/ezRuCtHM":                false,
		"https://files.test/api/file/AXCPM2gM":             false,
		"":                                                 false,
	} {
		if got := IsDirect(raw); got != want {
			t.Errorf("IsDirect(%q) = %v", raw, got)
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
		{"https://pixeldrain.dev/l/ezRuCtHM#item=1", "ezRuCtHM", 1},
		{"https://pixeldrain.com/api/list/ezRuCtHM", "ezRuCtHM", -1},
		{"https://pixeldrain.com/l/ezRuCtHM#item=2", "ezRuCtHM", 2},
		{"https://pixeldrain.com/l/ezRuCtHM#item=0", "ezRuCtHM", 0},
		{"https://pixeldrain.com/l/ezRuCtHM#item=-1", "ezRuCtHM", -1},
		{"https://pixeldrain.com/l/ezRuCtHM#item=x", "ezRuCtHM", -1},
		{"https://pixeldrain.com/l/ezRuCtHM#item=+2", "ezRuCtHM", -1},
		{"https://pixeldrain.com/l/ezRuCtHM#item=2abc", "ezRuCtHM", 2},
		{"https://pixeldrain.com/l/ezRuCtHM#view&item=3", "ezRuCtHM", 3},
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

// pinStart fixes the first mirror tried and starts the test with the mirrors
// not paused.
func pinStart(t *testing.T, start int) {
	t.Helper()
	prev := randIntN
	randIntN = func(int) int { return start }
	unpauseMirrors()
	t.Cleanup(func() {
		randIntN = prev
		unpauseMirrors()
	})
}

func unpauseMirrors() {
	mirrorsDown.Lock()
	mirrorsDown.until = time.Time{}
	mirrorsDown.Unlock()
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
			return respond(http.StatusOK, `{"success":true,"id":"ezRuCtHM","title":"Demos","files":[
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
	if len(list.Files) != 2 || list.Files[1] != (File{Index: 2, ID: "b2", Name: "two.flac"}) {
		t.Fatalf("list = %+v", list)
	}
	if _, err := GetList(context.Background(), client, "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing list: %v", err)
	}
}

func file(*http.Request) (*http.Response, error) {
	h := http.Header{"Content-Disposition": {`inline; filename="song.flac"`}}
	return respond(http.StatusOK, "audio", h), nil
}

func TestDoSkipsAMirrorAnswerThatIsNotAFile(t *testing.T) {
	pinStart(t, 0)
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": func(*http.Request) (*http.Response, error) {
			return respond(http.StatusOK, "<html>parked</html>", http.Header{"Content-Type": {"text/html"}}), nil
		},
		"cdn19.pixeldrain.eu.cc": file,
	})
	resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(*asked) != 2 || resp.Header.Get("Content-Disposition") == "" {
		t.Fatalf("asked %v, got %v", *asked, resp.Header)
	}
}

func TestDoSortsMirrorRefusalsFromFileErrors(t *testing.T) {
	for _, tc := range []struct {
		code       int
		nextMirror bool
	}{
		{http.StatusForbidden, true},
		{http.StatusRequestTimeout, true},
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadRequest, false},
		{http.StatusGone, false},
		{http.StatusUnavailableForLegalReasons, false},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			pinStart(t, 0)
			client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
				"cdn18.pixeldrain.eu.cc": status(tc.code),
				"cdn19.pixeldrain.eu.cc": file,
				"pixeldrain.com":         file,
			})
			resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			next := "https://pixeldrain.com/api/file/AXCPM2gM"
			if tc.nextMirror {
				next = "https://cdn19.pixeldrain.eu.cc/api/file/AXCPM2gM"
			}
			if len(*asked) != 2 || (*asked)[1] != next {
				t.Fatalf("asked %v, want %s second", *asked, next)
			}
		})
	}
}

// toServer sends every request to srv, naming the host it was meant for in
// X-Host, so a real server stands in for the mirrors.
func toServer(srv *httptest.Server) *http.Client {
	target, _ := url.Parse(srv.URL)
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		out := r.Clone(r.Context())
		out.Header.Set("X-Host", r.URL.Host)
		out.URL.Scheme, out.URL.Host, out.Host = target.Scheme, target.Host, ""
		return http.DefaultTransport.RoundTrip(out)
	})}
}

func TestDoGivesUpOnASilentMirrorButNotOnASlowBody(t *testing.T) {
	pinStart(t, 0)
	prev := mirrorHeaderTimeout
	mirrorHeaderTimeout = 50 * time.Millisecond
	t.Cleanup(func() { mirrorHeaderTimeout = prev })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Host") {
		case "cdn18.pixeldrain.eu.cc":
			<-r.Context().Done() // never answers
		case "cdn19.pixeldrain.eu.cc":
			w.Header().Set("Content-Disposition", `inline; filename="song.flac"`)
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			time.Sleep(4 * mirrorHeaderTimeout)
			_, _ = w.Write([]byte("audio"))
		default:
			t.Errorf("unexpected request to %s", r.Header.Get("X-Host"))
		}
	}))
	defer srv.Close()
	resp, err := Do(toServer(srv), get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "audio" {
		t.Fatalf("body %q, %v", body, err)
	}
	if host := resp.Request.Header.Get("X-Host"); host != "cdn19.pixeldrain.eu.cc" {
		t.Fatalf("served by %s", host)
	}
}

func TestDoKeepsCredentialsFromTheMirrors(t *testing.T) {
	pinStart(t, 0)
	client, _ := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": func(r *http.Request) (*http.Response, error) {
			for _, h := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
				if r.Header.Get(h) != "" {
					t.Errorf("%s reached the mirror", h)
				}
			}
			return file(r)
		},
	})
	req := get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Proxy-Authorization", "Basic secret")
	resp, err := Do(client, req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if req.Header.Get("Cookie") == "" {
		t.Fatal("the caller's request lost its own headers")
	}
}

func TestDoSendsOtherMethodsAsIs(t *testing.T) {
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"pixeldrain.com": status(http.StatusOK),
	})
	req, _ := http.NewRequest(http.MethodHead, "https://pixeldrain.com/u/AXCPM2gM", nil)
	resp, err := Do(client, req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(*asked) != 1 || (*asked)[0] != "https://pixeldrain.com/u/AXCPM2gM" {
		t.Fatalf("asked %v", *asked)
	}
}

func TestDoReturnsPixeldrainsErrorWhenEverythingFails(t *testing.T) {
	pinStart(t, 0)
	down := func(r *http.Request) (*http.Response, error) { return nil, errors.New(r.URL.Host + " is down") }
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": down,
		"cdn19.pixeldrain.eu.cc": down,
		"cdn20.pixeldrain.eu.cc": down,
		"pixeldrain.com":         down,
	})
	_, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
	if err == nil || !strings.Contains(err.Error(), "pixeldrain.com is down") || len(*asked) != mirrorTries+1 {
		t.Fatalf("got %v after %v", err, *asked)
	}
	// Pixeldrain failing too puts the fault on our side, not the mirrors'.
	if mirrorsPaused() {
		t.Fatal("mirrors paused though pixeldrain didn't answer either")
	}
}

func TestDoStopsWhenTheContextEndsLaterInTheLoop(t *testing.T) {
	pinStart(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": status(http.StatusServiceUnavailable),
		"cdn19.pixeldrain.eu.cc": func(r *http.Request) (*http.Response, error) {
			cancel()
			return nil, r.Context().Err()
		},
	})
	if _, err := Do(client, get(t, ctx, "https://pixeldrain.com/u/AXCPM2gM")); err == nil {
		t.Fatal("expected an error")
	}
	if len(*asked) != 2 {
		t.Fatalf("asked %v after the context ended", *asked)
	}
}

func TestDoPausesMirrorsWhenNoneAnswers(t *testing.T) {
	pinStart(t, 0)
	prev := mirrorPause
	mirrorPause = 50 * time.Millisecond
	t.Cleanup(func() { mirrorPause = prev })
	down := func(r *http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": down,
		"cdn19.pixeldrain.eu.cc": down,
		"cdn20.pixeldrain.eu.cc": down,
		"pixeldrain.com":         file,
	})
	for i := 0; i < 2; i++ {
		resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	// The second download skips the mirrors that just failed to answer.
	if len(*asked) != mirrorTries+2 || (*asked)[mirrorTries+1] != "https://pixeldrain.com/api/file/AXCPM2gM" {
		t.Fatalf("asked %v", *asked)
	}
	time.Sleep(2 * mirrorPause)
	*asked = nil
	if resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM")); err == nil {
		resp.Body.Close()
	}
	if len(*asked) == 0 || !strings.HasPrefix((*asked)[0], "https://cdn18.") {
		t.Fatalf("after the pause: asked %v", *asked)
	}
}

func TestDoKeepsMirrorsThatAnswerWithRefusals(t *testing.T) {
	pinStart(t, 0)
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": status(http.StatusServiceUnavailable),
		"cdn19.pixeldrain.eu.cc": status(http.StatusTooManyRequests),
		"cdn20.pixeldrain.eu.cc": func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") },
		"pixeldrain.com":         file,
	})
	for i := 0; i < 2; i++ {
		resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if len(*asked) != 2*(mirrorTries+1) {
		t.Fatalf("asked %v, want the mirrors tried for both downloads", *asked)
	}
}

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error { c.closed = true; return nil }

// A mirror whose headers arrive only as its deadline fires counts as too
// slow: its body would be cut off mid-read by the cancelled context.
func TestDoDropsAMirrorAnswerThatArrivesAsItsDeadlineFires(t *testing.T) {
	pinStart(t, 0)
	prev := mirrorHeaderTimeout
	mirrorHeaderTimeout = 10 * time.Millisecond
	t.Cleanup(func() { mirrorHeaderTimeout = prev })
	late := &closeRecorder{Reader: strings.NewReader("cut off")}
	client, asked := fakeHosts(t, map[string]func(*http.Request) (*http.Response, error){
		"cdn18.pixeldrain.eu.cc": func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			h := http.Header{"Content-Disposition": {`inline; filename="song.flac"`}}
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: late}, nil
		},
		"cdn19.pixeldrain.eu.cc": file,
	})
	resp, err := Do(client, get(t, context.Background(), "https://pixeldrain.com/u/AXCPM2gM"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(*asked) != 2 || !late.closed {
		t.Fatalf("asked %v, late body closed %v", *asked, late.closed)
	}
}
