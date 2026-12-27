package tidal

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPlaylistSizeLimit(t *testing.T) {
	stream, restore := allowLoopbackMedia()
	defer restore()
	const prefix = "#EXTM3U\n#"
	const suffix = "\n#EXTINF:4,\none.aac\n"
	full := prefix + strings.Repeat("x", (4<<20)-len(prefix)-len(suffix)) + suffix
	for _, extra := range []string{"", "\n"} {
		srv := hifiMediaServer(t, full+extra, map[string]hifiMediaFile{
			"/media/one.aac": {"audio/mp4", []byte("one")},
		})
		c := NewClient(Config{HifiAPIURL: srv.URL, MediaClient: stream})
		for _, path := range []string{"proxy", "download"} {
			var resp *http.Response
			var err error
			if path == "proxy" {
				resp, err = c.HLSResponse(t.Context(), "123", nil, func(u string) string { return u })
			} else {
				resp, err = c.FileResponse(t.Context(), "123", nil)
			}
			if resp != nil {
				readMediaBody(t, resp)
				resp.Body.Close()
			}
			if extra == "" && err != nil {
				t.Errorf("%s refused a playlist at the limit: %v", path, err)
			}
			if extra != "" && (err == nil || !strings.Contains(err.Error(), "playlist") || resp != nil) {
				t.Errorf("%s should reject an oversized playlist, got %v", path, err)
			}
		}
	}
}

func TestPlaylistRedirects(t *testing.T) {
	stream, restore := allowLoopbackMedia()
	defer restore()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old/start.m3u8":
			http.Redirect(w, r, "/master/list.m3u8", http.StatusFound)
		case "/master/list.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000\nvariant.m3u8\n")
		case "/master/variant.m3u8":
			http.Redirect(w, r, "/media/main.m3u8", http.StatusFound)
		case "/media/main.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\none.m4s\n")
		case "/media/init.mp4":
			io.WriteString(w, "init")
		case "/media/one.m4s":
			io.WriteString(w, "one")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	start := srv.URL + "/old/start.m3u8"
	c := NewClient(Config{HifiAPIURL: srv.URL, MediaClient: stream})
	c.storeCachedStream(c.cacheKey("123"), cachedStream{URL: start}, streamCacheTTL, time.Now())
	ctx := t.Context()
	t.Run("proxy", func(t *testing.T) {
		resp, err := c.HLSProxyResponse(ctx, srv.URL+"/master/variant.m3u8", nil, func(u string) string { return u })
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body := string(readMediaBody(t, resp))
		if !strings.Contains(body, srv.URL+"/media/init.mp4") || !strings.Contains(body, srv.URL+"/media/one.m4s") {
			t.Errorf("rewritten variant = %s", body)
		}
	})
	t.Run("named proxy", func(t *testing.T) {
		var name string
		resp, err := c.NamedHLSResponse(ctx, "123", nil, HLSLinks{Named: func(s string) string { name = s; return s }})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		entry, ok := c.names.entry("123", name)
		if !ok || entry.url != srv.URL+"/master/variant.m3u8" || entry.variant == "" {
			t.Errorf("named variant = %+v", entry)
		}
	})
	t.Run("download", func(t *testing.T) {
		resp, err := c.FileResponse(ctx, "123", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if got := string(readMediaBody(t, resp)); got != "initone" {
			t.Errorf("assembled bytes = %q", got)
		}
	})
}

func TestPlaylistBandwidthUsesExactAttribute(t *testing.T) {
	playlist, err := parseHLSPlaylist("#EXTM3U\n#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=500,BANDWIDTH=2000\nhigh\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nlow\n")
	if err != nil {
		t.Fatal(err)
	}
	if best := pickBestVariant(playlist.variants); best.uri != "high" || best.bandwidth != 2000 {
		t.Fatalf("picked %+v", best)
	}
}

func TestPlaylistRejectsUnsupportedAssemblyLayouts(t *testing.T) {
	for name, body := range map[string]string{
		"segment ranges": "#EXT-X-BYTERANGE:10@0\nmedia\n#EXT-X-BYTERANGE:10\nmedia",
		"map range":      "#EXT-X-MAP:URI=\"init.mp4\",BYTERANGE=\"10@0\"\nmedia",
		"map change":     "#EXT-X-MAP:URI=\"init.mp4\"\none\n#EXT-X-MAP:URI=\"second.mp4\"\ntwo",
		"late map":       "one\n#EXT-X-MAP:URI=\"init.mp4\"\ntwo",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseHLSPlaylist("#EXTM3U\n" + body + "\n"); err == nil {
				t.Fatal("accepted a playlist that cannot be assembled as whole segments with one init")
			}
		})
	}
}

func TestPlaylistRepeatedInitializationSection(t *testing.T) {
	const key = `#EXT-X-KEY:METHOD=AES-128,URI="first.key",IV=0x00000000000000000000000000000001`
	const section = "\n#EXT-X-MAP:URI=\"init.mp4\"\n"
	for _, tc := range []struct {
		name, first, second string
		wantChange          bool
	}{
		{"same declaration", key, key, false},
		{"both clear", "", "", false},
		{"new URI", key, strings.Replace(key, "first", "second", 1), true},
		{"new IV", key, key[:len(key)-1] + "2", true},
		{"new method", key, strings.Replace(key, "AES-128", "SAMPLE-AES", 1), true},
		{"key removed", key, "#EXT-X-KEY:METHOD=NONE", true},
		{"key added", "", key, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "#EXTM3U\n" + tc.first + section + "one.m4s\n" + tc.second + section + "two.m4s\n"
			p, err := parseHLSPlaylist(body)
			if tc.wantChange {
				if err == nil || !strings.Contains(err.Error(), "changing hls initialization") {
					t.Fatalf("expected a change of initialization section, got %v", err)
				}
			} else if err != nil || len(p.segments) != 2 || p.initURI != "init.mp4" {
				t.Fatalf("repeated declaration: %+v, %v", p, err)
			}
		})
	}
}

func TestLateSegmentRefusalKeepsNewStream(t *testing.T) {
	const fresh = "https://media.tidal.com/new.m3u8"
	c := NewClient(Config{HifiAPIURL: "https://hifi.test"})
	key := c.cacheKey("123")
	c.storeCachedStream(key, cachedStream{URL: "https://media.tidal.com/old.m3u8"}, streamCacheTTL, time.Now())
	c.stream = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.URL.Path == "/old.m3u8" {
			io.WriteString(w, "#EXTM3U\n#EXTINF:4,\none.aac\n")
		} else {
			// A second playback has already resolved a new stream.
			c.storeCachedStream(key, cachedStream{URL: fresh}, streamCacheTTL, time.Now())
			w.WriteHeader(http.StatusForbidden)
		}
		return w.Result(), nil
	})}
	resp, err := c.FileResponse(t.Context(), "123", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, ErrRefused) {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if got, ok := c.cachedStreamURL(key, time.Now()); !ok || got.URL != fresh {
		t.Fatalf("fresh stream lost, cache = %+v", got)
	}
}

func TestPlaylistProxyPreservesByteRanges(t *testing.T) {
	stream, restore := allowLoopbackMedia()
	defer restore()
	const media = "#EXTM3U\n#EXT-X-BYTERANGE:10@0\nfile.mp4\n#EXT-X-BYTERANGE:10\nfile.mp4\n"
	srv := hifiMediaServer(t, media, nil)
	c := NewClient(Config{HifiAPIURL: srv.URL, MediaClient: stream})
	links := HLSLinks{
		Named: func(string) string { t.Error("named a ranged segment"); return "" },
		Raw:   func(u string) string { return "proxy/" + u },
	}
	resp, err := c.NamedHLSResponse(t.Context(), "123", nil, links)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	want := strings.ReplaceAll(media, "file.mp4", "proxy/"+srv.URL+"/media/file.mp4")
	if got := string(readMediaBody(t, resp)); got != want {
		t.Errorf("ranged playlist = %q, want %q", got, want)
	}
	resp, err = c.FileResponse(t.Context(), "123", nil)
	if resp != nil {
		resp.Body.Close()
	}
	if resp != nil || err == nil || !strings.Contains(err.Error(), "byte ranges") {
		t.Errorf("download should reject byte ranges before streaming, got %v", err)
	}
}
