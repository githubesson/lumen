package ingest

import (
	"encoding/binary"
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
