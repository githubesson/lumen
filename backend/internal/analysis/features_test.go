package analysis

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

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
	quiet := measure(tone(220, 0.02, false))
	loud := measure(tone(220, 0.8, false))
	bright := measure(tone(4000, 0.8, false))
	if quiet.energy >= loud.energy || math.Abs(loud.brightness-quiet.brightness) > 0.001 || bright.brightness <= loud.brightness {
		t.Fatalf("quiet=%+v loud=%+v bright=%+v", quiet, loud, bright)
	}
	pulse := measure(tone(200, 0.6, true))
	if pulse.bpm == nil || *pulse.bpm != 120 {
		t.Fatal("expected 120 BPM")
	}
	silent := measure(make([]byte, 2*sampleRate*10))
	if silent != (features{}) {
		t.Fatalf("silence: %+v", silent)
	}
}

func TestDecode(t *testing.T) {
	if !ffsafe.HasFFmpeg() {
		t.Skip("FFmpeg unavailable")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "pulse.wav")
	data := tone(200, 0.6, true)
	header := []byte("RIFF....WAVEfmt ....................data....")
	for pos, value := range map[int]int{4: len(data) + 36, 16: 16, 20: 65537, 24: sampleRate, 28: sampleRate * 2, 32: 16<<16 | 2, 40: len(data)} {
		binary.LittleEndian.PutUint32(header[pos:], uint32(value))
	}
	if err := os.WriteFile(path, append(header, data...), 0600); err != nil {
		t.Fatal(err)
	}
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
