package handlers

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/audiocache"
	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/models"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const fakeSegments = 3

// fakeTIDAL is hifi-api and TIDAL's media host. It signs addresses anew each
// time a track is resolved, and only accepts signed ones.
type fakeTIDAL struct {
	hifi *httptest.Server

	mu       sync.Mutex
	signed   int
	requests map[string]int
	refuse   bool          // to resolve or serve anything
	status   int           // for segments, instead of 200
	mime     string        // of segments
	hold     chan struct{} // segments wait for it to close
	variant  func(token string) string
}

func newFakeTIDAL(t *testing.T) *fakeTIDAL {
	f := &fakeTIDAL{requests: map[string]int{}, mime: "audio/mp4"}
	f.variant = func(token string) string {
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4?%s\"\n", token)
		for i := range fakeSegments {
			fmt.Fprintf(&b, "#EXTINF:4.0,\n%d.mp4?%s\n", i, token)
		}
		return b.String() + "#EXT-X-ENDLIST\n"
	}
	f.hifi = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if f.refuse {
			http.Error(w, `{"detail":"Not available in your region"}`, http.StatusForbidden)
			return
		}
		if r.URL.Path != "/trackManifests/" {
			f.requests[r.URL.Path]++
			http.NotFound(w, r)
			return
		}
		f.requests["manifest"]++
		f.signed++
		fmt.Fprintf(w, `{"data":{"data":{"attributes":{"trackPresentation":"FULL","formats":["FLAC"],"uri":"https://fake.audio.tidal.com/%s/master.m3u8?token=%d"}}}}`,
			r.URL.Query().Get("id"), f.signed)
	}))
	t.Cleanup(f.hifi.Close)
	return f
}

// RoundTrip is the media host.
func (f *fakeTIDAL) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	if hold := f.hold; hold != nil && strings.HasSuffix(r.URL.Path, ".mp4") {
		f.mu.Unlock()
		<-hold
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	w := httptest.NewRecorder()
	kind, body, status := "segment", []byte(strings.Repeat(r.URL.Path+"\n", 500)), http.StatusOK
	w.Header().Set("Content-Type", f.mime)
	switch filepath.Base(r.URL.Path) {
	case "master.m3u8":
		kind = "master"
		body = []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=900000,CODECS=\"flac\"\nmain.m3u8?" + r.URL.RawQuery + "\n")
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	case "main.m3u8":
		kind = "variant"
		body = []byte(f.variant(r.URL.RawQuery))
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	default:
		if f.status != 0 {
			status = f.status
		}
	}
	f.requests[kind]++
	if r.Header.Get("Range") != "" {
		f.requests["range"]++
	}
	switch {
	case f.refuse || r.URL.Query().Get("token") == "":
		w.WriteHeader(http.StatusForbidden)
	case status != http.StatusOK:
		w.WriteHeader(status)
		_, _ = w.Write(body)
	default:
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}
	resp := w.Result()
	resp.Request = r
	return resp, nil
}

// took returns the requests since the last call.
func (f *fakeTIDAL) took() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := fmt.Sprintf("%d manifest, %d master, %d variant, %d segment",
		f.requests["manifest"], f.requests["master"], f.requests["variant"], f.requests["segment"])
	clear(f.requests)
	return out
}

func (f *fakeTIDAL) peek(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[kind]
}

func (f *fakeTIDAL) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// userSessions signs in anybody whose cookie is a user id.
type userSessions struct{}

func (userSessions) CookieName() string              { return "session" }
func (userSessions) ClearCookie(http.ResponseWriter) {}
func (userSessions) LookupUser(_ context.Context, token string) (auth.SessionInfo, *models.User, error) {
	id, err := uuid.Parse(token)
	if err != nil {
		return auth.SessionInfo{}, nil, errors.New("no session")
	}
	return auth.SessionInfo{UserID: id, ExpiresAt: time.Now().Add(time.Hour)}, &models.User{ID: id}, nil
}

// tidalServer is Lumen with a cache in dir, or without one if that's empty.
type tidalServer struct {
	t       *testing.T
	handler http.Handler
	dir     string
	stop    func()
}

func newTIDALServer(t *testing.T, f *fakeTIDAL, dir string) *tidalServer {
	t.Helper()
	tracks := &Tracks{TIDAL: tidal.NewClient(tidal.Config{
		HifiAPIURL: f.hifi.URL, MediaClient: &http.Client{Transport: f},
	})}
	s := &tidalServer{t: t, dir: dir, stop: func() {}}
	if dir != "" {
		tracks.AudioCache = audiocache.New(audiocache.Config{Dir: dir, MaxBytes: 1 << 30, Secret: []byte("secret")})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); tracks.AudioCache.Run(ctx) }()
		s.stop = sync.OnceFunc(func() { cancel(); <-done })
		t.Cleanup(s.stop)
		s.ready(tracks.AudioCache)
	}
	s.handler = tidalRoutes(tracks)
	return s
}

func tidalRoutes(tracks *Tracks) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Authenticate(userSessions{}))
	r.Get("/api/tracks/{id}/stream", tracks.Stream)
	r.Head("/api/tracks/{id}/stream", tracks.Stream)
	r.Get("/api/tracks/{id}/hls", tracks.TIDALHLS)
	return r
}

// ready waits until the cache has read its folder.
func (s *tidalServer) ready(c *audiocache.Cache) {
	s.t.Helper()
	probe := audiocache.Key{User: "probe", Track: "probe", Segment: "probe"}
	for i := 0; ; i++ {
		probe.Segment = fmt.Sprint(i)
		audio, resp, err := c.Fetch(context.Background(), probe, func(context.Context) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "audio/mp4")
			w.Header().Set("Content-Length", "2") // more than there is, so it isn't kept
			_, _ = w.Write([]byte("x"))
			return w.Result(), nil
		})
		if err != nil {
			s.t.Fatal(err)
		}
		if audio != nil {
			audio.Close()
			return
		}
		resp.Body.Close()
		if i > 5000 {
			s.t.Fatal("the cache never got ready")
		}
		time.Sleep(time.Millisecond)
	}
}

func (s *tidalServer) get(user uuid.UUID, target string, headers ...string) *httptest.ResponseRecorder {
	s.t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if user != uuid.Nil {
		r.AddCookie(&http.Cookie{Name: "session", Value: user.String()})
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	return w
}

var playlistEntry = regexp.MustCompile(`/api/tracks/[^\s"]+`)

// segments goes through a track's playlists, as a player does, and returns
// what the last one points at.
func (s *tidalServer) segments(user uuid.UUID, track string) []string {
	s.t.Helper()
	next := "/api/tracks/tidal:" + track + "/stream"
	for {
		w := s.get(user, next)
		if w.Code != http.StatusOK {
			s.t.Fatalf("%s: status %d, %q", next, w.Code, w.Body)
		}
		urls := playlistEntry.FindAllString(w.Body.String(), -1)
		if len(urls) != 1 {
			return urls
		}
		next = urls[0]
	}
}

// play plays a whole track, checks what it hears, and returns the segments'
// answers.
func (s *tidalServer) play(user uuid.UUID, track string) (urls []string, answers []*httptest.ResponseRecorder) {
	s.t.Helper()
	urls = s.segments(user, track)
	if len(urls) != fakeSegments+1 {
		s.t.Fatalf("the playlist has %d entries, want %d", len(urls), fakeSegments+1)
	}
	for i, u := range urls {
		file := "init.mp4"
		if i > 0 {
			file = fmt.Sprint(i-1, ".mp4")
		}
		w := s.get(user, u)
		if want := strings.Repeat("/"+track+"/"+file+"\n", 500); w.Code != http.StatusOK || w.Body.String() != want {
			s.t.Fatalf("entry %d of track %s: status %d, %d bytes that aren't its audio", i, track, w.Code, w.Body.Len())
		}
		answers = append(answers, w)
	}
	return urls, answers
}

// files waits for want files in the cache.
func (s *tidalServer) files(want int) {
	s.t.Helper()
	got := 0
	for range 200 {
		got = 0
		_ = filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && !strings.HasPrefix(d.Name(), "tmp-") {
				got++
			}
			return nil
		})
		if got == want {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got != want {
		s.t.Errorf("%d files in the cache, want %d", got, want)
	}
}

func (f *fakeTIDAL) expect(t *testing.T, what, want string) {
	t.Helper()
	if got := f.took(); got != want {
		t.Errorf("%s took %s from TIDAL, want %s", what, got, want)
	}
}

func cacheDir(t *testing.T) string { return filepath.Join(t.TempDir(), "tidal-audio") }

func TestTIDALAudioIsFetchedOnce(t *testing.T) {
	f := newFakeTIDAL(t)
	s := newTIDALServer(t, f, cacheDir(t))
	ann, bob := uuid.New(), uuid.New()

	urls, answers := s.play(ann, "1")
	f.expect(t, "the first play", "1 manifest, 1 master, 1 variant, 4 segment")
	s.files(4)
	for _, w := range answers {
		if got := w.Header().Get("Cache-Control"); got != "private, max-age=0" {
			t.Errorf("Cache-Control = %q", got)
		}
		if w.Header().Get("Content-Type") != "audio/mp4" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("headers = %v", w.Header())
		}
	}

	again, _ := s.play(ann, "1")
	// As many playlists as ever: TIDAL is asked each time.
	f.expect(t, "playing again", "0 manifest, 1 master, 1 variant, 0 segment")
	if strings.Join(again, " ") != strings.Join(urls, " ") {
		t.Error("the segments moved, so a browser can't tell it has them")
	}
	s.play(bob, "1")
	f.expect(t, "a second listener", "0 manifest, 1 master, 1 variant, 0 segment")

	for i, u := range again {
		if w := s.get(ann, u, "If-None-Match", answers[i].Header().Get("ETag")); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
			t.Errorf("entry %d the browser has: status %d, %d bytes", i, w.Code, w.Body.Len())
		}
		if w := s.get(ann, u, "Range", "bytes=2-5"); w.Code != http.StatusPartialContent || w.Body.String() != answers[i].Body.String()[2:6] {
			t.Errorf("range of entry %d: status %d, %q", i, w.Code, w.Body)
		}
	}
	f.expect(t, "a browser asking again", "0 manifest, 0 master, 0 variant, 0 segment")
	s.files(4)
}

// The player may hold a playlist through a restart, which forgets all of them.
func TestTIDALEntryAfterARestart(t *testing.T) {
	f := newFakeTIDAL(t)
	s := newTIDALServer(t, f, cacheDir(t))
	ann := uuid.New()
	urls, answers := s.play(ann, "1")
	s.files(4)
	s.stop()
	f.took()

	s = newTIDALServer(t, f, s.dir)
	for i, u := range urls {
		if w := s.get(ann, u); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), answers[i].Body.Bytes()) {
			t.Fatalf("entry %d after a restart: status %d", i, w.Code)
		}
	}
	f.expect(t, "playing on after a restart", "1 manifest, 1 master, 1 variant, 0 segment")
}

func TestClientsDontDecideWhatIsKept(t *testing.T) {
	f := newFakeTIDAL(t)
	s := newTIDALServer(t, f, cacheDir(t))
	ann := uuid.New()
	urls, _ := s.play(ann, "1")
	s.segments(ann, "2") // both tracks are known
	s.files(4)
	f.took()

	// Old clients still hold addresses. They work, whatever is in them, and
	// neither fill the cache nor read it.
	raw := func(track, address string) string {
		return "/api/tracks/tidal:" + track + "/hls?u=" + base64.RawURLEncoding.EncodeToString([]byte(address))
	}
	for i, address := range []string{
		"https://fake.audio.tidal.com/1/0.mp4?token=1",
		"https://fake.audio.tidal.com/1/0.mp4?token=1&more=1",
		"https://fake.audio.tidal.com/9/made-up.mp4?token=1",
	} {
		u, _ := url.Parse(address)
		w := s.get(ann, raw("2", address))
		if want := strings.Repeat(u.Path+"\n", 500); w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("address %d: status %d, %d bytes", i, w.Code, w.Body.Len())
		}
	}
	f.expect(t, "addresses", "0 manifest, 0 master, 0 variant, 3 segment")
	if w := s.get(ann, raw("1", "https://example.com/1/0.mp4")); w.Code != http.StatusBadGateway {
		t.Errorf("an address elsewhere: status %d", w.Code)
	}

	// Names are only good in the track they came with.
	name := strings.TrimPrefix(urls[1], "/api/tracks/tidal:1/hls")
	if name == urls[1] {
		t.Fatalf("unexpected URL %s", urls[1])
	}
	for _, u := range []string{
		"/api/tracks/tidal:2/hls" + name,
		"/api/tracks/tidal:1/hls?s=made-up",
		"/api/tracks/tidal:1/hls?s=..%2F..%2Fetc%2Fpasswd",
		"/api/tracks/tidal:1/hls?s=" + url.QueryEscape("https://fake.audio.tidal.com/1/0.mp4?token=1"),
	} {
		if w := s.get(ann, u); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", u, w.Code)
		}
	}
	// Trying them has TIDAL asked for the playlists once in a while, not each
	// time.
	f.expect(t, "made-up names", "0 manifest, 2 master, 2 variant, 0 segment")
	if w := s.get(ann, urls[1]+"&more=1&u=x"); w.Code != http.StatusOK {
		t.Errorf("extra query: status %d", w.Code)
	}
	f.expect(t, "an extra query", "0 manifest, 0 master, 0 variant, 0 segment")
	s.files(4)
}

// Playing from disk takes TIDAL's consent, as playing always did.
func TestTIDALStillDecidesWhoPlaysWhat(t *testing.T) {
	f := newFakeTIDAL(t)
	s := newTIDALServer(t, f, cacheDir(t))
	ann := uuid.New()
	urls, _ := s.play(ann, "1")
	s.files(4)

	for i, u := range urls {
		if w := s.get(uuid.Nil, u); w.Code != http.StatusUnauthorized {
			t.Errorf("signed out: status %d for entry %d", w.Code, i)
		}
	}

	f.set(func() { f.refuse = true })
	if w := s.get(ann, "/api/tracks/tidal:1/stream"); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "Not available in your region") {
		t.Errorf("refused track: status %d, %q", w.Code, w.Body)
	}
	for i, u := range urls {
		if w := s.get(ann, u); w.Code == http.StatusOK {
			t.Errorf("entry %d of a refused track plays from disk", i)
		}
	}

	// Nor does anything without TIDAL set up.
	off := &tidalServer{t: t, handler: tidalRoutes(&Tracks{
		AudioCache: audiocache.New(audiocache.Config{Dir: s.dir, MaxBytes: 1 << 30, Secret: []byte("secret")}),
	})}
	for _, target := range append([]string{"/api/tracks/tidal:1/stream"}, urls...) {
		if w := off.get(ann, target); w.Code != http.StatusServiceUnavailable {
			t.Errorf("without TIDAL: status %d for %s", w.Code, target)
		}
	}
}

// TIDAL's media host refusing an address means that a play has expired. It
// has always taken a new one to go on.
func TestRefusedSegmentStartsOver(t *testing.T) {
	f := newFakeTIDAL(t)
	s := newTIDALServer(t, f, cacheDir(t))
	ann := uuid.New()
	urls := s.segments(ann, "1")
	s.get(ann, urls[0])
	s.files(1)
	f.set(func() { f.status = http.StatusForbidden })
	if w := s.get(ann, urls[1]); w.Code != http.StatusForbidden {
		t.Errorf("status %d, want TIDAL's 403", w.Code)
	}
	f.took()
	hold := make(chan struct{})
	f.set(func() { f.hold = hold })
	old := make(chan int)
	go func() { old <- s.get(ann, urls[0]).Code }()
	// That has the server get new playlists in the background. The old address
	// being refused after they came doesn't cost the server those.
	for deadline := time.Now().Add(5 * time.Second); f.peek("variant") == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no new playlists")
		}
	}
	time.Sleep(20 * time.Millisecond)
	close(hold)
	if status := <-old; status != http.StatusForbidden {
		t.Errorf("status %d for what is on disk, want TIDAL's 403", status)
	}
	f.expect(t, "asking after a 403", "1 manifest, 1 master, 1 variant, 1 segment")
	f.set(func() { f.status = 0 })
	s.play(ann, "1")
	f.expect(t, "playing after a 403", "0 manifest, 1 master, 1 variant, 3 segment")
	s.files(4)
}

// Anybody can have the server ask TIDAL for an address it will refuse. That
// has no say in what others hear from disk.
func TestAForeignAddressDoesntStopTheCache(t *testing.T) {
	f := newFakeTIDAL(t)
	s := newTIDALServer(t, f, cacheDir(t))
	ann := uuid.New()
	urls, _ := s.play(ann, "1")
	s.files(4)
	unsigned := base64.RawURLEncoding.EncodeToString([]byte("https://fake.audio.tidal.com/1/0.mp4"))
	if w := s.get(uuid.New(), "/api/tracks/tidal:1/hls?u="+unsigned); w.Code != http.StatusForbidden {
		t.Fatalf("status %d", w.Code)
	}
	f.took()
	for _, u := range urls {
		if w := s.get(ann, u); w.Code != http.StatusOK {
			t.Errorf("status %d", w.Code)
		}
	}
	f.expect(t, "playing after somebody else's 403", "0 manifest, 0 master, 0 variant, 0 segment")
}

func TestOnlyWholeAudioIsKept(t *testing.T) {
	for name, change := range map[string]func(*fakeTIDAL){
		"error": func(f *fakeTIDAL) { f.status = http.StatusInternalServerError },
		"html":  func(f *fakeTIDAL) { f.mime = "text/html" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTIDAL(t)
			change(f)
			s := newTIDALServer(t, f, cacheDir(t))
			ann := uuid.New()
			for _, u := range s.segments(ann, "1") {
				for range 2 {
					w := s.get(ann, u)
					if f.status != 0 && w.Code != f.status || strings.Contains(w.Header().Get("Content-Type"), "html") {
						t.Errorf("status %d, type %q", w.Code, w.Header().Get("Content-Type"))
					}
				}
			}
			f.expect(t, "asking twice", "1 manifest, 1 master, 1 variant, 8 segment")
			s.files(0)
		})
	}
	t.Run("range", func(t *testing.T) {
		f := newFakeTIDAL(t)
		s := newTIDALServer(t, f, cacheDir(t))
		ann := uuid.New()
		w := s.get(ann, s.segments(ann, "1")[1], "Range", "bytes=1-3")
		if w.Code != http.StatusPartialContent || w.Body.String() != "1/0" {
			t.Errorf("status %d, %q", w.Code, w.Body)
		}
		if f.peek("range") != 1 {
			t.Error("TIDAL was asked for the whole segment")
		}
		s.files(0)
	})
}

func TestDownloadsDontUseTheAudioCache(t *testing.T) {
	f := newFakeTIDAL(t)
	s := newTIDALServer(t, f, cacheDir(t))
	ann := uuid.New()
	for _, track := range []string{"1", "2"} { // played before, and not
		if track == "1" {
			s.play(ann, track)
			s.files(4)
		}
		f.took()
		w := s.get(ann, "/api/tracks/tidal:"+track+"/stream?download=1")
		if want := fakeSegments + 1; w.Code != http.StatusOK || strings.Count(w.Body.String(), "/"+track+"/") != want*500 {
			t.Errorf("download of %s: status %d, %d bytes", track, w.Code, w.Body.Len())
		}
		if got := f.took(); !strings.HasSuffix(got, "4 segment") {
			t.Errorf("a download of %s took %s from TIDAL", track, got)
		}
	}
	s.files(4)
}

// Playlists whose entries can't be told apart by name keep addresses, as do
// all of them with the cache off.
func TestPlaylistsWithoutNames(t *testing.T) {
	for name, tc := range map[string]struct {
		off     bool
		variant func(token string) string
	}{
		"cache off": {off: true},
		"byte ranges": {variant: func(token string) string {
			return "#EXTM3U\n#EXTINF:4,\n#EXT-X-BYTERANGE:100@0\nall.mp4?" + token + "\n#EXTINF:4,\n#EXT-X-BYTERANGE:100@100\nall.mp4?" + token + "\n"
		}},
		"encrypted": {variant: func(token string) string {
			return "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key?" + token + "\"\n#EXTINF:4,\n0.mp4?" + token + "\n"
		}},
		"told apart by query": {variant: func(token string) string {
			return "#EXTM3U\n#EXTINF:4,\nget.mp4?n=1&" + token + "\n#EXTINF:4,\nget.mp4?n=2&" + token + "\n"
		}},
		"longer than an hour or so": {variant: func(token string) string {
			var b strings.Builder
			b.WriteString("#EXTM3U\n")
			for i := range 1001 {
				fmt.Fprintf(&b, "#EXTINF:4,\n%d.mp4?%s\n", i, token)
			}
			return b.String()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTIDAL(t)
			if tc.variant != nil {
				f.variant = tc.variant
			}
			dir := cacheDir(t)
			if tc.off {
				dir = ""
			}
			s := newTIDALServer(t, f, dir)
			ann := uuid.New()
			urls := s.segments(ann, "1")
			f.took()
			for _, u := range urls[:2] {
				if !strings.Contains(u, "?u=") {
					t.Fatalf("entry %s", u)
				}
				for range 2 {
					if w := s.get(ann, u); w.Code != http.StatusOK {
						t.Errorf("status %d", w.Code)
					}
				}
			}
			f.expect(t, "asking twice", "0 manifest, 0 master, 0 variant, 4 segment")
			if !tc.off {
				s.files(0)
			}
		})
	}
}
