package tidal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"time"
)

// windowMargin is the audio fetched on either side of a window. It covers
// what the playlist's segment lengths lose to rounding, and the few frames a
// decoder may need before the first one that counts.
const windowMargin = time.Second

// trackWindow is a part of a track. The zero value is all of it.
type trackWindow struct {
	start, length time.Duration
}

// windowCut says what cutting a playlist to a window left out at the front.
type windowCut struct {
	skipped int           // segments
	begins  time.Duration // where in the track the rest begins, by the playlist
}

// WindowResponse is FileResponse for a caller that only needs length of audio
// from start on. It fetches just the segments that cover those, which play as
// a file of their own; begins is where in the track that file starts. When
// that can't be told exactly, the response is the whole track and begins is
// zero. A download that stalls fails with errWindowStalled.
func (c *Client) WindowResponse(ctx context.Context, id string, start, length time.Duration) (*http.Response, time.Duration, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	watchdog := time.AfterFunc(windowStallTimeout, func() { cancel(errWindowStalled) })
	resp, begins, err := c.windowResponse(ctx, id, start, length)
	if err != nil {
		err = watchedError(ctx, err)
		watchdog.Stop()
		cancel(nil)
		return nil, 0, err
	}
	resp.Body = &watchedBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, watchdog: watchdog}
	return resp, begins, nil
}

// windowStallTimeout is how long a window's download may go without a byte. One
// caller's download serves everyone waiting for the clip, so a connection that
// hangs must not hold them up for as long as the whole build may take. It is
// more than a request to hifi-api can take.
var windowStallTimeout = 45 * time.Second

var errWindowStalled = errors.New("tidal window download stalled")

type watchedBody struct {
	io.ReadCloser
	ctx      context.Context
	cancel   context.CancelCauseFunc
	watchdog *time.Timer
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.watchdog.Reset(windowStallTimeout)
	}
	return n, watchedError(b.ctx, err)
}

func (b *watchedBody) Close() error {
	b.watchdog.Stop()
	b.cancel(nil)
	return b.ReadCloser.Close()
}

// watchedError names a stall as the reason for the canceled request it shows
// up as.
func watchedError(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errWindowStalled) {
		return errWindowStalled
	}
	return err
}

func (c *Client) windowResponse(ctx context.Context, id string, start, length time.Duration) (resp *http.Response, begins time.Duration, err error) {
	resp, cut, err := c.fileResponse(ctx, id, trackWindow{start, length})
	if err != nil || cut.skipped == 0 {
		return resp, 0, err
	}
	begins, resp.Body, err = fragmentStart(resp.Body)
	if err != nil && !errors.Is(err, errNoFragmentStart) {
		resp.Body.Close()
		return nil, 0, err
	}
	// A playlist rounds each segment's length, commonly to the millisecond.
	// Further off than that adds up to, its clock and the segments' differ.
	tolerance := 10*time.Millisecond + time.Duration(cut.skipped)*time.Millisecond
	if err == nil && (begins-cut.begins).Abs() <= tolerance {
		return resp, begins, nil
	}
	resp.Body.Close()
	slog.Info("tidal window can't be placed; fetching the whole track",
		"track", id, "playlist_start", cut.begins, "segment_start", begins, "err", err)
	resp, err = c.FileResponse(ctx, id, nil)
	return resp, 0, err
}

// cut drops the segments outside w. It leaves the playlist whole when it
// can't tell which ones those are, or when the segments aren't fragmented MP4
// (which has an init section): only those say where in the track they belong.
func (p *parsedPlaylist) cut(w trackWindow) windowCut {
	if w.length <= 0 || p.initURI == "" {
		return windowCut{}
	}
	from, to := w.start-windowMargin, w.start+w.length+windowMargin
	var out windowCut
	end := 0
	var at time.Duration
	for i, seg := range p.segments {
		if seg.length <= 0 {
			return windowCut{}
		}
		if at+seg.length <= from {
			out = windowCut{skipped: i + 1, begins: at + seg.length}
		} else if at < to {
			end = i + 1
		}
		at += seg.length
	}
	if end <= out.skipped {
		return windowCut{}
	}
	p.segments = p.segments[out.skipped:end]
	// Segments without an IV of their own are decrypted by their number.
	p.mediaSequence += uint64(out.skipped)
	return out
}

var errNoFragmentStart = errors.New("no fragment start time")

// maxFragmentHead bounds what fragmentStart holds in memory. An init section
// plus one segment's header is a few KB.
const maxFragmentHead = 1 << 20

// fragmentStart reads a fragmented MP4 as far as its first fragment's header
// and returns when that fragment starts, to the microsecond like ffmpeg. The
// returned body replays what was read. The error is errNoFragmentStart when
// the file doesn't say, or else what ended body.
func fragmentStart(body io.ReadCloser) (time.Duration, io.ReadCloser, error) {
	var head bytes.Buffer
	start, err := readFragmentStart(io.TeeReader(io.LimitReader(body, maxFragmentHead), &head))
	// Reading past the end is these two exactly. Wrapped, they are a segment
	// download's own error.
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = errNoFragmentStart
	}
	return start, struct {
		io.Reader
		io.Closer
	}{io.MultiReader(&head, body), body}, err
}

func readFragmentStart(r io.Reader) (time.Duration, error) {
	var timescale uint64
	for {
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return 0, err
		}
		size, kind := binary.BigEndian.Uint32(header[:]), string(header[4:])
		if size < 8 || size > maxFragmentHead || kind == "mdat" {
			return 0, errNoFragmentStart
		}
		box := make([]byte, size-8)
		if _, err := io.ReadFull(r, box); err != nil {
			return 0, err
		}
		switch kind {
		case "moov":
			timescale = mdhdTimescale(mp4Child(box, "trak", "mdia", "mdhd"))
		case "moof":
			ticks, ok := tfdtTicks(mp4Child(box, "traf", "tfdt"))
			if !ok || timescale == 0 || ticks > math.MaxInt64/1_000_000 || ticks/timescale > math.MaxInt32 {
				return 0, errNoFragmentStart
			}
			return time.Duration((ticks*1_000_000+timescale/2)/timescale) * time.Microsecond, nil
		}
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
