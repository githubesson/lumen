// Copyright 2015, David Howden
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package tag

import (
	"bytes"
	"testing"
)

type testMetadata struct {
	Album       string
	AlbumArtist string
	Artist      string
	Comment     string
	Composer    string
	Disc        int
	DiscTotal   int
	Genre       string
	Lyrics      string
	Title       string
	Track       int
	TrackTotal  int
	Year        int
}

var emptyMetadata = testMetadata{}
var fullMetadata = testMetadata{
	Album:       "Test Album",
	AlbumArtist: "Test AlbumArtist",
	Artist:      "Test Artist",
	Composer:    "Test Composer",
	Disc:        2,
	DiscTotal:   0,
	Genre:       "Jazz",
	Lyrics:      "",
	Title:       "Test Title",
	Track:       3,
	TrackTotal:  6,
	Year:        2000,
	Comment:     "Test Comment",
}
var mp3id3v11Metadata = testMetadata{
	Album:   "Test Album",
	Artist:  "Test Artist",
	Genre:   "Jazz",
	Lyrics:  "",
	Title:   "Test Title",
	Track:   3,
	Year:    2000,
	Comment: "Test Comment",
}

func TestReadFrom(t *testing.T) {
	testdata := map[string]testMetadata{
		"with_tags/sample.flac":          fullMetadata,
		"with_tags/sample.id3v11.mp3":    mp3id3v11Metadata,
		"with_tags/sample.id3v22.mp3":    fullMetadata,
		"with_tags/sample.id3v23.mp3":    fullMetadata,
		"with_tags/sample.id3v24.mp3":    fullMetadata,
		"with_tags/sample.m4a":           fullMetadata,
		"with_tags/sample.mp4":           fullMetadata,
		"with_tags/sample.ogg":           fullMetadata,
		"with_tags/sample.multipage.ogg": fullMetadata,
		"with_tags/sample.dsf":           fullMetadata,
		"without_tags/sample.flac":       emptyMetadata,
		"without_tags/sample.m4a":        emptyMetadata,
		"without_tags/sample.mp3":        emptyMetadata,
		"without_tags/sample.mp4":        emptyMetadata,
		"without_tags/sample.ogg":        emptyMetadata,
	}

	for path, metadata := range testdata {
		t.Run(path, func(t *testing.T) {
			m, err := ReadFrom(bytes.NewReader(fixture(t, path)))
			if path == "without_tags/sample.mp3" {
				if err != ErrNoTagsFound {
					t.Fatalf("ReadFrom returned %v, want ErrNoTagsFound", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			compareMetadata(t, m, metadata)
		})
	}
}

// Use FFmpeg's bitexact Opus identification page so the expected checksum
// is independent of the demuxer's checksum code used by oggPage.
func TestOggPageChecksum(t *testing.T) {
	page := []byte{
		0x4f, 0x67, 0x67, 0x53, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0x1c, 0xd5, 0xc5, 0xf7, 1, 19,
		'O', 'p', 'u', 's', 'H', 'e', 'a', 'd', 1, 2, 0x38, 1, 0x80, 0xbb, 0, 0, 0, 0, 0,
	}
	packets, err := (&oggDemuxer{}).Read(bytes.NewReader(page))
	if err != nil || len(packets) != 1 || !bytes.Equal(packets[0], page[28:]) {
		t.Fatalf("Opus identification page returned %x, %v", packets, err)
	}
	page[22] ^= 1 // change only the stored CRC
	if _, err := (&oggDemuxer{}).Read(bytes.NewReader(page)); err == nil {
		t.Fatal("accepted a page with an incorrect checksum")
	}
}

func compareMetadata(t *testing.T, m Metadata, tt testMetadata) {
	testValue(t, tt.Album, m.Album())
	testValue(t, tt.AlbumArtist, m.AlbumArtist())
	testValue(t, tt.Artist, m.Artist())
	testValue(t, tt.Composer, m.Composer())
	testValue(t, tt.Genre, m.Genre())
	testValue(t, tt.Lyrics, m.Lyrics())
	testValue(t, tt.Title, m.Title())
	testValue(t, tt.Year, m.Year())
	testValue(t, tt.Comment, m.Comment())

	disc, discTotal := m.Disc()
	testValue(t, tt.Disc, disc)
	testValue(t, tt.DiscTotal, discTotal)

	track, trackTotal := m.Track()
	testValue(t, tt.Track, track)
	testValue(t, tt.TrackTotal, trackTotal)
}

func testValue(t *testing.T, expected interface{}, found interface{}) {
	if expected != found {
		t.Errorf("expected '%v', found '%v'", expected, found)
	}
}
