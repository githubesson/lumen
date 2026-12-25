package integration

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi/handlers"
	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
)

// ?download=raw, the phone's offline download, is the file as stored: the
// server builds no tagged copy, and a download that was cut off carries on
// where it stopped, but never into another version of the file.
func TestRawDownloadResumesTheStoredFile(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	root := t.TempDir()
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	sessions := auth.NewSessionStore(pool, "session", false, time.Hour)
	token := func(user uuid.UUID) string {
		token, _, err := sessions.Create(ctx, user, httptest.NewRequest(http.MethodGet, "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	viewerToken, otherToken := token(viewer), token(other)
	track := func(name string, data []byte, owner *uuid.UUID) (string, string) {
		id, path := redteamTrack(t, ctx, pool, owner, nil), filepath.Join(root, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		mustExec(t, pool, `UPDATE tracks SET file_path=$2, format='mp3' WHERE id=$1`, id, path)
		return id.String(), path
	}
	random := func(n int) []byte {
		b := make([]byte, n)
		rand.New(rand.NewSource(time.Now().UnixNano())).Read(b)
		return b
	}

	h := &handlers.Tracks{Library: library.NewStore(pool), Ingest: &ingest.Service{
		Roots:  func(context.Context) []string { return []string{root} },
		Logger: slog.New(slog.DiscardHandler),
	}}
	router := chi.NewRouter()
	router.Use(middleware.Authenticate(sessions), middleware.RequireUser)
	router.Get("/tracks/{id}/stream", h.Stream)
	// A real connection, with buffers too small for the rest of a long file.
	server := httptest.NewUnstartedServer(router)
	server.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if tcp, ok := c.(*net.TCPConn); ok && state == http.StateNew {
			_ = tcp.SetWriteBuffer(256 << 10)
		}
	}
	server.Start()
	t.Cleanup(server.Close) // after the bodies get closes
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err == nil {
				_ = c.(*net.TCPConn).SetReadBuffer(256 << 10)
			}
			return c, err
		}}}
	request := func(id, query, token string, have int, validator string) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/tracks/"+id+"/stream"+query, nil)
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
		if have > 0 {
			req.Header.Set("Range", "bytes="+strconv.Itoa(have)+"-")
		}
		if validator != "" {
			req.Header.Set("If-Range", validator)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	get := func(id, token string, have int, validator string) *http.Response {
		t.Helper()
		return request(id, "?download=raw", token, have, validator)
	}

	data := random(2<<20 + 123)
	id, path := track("song.mp3", data, nil)

	t.Run("resumes after every cut", func(t *testing.T) {
		var got []byte
		validator := ""
		for cuts := 0; len(got) < len(data); cuts++ {
			resp := get(id, viewerToken, len(got), validator)
			want := http.StatusPartialContent
			if cuts == 0 {
				want = http.StatusOK
				if resp.ContentLength != int64(len(data)) || resp.Header.Get("Content-Type") != "audio/mpeg" {
					t.Fatalf("headers = %v", resp.Header)
				}
			}
			if resp.StatusCode != want {
				t.Fatalf("request %d = %s, want %d", cuts, resp.Status, want)
			}
			if validator = resp.Header.Get("ETag"); validator == "" {
				t.Fatal("no ETag: the client can't resume")
			}
			part, _ := io.ReadAll(io.LimitReader(resp.Body, 500_000))
			resp.Body.Close()
			got = append(got, part...)
		}
		if !bytes.Equal(got, data) {
			t.Fatal("the pieces don't add up to the stored file")
		}
	})

	// Android's downloader names no version, and a date can't tell two files
	// written in the same second apart. Seeking while playing needs neither.
	t.Run("resumes only from the ETag", func(t *testing.T) {
		stat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		date := stat.ModTime().UTC().Format(http.TimeFormat)
		if got := get(id, viewerToken, 0, "").Header.Get("Last-Modified"); got != "" {
			t.Errorf("Last-Modified = %q: a client may resume from it", got)
		}
		for _, tc := range []struct {
			name, query, validator string
			status                 int
		}{
			{"no validator", "?download=raw", "", http.StatusOK},
			{"date", "?download=raw", date, http.StatusOK},
			{"playback, no validator", "", "", http.StatusPartialContent},
			{"playback, date", "", date, http.StatusPartialContent},
		} {
			want := data
			if tc.status == http.StatusPartialContent {
				want = data[1<<20:]
			}
			resp := request(id, tc.query, viewerToken, 1<<20, tc.validator)
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.status || !bytes.Equal(body, want) {
				t.Errorf("%s: %s, %d bytes, %v; want %d with %d bytes", tc.name, resp.Status, len(body), err, tc.status, len(want))
			}
		}
	})

	t.Run("starts over when the file was replaced", func(t *testing.T) {
		stat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name  string
			data  []byte
			mtime time.Time
		}{
			{"same length, a moment later", random(len(data)), stat.ModTime().Add(time.Millisecond)},
			{"another length, same time", random(len(data) + 1), stat.ModTime()},
			{"same length again, same time", random(len(data) + 1), stat.ModTime()},
		} {
			validator := get(id, viewerToken, 0, "").Header.Get("ETag")
			if err := os.WriteFile(path+".new", tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path+".new", tc.mtime, tc.mtime); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
			resp := get(id, viewerToken, 1<<20, validator)
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, tc.data) {
				t.Fatalf("%s: %s, %d bytes, %v; want the whole new file", tc.name, resp.Status, len(body), err)
			}
		}
	})

	// Tag editors can put the old modification time back.
	for name, moved := range map[string]time.Duration{"new time": time.Second, "old time": 0} {
		t.Run("cuts off when the file is rewritten meanwhile, "+name, func(t *testing.T) {
			id, path := track(name+".mp3", random(8<<20), nil)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			resp := get(id, viewerToken, 0, "")
			if _, err := io.CopyN(io.Discard, resp.Body, 1<<20); err != nil {
				t.Fatal(err)
			}
			rewritten := random(8 << 20)
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(rewritten); err != nil {
				t.Fatal(err)
			}
			f.Close()
			mtime := before.ModTime().Add(moved)
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			if n, err := io.Copy(io.Discard, resp.Body); err == nil {
				t.Fatalf("the response ran to its end (%d more bytes): a mix of two files", n)
			}
			resp = get(id, viewerToken, 1<<20, resp.Header.Get("ETag"))
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, rewritten) {
				t.Fatalf("retry: %s, %d bytes, %v; want the whole rewritten file", resp.Status, len(body), err)
			}
		})
	}

	t.Run("another user's upload", func(t *testing.T) {
		id, _ := track("private.mp3", data, &other)
		if resp := get(id, viewerToken, 0, ""); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("someone else: %s, want 404", resp.Status)
		}
		if resp := get(id, otherToken, 0, ""); resp.StatusCode != http.StatusOK {
			t.Fatalf("its owner: %s", resp.Status)
		}
	})
}
