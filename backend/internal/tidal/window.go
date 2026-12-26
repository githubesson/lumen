package tidal

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"time"
)

// windowMargin is the audio fetched ahead of a window. It covers what the
// playlist's segment lengths lose to rounding, and the few frames a decoder may
// need before the first one that counts.
const windowMargin = time.Second

// playlistDrift is how far a playlist's time may be off after so many segments.
// Lengths are commonly rounded to the millisecond, and what that loses adds up.
func playlistDrift(segments int) time.Duration {
	return 10*time.Millisecond + time.Duration(segments)*time.Millisecond
}

// trackWindow is a part of a track. The zero value is all of it.
type trackWindow struct {
	start, length time.Duration
}

// windowCut says what cutting a playlist to a window left out. The zero value
// is nothing.
type windowCut struct {
	skipped int           // segments at the front
	begins  time.Duration // where in the track the rest begins, by the playlist
	more    bool          // the track goes on after the last segment kept
}

// windowStallTimeouts is how long each try at saving a window may go without a
// byte from upstream. One download serves everyone waiting for the clip, so a
// connection that hangs is given up early and, a window being small, the whole
// download done again. The second try is patient, for an upstream that is merely
// slow: it allows more than resolving a stream can take.
var windowStallTimeouts = []time.Duration{5 * time.Second, 45 * time.Second}

var errWindowStalled = errors.New("tidal window download stalled")

// SaveWindow writes a file with length of a track's audio from start on. It
// fetches just the segments that cover those, which play as a file of their own;
// begins is where in the track that file starts. When the segments don't turn
// out to cover the window, the file is the whole track and begins is zero. More
// than maxBytes is an error.
func (c *Client) SaveWindow(ctx context.Context, id string, start, length time.Duration, file *os.File, maxBytes int64) (begins time.Duration, err error) {
	for _, timeout := range windowStallTimeouts {
		begins, err = c.saveWindow(ctx, id, trackWindow{start, length}, timeout, file, maxBytes)
		if !errors.Is(err, errWindowStalled) {
			break
		}
		slog.Warn("tidal window download stalled", "track", id, "timeout", timeout)
	}
	return begins, err
}

func (c *Client) saveWindow(ctx context.Context, id string, win trackWindow, stallTimeout time.Duration, file *os.File, maxBytes int64) (time.Duration, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watchdog := time.AfterFunc(stallTimeout, func() { cancel(errWindowStalled) })
	defer watchdog.Stop()
	ctx = context.WithValue(ctx, mediaProgressKey{}, func() { watchdog.Reset(stallTimeout) })

	begins := time.Duration(0)
	cut, err := c.saveFile(ctx, id, win, file, maxBytes)
	if err == nil && cut != (windowCut{}) {
		var ok bool
		if begins, ok = cut.place(file, win); !ok {
			slog.Info("tidal window can't be placed; fetching the whole track",
				"track", id, "start", win.start, "length", win.length)
			_, err = c.saveFile(ctx, id, trackWindow{}, file, maxBytes)
		}
	}
	if err != nil && errors.Is(context.Cause(ctx), errWindowStalled) {
		// It shows up as some canceled request.
		err = errWindowStalled
	}
	return begins, err
}

// saveFile replaces what is in file with the segments that cover win.
func (c *Client) saveFile(ctx context.Context, id string, win trackWindow, file *os.File, maxBytes int64) (windowCut, error) {
	if err := file.Truncate(0); err != nil {
		return windowCut{}, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return windowCut{}, err
	}
	resp, cut, err := c.fileResponse(ctx, id, win, false)
	if err != nil {
		return windowCut{}, err
	}
	defer resp.Body.Close()
	n, err := io.Copy(file, io.LimitReader(resp.Body, maxBytes+1))
	if err == nil && n > maxBytes {
		err = errors.New("tidal track is too large")
	}
	return cut, err
}

// mediaProgressKey is the context key of a func() that openStream calls
// whenever something arrives from TIDAL's media host. What comes out of an
// assembled file doesn't show that: an encrypted segment is only passed on once
// all of it is there.
type mediaProgressKey struct{}

func reportMediaProgress(ctx context.Context, resp *http.Response) {
	progress, ok := ctx.Value(mediaProgressKey{}).(func())
	if !ok {
		return
	}
	progress()
	resp.Body = &progressBody{resp.Body, progress}
}

type progressBody struct {
	io.ReadCloser
	progress func()
}

func (b *progressBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.progress()
	}
	return n, err
}

// cut drops the segments outside w. It leaves the playlist whole when it
// can't tell which ones those are, or when the segments aren't fragmented MP4
// (which has an init section): only those say where in the track they belong.
func (p *parsedPlaylist) cut(w trackWindow) windowCut {
	if w.length <= 0 || p.initURI == "" {
		return windowCut{}
	}
	from, to := w.start-windowMargin, w.start+w.length
	var out windowCut
	end := len(p.segments)
	var at time.Duration
	for i, seg := range p.segments {
		if at >= to+playlistDrift(i) {
			// The first segment after the window comes along: where it starts
			// proves that what is before it reaches the window's end.
			end = i + 1
			break
		}
		if seg.length <= 0 {
			return windowCut{}
		}
		at += seg.length
		if at <= from {
			out.skipped, out.begins = i+1, at
		}
	}
	if out.skipped == end {
		return windowCut{}
	}
	out.more = end < len(p.segments)
	p.segments = p.segments[out.skipped:end]
	// Segments without an IV of their own are decrypted by their number.
	p.mediaSequence += uint64(out.skipped)
	return out
}

// place says where in the track the cut file begins, and whether it holds all
// of w. That takes the segments' own times: a playlist's can be off by more than
// a window has to spare, as when it rounds every length to a second.
func (cut windowCut) place(file io.ReaderAt, w trackWindow) (begins time.Duration, ok bool) {
	first, last, ok := fragmentTimes(file)
	if !ok {
		return 0, false
	}
	if cut.skipped > 0 {
		begins = first
		// Further off than rounding explains, the segments may not count from
		// the start of the track.
		if (first-cut.begins).Abs() > playlistDrift(cut.skipped) || first > w.start {
			return 0, false
		}
	}
	if cut.more && begins+last-first < w.start+w.length {
		return 0, false
	}
	return begins, true
}

// maxFragmentHead bounds what fragmentTimes holds in memory. An init section or
// a segment's header is a few KB.
const maxFragmentHead = 1 << 20

// fragmentTimes returns when the first and the last fragment of a fragmented MP4
// start, to the microsecond like ffmpeg. It is not ok when the file doesn't say.
func fragmentTimes(file io.ReaderAt) (first, last time.Duration, ok bool) {
	var timescale uint64
	for at := int64(0); ; {
		var header [8]byte
		if n, err := file.ReadAt(header[:], at); err != nil {
			return first, last, ok && n == 0 && err == io.EOF
		}
		size, kind := int64(binary.BigEndian.Uint32(header[:])), string(header[4:])
		if size < 8 {
			return 0, 0, false
		}
		if kind == "moov" || kind == "moof" {
			if size > maxFragmentHead {
				return 0, 0, false
			}
			box := make([]byte, size-8)
			if _, err := file.ReadAt(box, at+8); err != nil {
				return 0, 0, false
			}
			if kind == "moov" {
				timescale = mdhdTimescale(mp4Child(box, "trak", "mdia", "mdhd"))
			} else {
				ticks, has := tfdtTicks(mp4Child(box, "traf", "tfdt"))
				if !has || timescale == 0 || ticks > math.MaxInt64/1_000_000 || ticks/timescale > math.MaxInt32 {
					return 0, 0, false
				}
				last = time.Duration((ticks*1_000_000+timescale/2)/timescale) * time.Microsecond
				if !ok {
					first, ok = last, true
				}
			}
		}
		at += size
	}
}

// mp4Child returns the contents of the first box at path inside data, or nil.
func mp4Child(data []byte, path ...string) []byte {
	for _, kind := range path {
		var found []byte
		for len(data) >= 8 && found == nil {
			size := binary.BigEndian.Uint32(data)
			if size < 8 || uint64(size) > uint64(len(data)) {
				return nil
			}
			if string(data[4:8]) == kind {
				found = data[8:size]
			}
			data = data[size:]
		}
		data = found
	}
	return data
}

// mdhdTimescale returns a media header's ticks per second, or 0.
func mdhdTimescale(box []byte) uint64 {
	at := 12
	if len(box) > 0 && box[0] == 1 { // version 1 has 64-bit dates
		at = 20
	}
	if len(box) < at+4 {
		return 0
	}
	return uint64(binary.BigEndian.Uint32(box[at:]))
}

// tfdtTicks returns a fragment's start time in ticks.
func tfdtTicks(box []byte) (uint64, bool) {
	switch {
	case len(box) >= 12 && box[0] == 1:
		return binary.BigEndian.Uint64(box[4:]), true
	case len(box) >= 8 && box[0] == 0:
		return uint64(binary.BigEndian.Uint32(box[4:])), true
	}
	return 0, false
}
