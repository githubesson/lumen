package audiofile

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"math"
	"testing"
)

func TestMP4MediaCoversAllBlocksOrNone(t *testing.T) {
	box := func(name string, data []byte) []byte {
		header := binary.BigEndian.AppendUint32(nil, uint32(len(data)+8))
		return append(append(header, name...), data...)
	}
	large := func(size uint64) []byte {
		return binary.BigEndian.AppendUint64([]byte("\x00\x00\x00\x01mdat"), size)
	}
	first := box("mdat", []byte("intro"))
	second := box("mdat", []byte("song"))
	meta := box("moov", box("udta", []byte("metadata")))
	for _, tc := range []struct {
		name, want string
		legacy     bool
		boxes      [][]byte
	}{
		{"single", "intro", true, [][]byte{meta, first}},
		{"fragmented", "introsong", false, [][]byte{first, meta, second}},
		{"extended", "introsong", false, [][]byte{first, large(20), []byte("song")}},
		{"through EOF", "introsong", false, [][]byte{first, []byte("\x00\x00\x00\x00mdatsong")}},
		{"many small boxes", "intro", true, [][]byte{bytes.Repeat(meta, 5000), first}},
		{"no media", "", false, [][]byte{meta}},
		{"empty media", "", false, [][]byte{box("mdat", nil)}},
		{"incomplete header", "", false, [][]byte{first, second[:5]}},
		{"short payload", "", false, [][]byte{first, second[:10]}},
		{"incomplete extended size", "", false, [][]byte{first, large(20)[:14]}},
		{"invalid extended size", "", false, [][]byte{first, large(15)}},
		{"overflow", "", false, [][]byte{first, large(math.MaxUint64)}},
		{"undersized", "", false, [][]byte{first, []byte("\x00\x00\x00\x03mdat"), bytes.Repeat(meta, 5000)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := append(box("ftyp", []byte("M4A ")), bytes.Join(tc.boxes, nil)...)
			file := sha256.New()
			got, legacy, err := mp4Media(io.TeeReader(bytes.NewReader(data), file))
			if err != nil {
				t.Fatal(err)
			}
			if sum := sha256.Sum256(data); !bytes.Equal(file.Sum(nil), sum[:]) {
				t.Fatal("incomplete whole-file hash")
			}
			var want, old string
			if tc.want != "" {
				hash := sha256.Sum256([]byte(tc.want))
				want = hex.EncodeToString(hash[:])
			}
			if tc.legacy {
				hash := sha1.Sum([]byte(tc.want))
				old = hex.EncodeToString(hash[:])
			}
			if got != want || legacy != old {
				t.Fatalf("got media %s, legacy %s; want %s and %s", got, legacy, want, old)
			}
		})
	}
}
