package analysis

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/iotest"
	"time"

	"github.com/githubesson/lumen/internal/ffsafe"
)

func tone(hz, gain float64, pulse bool) []byte {
	data := make([]byte, sampleRate*2*12)
	for i := range len(data) / 2 {
		if pulse && i%(sampleRate/2) > sampleRate/10 {
			continue
		}
		x := gain * math.Sin(2*math.Pi*hz*float64(i)/sampleRate)
		binary.LittleEndian.PutUint16(data[i*2:], uint16(int16(32767*x)))
	}
	return data
}

func TestFeatures(t *testing.T) {
	read := func(data []byte) features {
		t.Helper()
		f, err := measure(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	quiet := read(tone(220, 0.02, false))
	loud := read(tone(220, 0.8, false))
	bright := read(tone(4000, 0.8, false))
	if quiet.energy >= loud.energy || math.Abs(loud.brightness-quiet.brightness) > 0.001 || bright.brightness <= loud.brightness {
		t.Fatalf("quiet=%+v loud=%+v bright=%+v", quiet, loud, bright)
	}
	pulse := read(tone(200, 0.6, true))
	if pulse.bpm == nil || *pulse.bpm != 120 {
		t.Fatal("expected 120 BPM")
	}
	silent := read(make([]byte, 2*sampleRate*10))
	if silent != (features{}) {
		t.Fatalf("silence: %+v", silent)
	}
}

func TestMeasureFrameBoundaries(t *testing.T) {
	const frameBytes = 2 * frameSize
	const maxBytes = sampleRate * seconds * 2
	data := bytes.Repeat([]byte{0, 16}, maxBytes/2+frameSize)
	for _, n := range []int{frameBytes, 2*frameBytes - 1, maxBytes - 1, maxBytes} {
		f, err := measure(iotest.OneByteReader(bytes.NewReader(data[:n])))
		// A constant 1/8-scale signal has only one nonzero first difference.
		samples := n / frameBytes * frameSize
		want := features{
			energy:     (10*math.Log10(1.0/64) + 45) / 40,
			brightness: math.Sqrt(1/float64(samples)) / 2,
		}
		if err != nil || f != want {
			t.Fatalf("%d bytes: got %+v, %v, want %+v", n, f, err, want)
		}
	}
	for _, n := range []int{0, frameBytes - 1, maxBytes + 1, len(data)} {
		r := bytes.NewReader(data[:n])
		if f, err := measure(r); err == nil || f != (features{}) {
			t.Fatalf("%d bytes: got %+v, %v", n, f, err)
		}
		if n-r.Len() > maxBytes+1 {
			t.Fatal("read past overflow byte")
		}
	}
}

func TestMeasureReadError(t *testing.T) {
	for _, n := range []int{2 * frameSize, 2*frameSize + 1, sampleRate * seconds * 2} {
		r := io.MultiReader(bytes.NewReader(make([]byte, n)), iotest.ErrReader(io.ErrUnexpectedEOF))
		if f, err := measure(r); !errors.Is(err, io.ErrUnexpectedEOF) || f != (features{}) {
			t.Fatalf("%d bytes: got %+v, %v", n, f, err)
		}
	}
}

func TestDecodeProcessFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := filepath.Join(dir, "ffmpeg")
	for _, tc := range []struct {
		name, script string
		timeout      time.Duration
		want         error
	}{
		{"failed after output", "head -c 240 /dev/zero; exit 1", 5 * time.Second, errDecode},
		{"overflow", "exec cat /dev/zero", 5 * time.Second, errDecode},
		{"deadline", "exec sleep 10", 100 * time.Millisecond, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			f, err := analyze(ctx, []string{dir}, candidate{Path: path})
			if !errors.Is(err, tc.want) || f != (features{}) {
				t.Fatalf("got %+v, %v, want %v", f, err, tc.want)
			}
		})
	}
}

func writeWAV(t testing.TB, dir string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, "pulse.wav")
	header := []byte("RIFF....WAVEfmt ....................data....")
	for pos, value := range map[int]int{4: len(data) + 36, 16: 16, 20: 65537, 24: sampleRate, 28: sampleRate * 2, 32: 16<<16 | 2, 40: len(data)} {
		binary.LittleEndian.PutUint32(header[pos:], uint32(value))
	}
	if err := os.WriteFile(path, append(header, data...), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func BenchmarkAnalyzeMemory(b *testing.B) {
	if !ffsafe.HasFFmpeg() {
		b.Skip("FFmpeg unavailable")
	}
	for _, seconds := range []int{1, 12, 30, 180} {
		b.Run(fmt.Sprintf("%ds", seconds), func(b *testing.B) {
			dir := b.TempDir()
			data := bytes.Repeat(tone(200, 0.6, true), 1+seconds/12)[:seconds*sampleRate*2]
			path := writeWAV(b, dir, data)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				f, err := analyze(b.Context(), []string{dir}, candidate{Path: path, Duration: seconds * 1000})
				if err != nil || f.energy <= 0 || (seconds >= 12 && (f.bpm == nil || *f.bpm != 120)) {
					b.Fatalf("analyze failed %v %v", f, err)
				}
			}
		})
	}
}

func TestDecode(t *testing.T) {
	if !ffsafe.HasFFmpeg() {
		t.Skip("FFmpeg unavailable")
	}
	dir := t.TempDir()
	path := writeWAV(t, dir, tone(200, 0.6, true))
	f, err := analyze(t.Context(), []string{dir}, candidate{Path: path, Duration: 12000})
	if err != nil || f.bpm == nil || *f.bpm != 120 {
		t.Fatalf("decoded = %+v, %v", f, err)
	}
	if _, err := analyze(t.Context(), []string{t.TempDir()}, candidate{Path: path, Duration: 12000}); !errors.Is(err, errFileUnavailable) {
		t.Fatalf("disabled root should be retried: %v", err)
	}
	if _, err := analyze(t.Context(), []string{dir}, candidate{Path: filepath.Join(dir, "missing.wav"), Duration: 12000}); !errors.Is(err, errFileUnavailable) {
		t.Fatalf("missing file should be retried: %v", err)
	}
	if err := os.WriteFile(path, []byte("broken audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := analyze(t.Context(), []string{dir}, candidate{Path: path, Duration: 12000}); err == nil || errors.Is(err, errFileUnavailable) {
		t.Fatalf("corrupt audio should count as a decoding failure: %v", err)
	}
}

func TestVerifiedExcerptChecksActualFileIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "track.wav")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	size, mtime := info.Size(), info.ModTime().UnixNano()
	track := candidate{Path: path, Size: &size, MTime: &mtime}
	noDecode := func(context.Context, string, int) (features, error) {
		t.Fatal("decoded a different file than the one indexed")
		return features{}, nil
	}
	check := func(read func(context.Context, string, int) (features, error)) {
		t.Helper()
		if _, err := verifiedExcerpt(t.Context(), []string{dir}, track, read); !errors.Is(err, errFileUnavailable) {
			t.Fatalf("changed file: %v", err)
		}
	}
	size++
	check(noDecode)
	size--
	mtime++
	check(noDecode)
	mtime--
	check(func(context.Context, string, int) (features, error) {
		// Equal size and mtime can still describe a new file.
		tmp := filepath.Join(dir, "replacement")
		if err := os.WriteFile(tmp, []byte("replaced"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
		return features{}, nil
	})
}
