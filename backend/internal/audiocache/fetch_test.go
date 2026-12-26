package audiocache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tap is an upstream answer that arrives when the test lets it.
type tap struct {
	ctx    context.Context
	chunks chan []byte
	rest   []byte
	closed atomic.Bool
}

func (r *tap) Read(p []byte) (int, error) {
	if len(r.rest) == 0 {
		select {
		case b, ok := <-r.chunks:
			if !ok {
				return 0, io.EOF
			}
			r.rest = b
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

func (r *tap) Close() error { r.closed.Store(true); return nil }

// upstream counts the requests for a segment and hands out its taps.
type upstream struct {
	requests atomic.Int32
	taps     chan *tap
	header   http.Header
	size     int64
}

func newUpstream(size int) *upstream {
	return &upstream{taps: make(chan *tap, 100), size: int64(size), header: http.Header{"Content-Type": {"audio/mp4"}}}
}

func (u *upstream) get(ctx context.Context) (*http.Response, error) {
	u.requests.Add(1)
	r := &tap{ctx: ctx, chunks: make(chan []byte, 10)}
	u.taps <- r
	return &http.Response{StatusCode: 200, ContentLength: u.size, Header: u.header, Body: r}, nil
}

func TestOneRequestForManyListeners(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	up := newUpstream(segmentSize)
	k := Key{"ann", "1", "0"}
	first, cancelFirst := context.WithCancel(context.Background())
	a, _, err := c.Fetch(first, k, up.get)
	if err != nil {
		t.Fatal(err)
	}
	r := <-up.taps
	r.chunks <- content(k)[:100]
	head := make([]byte, 100)
	if _, err := io.ReadFull(a, head); err != nil || !bytes.Equal(head, content(k)[:100]) {
		t.Fatalf("the first listener waits for the whole segment: %v", err)
	}

	var others sync.WaitGroup
	for i := range 8 {
		others.Add(1)
		audio, _, err := c.Fetch(context.Background(), Key{fmt.Sprint("user", i), "1", "0"}, up.get)
		if err != nil || audio == nil {
			t.Fatalf("listener %d: %v", i, err)
		}
		go func() {
			defer others.Done()
			defer audio.Close()
			if got, err := io.ReadAll(audio); err != nil || !bytes.Equal(got, content(k)) {
				t.Errorf("listener %d got %d bytes, err %v", i, len(got), err)
			}
		}()
	}
	// The one who started it leaves half-way.
	cancelFirst()
	if _, err := io.ReadAll(a); !errors.Is(err, context.Canceled) {
		t.Errorf("the first listener read on: %v", err)
	}
	a.Close()
	r.chunks <- content(k)[100:]
	others.Wait()
	settle(t, c)
	if got := up.requests.Load(); got != 1 {
		t.Errorf("%d upstream requests for one segment", got)
	}
	if play(t, c, k) {
		t.Error("the segment wasn't kept")
	}
}

func TestNothingDownloadsForNobody(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	k := Key{"ann", "1", "0"}
	for _, before := range []bool{true, false} {
		up := newUpstream(segmentSize)
		get := up.get
		if before {
			// They leave before TIDAL has answered.
			get = func(ctx context.Context) (*http.Response, error) {
				up.taps <- &tap{ctx: ctx}
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if audio, _, err := c.Fetch(ctx, k, get); err == nil {
				_, _ = io.ReadAll(audio)
				audio.Close()
			}
		}()
		r := <-up.taps
		if !before {
			r.chunks <- content(k)[:100]
		}
		cancel()
		<-done
		select {
		case <-r.ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the download goes on")
		}
		settle(t, c)
	}
	if _, files := diskUse(c.dir); files != 0 {
		t.Errorf("%d files of a segment that never arrived", files)
	}
	if !play(t, c, k) {
		t.Error("played a segment that never arrived")
	}
}

// Only a whole answer of audio is kept. Everything else reaches the player as
// it came.
func TestWhatIsNotKept(t *testing.T) {
	body := content(Key{"ann", "1", "0"})
	for name, resp := range map[string]func() *http.Response{
		"refused":       func() *http.Response { return answer(403, "audio/mp4", body) },
		"not found":     func() *http.Response { return answer(404, "audio/mp4", body) },
		"server error":  func() *http.Response { return answer(500, "audio/mp4", body) },
		"range":         func() *http.Response { return answer(206, "audio/mp4", body) },
		"html":          func() *http.Response { return answer(200, "text/html", body) },
		"playlist":      func() *http.Response { return answer(200, "application/vnd.apple.mpegurl", body) },
		"no type":       func() *http.Response { return answer(200, "", body) },
		"empty":         func() *http.Response { return answer(200, "audio/mp4", nil) },
		"too large":     func() *http.Response { return answer(200, "audio/mp4", make([]byte, maxSegment+1)) },
		"unknown size":  func() *http.Response { r := answer(200, "audio/mp4", body); r.ContentLength = -1; return r },
		"kept (sanity)": func() *http.Response { return answer(200, "audio/mp4; charset=binary", body) },
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newCache(t, 1<<30)
			c.maxMemory *= 2
			want := resp()
			wantBody, _ := io.ReadAll(want.Body)
			audio, got, err := c.Fetch(context.Background(), Key{"ann", "1", "0"}, func(context.Context) (*http.Response, error) { return resp(), nil })
			if err != nil {
				t.Fatal(err)
			}
			keep := name == "kept (sanity)"
			if (audio != nil) != keep {
				t.Fatalf("treated as a segment to keep: %v", audio != nil)
			}
			if keep {
				audio.Close()
			} else {
				gotBody, err := io.ReadAll(got.Body)
				got.Body.Close()
				if err != nil || got.StatusCode != want.StatusCode || got.ContentLength != want.ContentLength || !bytes.Equal(gotBody, wantBody) {
					t.Errorf("answer changed: status %d, %d bytes, err %v", got.StatusCode, len(gotBody), err)
				}
			}
			settle(t, c)
			if _, files := diskUse(c.dir); files > 0 != keep {
				t.Errorf("%d files on disk", files)
			}
		})
	}
}

func TestSegmentThatBreaksOffIsNotKept(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	k := Key{"ann", "1", "0"}
	up := newUpstream(segmentSize)
	audio, _, err := c.Fetch(context.Background(), k, up.get)
	if err != nil {
		t.Fatal(err)
	}
	r := <-up.taps
	r.chunks <- content(k)[:segmentSize/2]
	close(r.chunks)
	if got, err := io.ReadAll(audio); !errors.Is(err, io.ErrUnexpectedEOF) || len(got) != segmentSize/2 {
		t.Errorf("read %d bytes, err %v", len(got), err)
	}
	audio.Close()
	settle(t, c)
	if !play(t, c, k) {
		t.Error("played half a segment")
	}
}

func TestFailedRequestIsReported(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	_, _, err := c.Fetch(context.Background(), Key{"ann", "1", "0"}, func(context.Context) (*http.Response, error) { return nil, errUpstream })
	if !errors.Is(err, errUpstream) {
		t.Errorf("err = %v", err)
	}
	_, _, err = c.Fetch(context.Background(), Key{"ann", "1", "0"}, func(context.Context) (*http.Response, error) { panic("boom") })
	if err == nil {
		t.Error("a panic went unnoticed")
	}
	settle(t, c)
}

// An answer that is passed on stops with the listener who took it, also while
// it waits for TIDAL.
func TestRelayedAnswerStopsWithItsListener(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	up := newUpstream(-1)
	ctx, cancel := context.WithCancel(context.Background())
	_, resp, err := c.Fetch(ctx, Key{"ann", "1", "0"}, up.get)
	if err != nil || resp == nil {
		t.Fatalf("resp %v, err %v", resp, err)
	}
	cancel()
	done := make(chan error, 1)
	go func() { _, err := io.ReadAll(resp.Body); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for TIDAL")
	}
	resp.Body.Close()
	settle(t, c)
}

func TestMemoryIsBounded(t *testing.T) {
	c, _ := newCache(t, 1<<30)
	c.maxMemory = 16 * segmentSize
	up := newUpstream(segmentSize)
	type listener struct {
		user  string
		audio *Audio
		resp  *http.Response
		tap   *tap
		k     Key
	}
	var all []listener
	kept := map[string]int{}
	for i := range 6 {
		user := fmt.Sprint("user", i)
		for s := range 10 {
			k := Key{user, user, fmt.Sprint(s)}
			audio, resp, err := c.Fetch(context.Background(), k, up.get)
			if err != nil {
				t.Fatal(err)
			}
			if audio != nil {
				kept[user]++
			}
			all = append(all, listener{user, audio, resp, <-up.taps, k})
			if c.memory > c.maxMemory {
				t.Fatalf("%d bytes in memory, allowed %d", c.memory, c.maxMemory)
			}
		}
	}
	// A quarter each, for four of the six. The rest plays all the same.
	if kept["user0"] != 4 || kept["user3"] != 4 || kept["user4"] != 0 {
		t.Errorf("held in memory by user: %v", kept)
	}
	for _, l := range all {
		l.tap.chunks <- content(l.k)
		close(l.tap.chunks)
		body := io.Reader(l.audio)
		if l.audio == nil {
			body = l.resp.Body
		}
		if got, err := io.ReadAll(body); err != nil || !bytes.Equal(got, content(l.k)) {
			t.Fatalf("%v: %d bytes, err %v", l.k, len(got), err)
		}
		if l.audio == nil {
			l.resp.Body.Close()
		} else {
			l.audio.Close()
		}
	}
	settle(t, c)
}
