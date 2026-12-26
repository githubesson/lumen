// Package analysis samples local tracks to improve recommendations. Features
// are approximate descriptors of an excerpt, never written to the source file.
package analysis

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/githubesson/lumen/internal/ffsafe"
	"github.com/githubesson/lumen/internal/pathsafe"
)

const (
	sampleRate = 12000
	seconds    = 30
	frameSize  = sampleRate / 100 // 10 ms
)

// A disabled root or a temporarily missing mount says nothing about the
// recording. Do not cache this as a decoding failure for its audio hash.
var errFileUnavailable = errors.New("file unavailable")

var errDecode = errors.New("could not decode excerpt")

type features struct {
	bpm                *float64
	energy, brightness float64
}

// Keep the preflight, FFmpeg and final check inside the same bounded
// operation. A hard-mounted filesystem can block even a single Stat.
func analyze(ctx context.Context, roots []string, track candidate) (features, error) {
	return verifiedExcerpt(ctx, roots, track, excerpt)
}

func verifiedExcerpt(ctx context.Context, roots []string, track candidate, read func(context.Context, string, int) (features, error)) (features, error) {
	if err := ctx.Err(); err != nil {
		return features{}, err
	}
	abs, err := filepath.Abs(track.Path)
	if err != nil || !pathsafe.WithinAnyRoot(roots, abs) {
		return features{}, errFileUnavailable
	}
	before, err := os.Stat(abs)
	if err != nil || !before.Mode().IsRegular() || before.Size() == 0 ||
		(track.Size != nil && before.Size() != *track.Size) ||
		(track.MTime != nil && before.ModTime().UnixNano() != *track.MTime) {
		return features{}, errFileUnavailable
	}
	// A delayed Stat can finish long after the worker gave up on this root.
	if err := ctx.Err(); err != nil {
		return features{}, err
	}
	f, decodeErr := read(ctx, abs, track.Duration)
	if err := ctx.Err(); err != nil {
		return features{}, err
	}
	after, err := os.Stat(abs)
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return features{}, errFileUnavailable
	}
	return f, decodeErr
}

func excerpt(ctx context.Context, abs string, durationMS int) (features, error) {
	// Sample away from the intro. Keep the final 30 seconds available for
	// short songs, and avoid a long seek for podcasts and concert recordings.
	offset := max(0, min(60, durationMS/3000, durationMS/1000-seconds))
	args := []string{"-v", "error", "-nostdin", "-threads", "1", "-filter_threads", "1", "-ss", strconv.Itoa(offset)}
	args = append(args, ffsafe.InputArgs()...)
	args = append(args, "-i", abs, "-map", "0:a:0", "-ac", "1", "-ar", strconv.Itoa(sampleRate),
		"-t", strconv.Itoa(seconds), "-f", "s16le", "pipe:1")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return features{}, err
	}
	if err := cmd.Start(); err != nil {
		return features{}, err
	}
	f, readErr := measure(out)
	if readErr != nil {
		// Stop a decoder that could still be writing to the pipe before Wait.
		cancel()
	}
	if err := cmd.Wait(); err != nil || readErr != nil {
		return features{}, errDecode
	}
	return f, nil
}

func measure(r io.Reader) (features, error) {
	const frameBytes = 2 * frameSize
	const maxFrames = sampleRate * seconds / frameSize
	// Read one extra byte to distinguish an exact excerpt from overflow.
	limited := &io.LimitedReader{R: r, N: maxFrames*frameBytes + 1}
	pcm := bufio.NewReader(limited)
	onsets := make([]float64, 0, maxFrames)

	// At fixed sample rate the first difference weights high frequencies
	// more heavily. Normalize by signal power so the same recording at two
	// gains has the same brightness. Energy uses the excerpt's RMS in dBFS.
	var power, diff, prevSample, prevLevel float64
	for {
		frame, err := pcm.Peek(frameBytes)
		if err == io.EOF {
			break // Ignore an incomplete final frame.
		}
		if err != nil {
			return features{}, err
		}
		var sum float64
		for range frameSize {
			x := float64(int16(binary.LittleEndian.Uint16(frame))) / 32768
			frame = frame[2:]
			sum += x * x
			d := x - prevSample
			diff += d * d
			prevSample = x
		}
		pcm.Discard(frameBytes)
		power += sum
		level := math.Log1p(100 * math.Sqrt(sum/frameSize))
		onsets = append(onsets, max(0, level-prevLevel))
		prevLevel = level
	}
	if len(onsets) == 0 || limited.N == 0 {
		return features{}, errDecode
	}
	if power == 0 {
		return features{}, nil
	}
	db := 10 * math.Log10(power/float64(len(onsets)*frameSize))
	return features{
		energy:     min(1, max(0, (db+45)/40)),
		brightness: min(1, math.Sqrt(diff/power)/2),
		bpm:        tempo(onsets),
	}, nil
}

// Correlate changes in amplitude, rather than raw PCM (which mostly tracks
// pitch). Leave tempo unknown if the excerpt has no clear recurring pulse.
func tempo(onsets []float64) *float64 {
	if len(onsets) < 800 {
		return nil
	}
	var mean float64
	for _, v := range onsets {
		mean += v
	}
	mean /= float64(len(onsets))
	var variance float64
	for i := range onsets {
		onsets[i] -= mean
		variance += onsets[i] * onsets[i]
	}
	if variance < 0.01 {
		return nil
	}
	best, lag := 0.0, 0
	for k := 33; k <= 92; k++ {
		var corr float64
		for i := k; i < len(onsets); i++ {
			corr += onsets[i] * onsets[i-k]
		}
		if corr > best {
			best, lag = corr, k
		}
	}
	if best/variance < 0.10 {
		return nil
	}
	bpm := math.Round(6000 / float64(lag))
	return &bpm
}
