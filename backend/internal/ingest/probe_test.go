package ingest

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFLACBitDepth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.flac")
	for _, depth := range []int{16, 24} {
		data := append([]byte("fLaC\x80\x00\x00\x22"), make([]byte, 34)...)
		binary.BigEndian.PutUint64(data[18:26], 48000<<44|1<<41|uint64(depth-1)<<36|48000)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		info, err := ProbeAudio(t.Context(), path)
		if err != nil || info.BitDepth != depth || info.SampleRate != 48000 || info.Channels != 2 {
			t.Fatalf("%d-bit FLAC: %+v, %v", depth, info, err)
		}
	}
}

func TestFLACProbeChecksDeclaredStreamInfoSize(t *testing.T) {
	data := append([]byte("fLaC\x80\x00\x00\x01"), make([]byte, 34)...)
	// Plausible fields outside the declared STREAMINFO block.
	binary.BigEndian.PutUint64(data[18:26], 48000<<44|1<<41|15<<36|48000)
	if info, err := probeFLAC(writeTestFile(t, "short.flac", data)); err == nil {
		t.Fatalf("accepted short STREAMINFO with %+v", info)
	}
}

func TestMP3ProbeHonorsCancellation(t *testing.T) {
	frame := append([]byte{0xff, 0xfb, 0x90, 0}, make([]byte, 413)...)
	path := writeTestFile(t, "song.mp3", append(frame, append([]byte("TAG"), make([]byte, 125)...)...))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if info, err := ProbeAudio(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe returned %+v, error %v", info, err)
	}
}
