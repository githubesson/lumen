package tidal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mp4TestBox(kind string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	return append(append(out, kind...), body...)
}

func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

const windowTestRate = 44100

// windowTestInit is an init section whose track counts time in samples.
func windowTestInit() []byte {
	mdhd := mp4TestBox("mdhd", make([]byte, 12), u32(windowTestRate), make([]byte, 8))
	return append(mp4TestBox("ftyp", []byte("iso5")),
		mp4TestBox("moov", mp4TestBox("mvhd", make([]byte, 100)),
			mp4TestBox("trak", mp4TestBox("tkhd", make([]byte, 84)), mp4TestBox("mdia", mdhd)))...)
}

// windowTestSegment is a segment that starts at sample and holds name.
func windowTestSegment(sample uint64, name string) []byte {
	tfdt := mp4TestBox("tfdt", []byte{1, 0, 0, 0}, u64(sample))
	return append(mp4TestBox("moof", mp4TestBox("mfhd", make([]byte, 8)), mp4TestBox("traf", mp4TestBox("tfhd", make([]byte, 8)), tfdt)),
		mp4TestBox("mdat", []byte(name))...)
}

// windowTestTrack is a fake TIDAL track of 4-second segments.
type windowTestTrack struct {
	segments  int
	noMap     bool                  // segments that aren't fragmented MP4
	listed    func(i int) string    // #EXTINF value; default "4.000"
	starts    func(i int) uint64    // the segment's own start, in samples
	encrypted bool                  // AES-128 with the default IV, from media sequence 7
	status    func(name string) int // 0 = serve it
	pause     time.Duration         // before each quarter of a segment
}

func (tr windowTestTrack) serve(t *testing.T) (*Client, func() []string) {
	t.Helper()
	streamClient, restore := allowLoopbackMedia()
	t.Cleanup(restore)
	var mu sync.Mutex
	var fetched []string
	pl := []string{"#EXTM3U", "#EXT-X-MEDIA-SEQUENCE:7"}
	if !tr.noMap {
		pl = append(pl, `#EXT-X-MAP:URI="init.mp4"`)
	}
	if tr.encrypted {
		pl = append(pl, `#EXT-X-KEY:METHOD=AES-128,URI="key.bin"`)
	}
	files := map[string][]byte{"init.mp4": windowTestInit(), "key.bin": aesKeyFixture}
	for i := range tr.segments {
		length := "4.000"
		if tr.listed != nil {
			length = tr.listed(i)
		}
		start := uint64(i) * 4 * windowTestRate
		if tr.starts != nil {
			start = tr.starts(i)
		}
		name := fmt.Sprintf("seg%d.mp4", i)
		pl = append(pl, "#EXTINF:"+length+",", name)
		files[name] = windowTestSegment(start, name)
		if tr.encrypted {
			iv := make([]byte, 16)
			binary.BigEndian.PutUint64(iv[8:], uint64(7+i))
			files[name] = encryptAES128CBC(files[name], aesKeyFixture, iv)
		}
	}
	files["playlist.m3u8"] = []byte(strings.Join(append(pl, "#EXT-X-ENDLIST", ""), "\n"))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/trackManifests/" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"data":{"data":{"attributes":{"trackPresentation":"FULL","uri":"%s/media/playlist.m3u8"}}}}`, srv.URL)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/media/")
		if strings.HasPrefix(name, "seg") {
			mu.Lock()
			fetched = append(fetched, name)
			mu.Unlock()
		}
		if tr.status != nil && tr.status(name) != 0 {
			http.Error(w, "no", tr.status(name))
			return
		}
		for data := files[name]; len(data) > 0; {
			n := len(data)
			if tr.pause > 0 && strings.HasPrefix(name, "seg") {
				time.Sleep(tr.pause)
				n = min(n, len(files[name])/4+1)
			}
			_, _ = w.Write(data[:n])
			w.(http.Flusher).Flush()
			data = data[n:]
		}
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{HifiAPIURL: srv.URL, Quality: "LOSSLESS"})
	c.stream = streamClient
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(fetched)
	}
}

// readTestWindow returns what ReadWindow passes on.
func readTestWindow(c *Client, start, length time.Duration) (body []byte, begins time.Duration, err error) {
	begins, err = c.ReadWindow(context.Background(), "123", start, length, func(r io.Reader) (err error) {
		body, err = io.ReadAll(r)
		return err
	})
	return body, begins, err
}

func segmentNames(from, to int) []string {
	var out []string
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("seg%d.mp4", i))
	}
	return out
}

func TestReadWindowFetchesOnlyTheWindow(t *testing.T) {
	seconds := func(n int) time.Duration { return time.Duration(n) * time.Second }
	tests := []struct {
		name          string
		track         windowTestTrack
		start, length int
		from, to      int // segments expected, each fetched once
		begins        time.Duration
	}{
		// A second on either side comes along: 100-130 s needs 99-131 s.
		{"middle", windowTestTrack{segments: 60}, 100, 30, 24, 33, seconds(96)},
		{"on a segment boundary", windowTestTrack{segments: 60}, 101, 30, 25, 33, seconds(100)},
		{"start of the track", windowTestTrack{segments: 60}, 0, 30, 0, 8, 0},
		{"end of the track", windowTestTrack{segments: 60}, 210, 30, 52, 60, seconds(208)},
		{"past the end", windowTestTrack{segments: 60}, 235, 30, 58, 60, seconds(232)},
		{"short track", windowTestTrack{segments: 1}, 0, 4, 0, 1, 0},
		{"encrypted", windowTestTrack{segments: 60, encrypted: true}, 100, 30, 24, 33, seconds(96)},
		{
			"segment lengths rounded to the millisecond",
			windowTestTrack{
				segments: 60,
				listed:   func(int) string { return "3.971" },
				starts:   func(i int) uint64 { return uint64(i) * 175104 }, // 3.970612 s
			},
			100, 30, 24, 33, 95294694 * time.Microsecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, fetched := tt.track.serve(t)
			body, begins, err := readTestWindow(c, seconds(tt.start), seconds(tt.length))
			if err != nil {
				t.Fatal(err)
			}
			if begins != tt.begins {
				t.Errorf("begins = %v, want %v", begins, tt.begins)
			}
			want := segmentNames(tt.from, tt.to)
			if got := fetched(); !slices.Equal(got, want) {
				t.Errorf("fetched %v, want %v", got, want)
			}
			// The file is the init section and those segments, in the clear.
			file := windowTestInit()
			for i := tt.from; i < tt.to; i++ {
				start := uint64(i) * 4 * windowTestRate
				if tt.track.starts != nil {
					start = tt.track.starts(i)
				}
				file = append(file, windowTestSegment(start, fmt.Sprintf("seg%d.mp4", i))...)
			}
			if !bytes.Equal(body, file) {
				t.Errorf("body is not the init section and segments %d-%d", tt.from, tt.to-1)
			}
		})
	}
}

// Where a cut file can't be placed on the track's timeline, a clip cut from it
// would start at the wrong moment, so all of the track is used.
func TestReadWindowFallsBackToTheWholeTrack(t *testing.T) {
	for name, tr := range map[string]windowTestTrack{
		"not fragmented MP4": {segments: 20, noMap: true},
		"no segment lengths": {segments: 20, listed: func(int) string { return "" }},
		"window outside":     {segments: 5},
		// 4-second segments listed as 5: the playlist and the segments
		// disagree on where the window is.
		"lengths too rough": {segments: 20, listed: func(int) string { return "5" }},
		// A track whose own clock doesn't start at zero.
		"clock offset":      {segments: 20, starts: func(i int) uint64 { return uint64(10+4*i) * windowTestRate }},
		"clock per segment": {segments: 20, starts: func(int) uint64 { return 0 }},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := tr.serve(t)
			body, begins, err := readTestWindow(c, 40*time.Second, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if begins != 0 {
				t.Errorf("begins = %v, want 0", begins)
			}
			for _, seg := range segmentNames(0, tr.segments) {
				if !bytes.Contains(body, []byte(seg)) {
					t.Errorf("%s is missing from the whole track", seg)
				}
			}
		})
	}
}

func TestReadWindowReportsUpstreamFailure(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("first segment %v", first), func(t *testing.T) {
			bad := "seg26.mp4"
			if first {
				bad = "seg24.mp4"
			}
			c, fetched := windowTestTrack{segments: 60, status: func(name string) int {
				if name == bad {
					return http.StatusBadGateway
				}
				return 0
			}}.serve(t)
			_, _, err := readTestWindow(c, 100*time.Second, 30*time.Second)
			if err == nil || !strings.Contains(err.Error(), "502") {
				t.Fatalf("err = %v, want the segment's status", err)
			}
			// A failed segment is not a reason to fetch the whole track.
			if n := len(fetched()); n > 3 {
				t.Fatalf("fetched %d segments: %v", n, fetched())
			}
		})
	}
}

// A connection that hangs is given up and everything is read again, so it holds
// nobody up for long. A download that is slow but moving is left alone, also
// while an encrypted segment comes in, which shows nothing until it is complete.
func TestReadWindowRetriesAStalledDownload(t *testing.T) {
	old := windowStallTimeouts
	windowStallTimeouts = []time.Duration{400 * time.Millisecond, 600 * time.Millisecond}
	defer func() { windowStallTimeouts = old }()

	for _, tt := range []struct {
		name      string
		encrypted bool
		pause     time.Duration // before each quarter of a segment
		hangs     string        // the file that doesn't arrive
		times     int32         // how often it doesn't
		tries     int
		want      error
	}{
		{name: "slow encrypted segments", pause: 120 * time.Millisecond, encrypted: true, tries: 1},
		{name: "playlist hangs once", hangs: "playlist.m3u8", times: 1, tries: 1},
		{name: "first segment hangs once", hangs: "seg24.mp4", times: 1, tries: 1},
		{name: "later segment hangs once", hangs: "seg26.mp4", times: 1, tries: 2},
		{name: "later segment always hangs", hangs: "seg26.mp4", times: 100, tries: 2, want: errWindowStalled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			var hung atomic.Int32
			c, fetched := windowTestTrack{segments: 60, encrypted: tt.encrypted, pause: tt.pause, status: func(name string) int {
				if name == tt.hangs && hung.Add(1) <= tt.times {
					<-release
				}
				return 0
			}}.serve(t)
			// Before the server's own cleanup, which waits for its requests.
			t.Cleanup(func() { close(release) })

			var body []byte
			tries := 0
			_, err := c.ReadWindow(context.Background(), "123", 100*time.Second, 5*time.Second, func(r io.Reader) (err error) {
				tries++
				body, err = io.ReadAll(r)
				return err
			})
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if tries != tt.tries {
				t.Errorf("read %d times, want %d", tries, tt.tries)
			}
			if tt.want != nil {
				return
			}
			file := windowTestInit()
			for i := 24; i < 27; i++ {
				file = append(file, windowTestSegment(uint64(i)*4*windowTestRate, fmt.Sprintf("seg%d.mp4", i))...)
			}
			if !bytes.Equal(body, file) {
				t.Errorf("body is not the init section and segments 24-26; fetched %v", fetched())
			}
		})
	}
}

func TestFragmentStartRejectsBrokenHeaders(t *testing.T) {
	seg := windowTestSegment(windowTestRate, "a")
	init := windowTestInit()
	for name, file := range map[string][]byte{
		"empty":          nil,
		"no init":        seg,
		"cut off":        append(bytes.Clone(init), seg[:20]...),
		"box too small":  append(bytes.Clone(init), 0, 0, 0, 1, 'm', 'o', 'o', 'f'),
		"box too large":  append(bytes.Clone(init), 0xff, 0xff, 0xff, 0xff, 'm', 'o', 'o', 'f'),
		"audio first":    append(bytes.Clone(init), mp4TestBox("mdat", []byte("x"))...),
		"no start time":  append(bytes.Clone(init), mp4TestBox("moof", mp4TestBox("traf"))...),
		"absurd start":   append(bytes.Clone(init), windowTestSegment(1<<63, "a")...),
		"truncated tfdt": append(bytes.Clone(init), mp4TestBox("moof", mp4TestBox("traf", mp4TestBox("tfdt", []byte{1, 0, 0, 0})))...),
		"no timescale":   append(mp4TestBox("moov", mp4TestBox("trak")), seg...),
		"child too long": append(bytes.Clone(init), mp4TestBox("moof", []byte{0, 0, 9, 0, 't', 'r', 'a', 'f'})...),
	} {
		_, body, err := fragmentStart(io.NopCloser(bytes.NewReader(file)))
		if err != errNoFragmentStart {
			t.Errorf("%s: err = %v", name, err)
		}
		if got, _ := io.ReadAll(body); !bytes.Equal(got, file) {
			t.Errorf("%s: body changed by the look at its header", name)
		}
	}
}
