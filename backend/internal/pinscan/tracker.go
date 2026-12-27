package pinscan

import (
	"fmt"
	"strings"

	"github.com/githubesson/lumen/internal/library"
)

// FieldText formats a field from a tracker response. Both clients use
// json.Decoder.UseNumber, so fmt.Sprint preserves the original number text.
func FieldText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

// TrackContext holds the credits and tags inferred from a tracker row.
type TrackContext struct {
	Title       string
	Artist      string
	AlbumArtist string
	Album       string
	Year        int
	Genre       string
	Composer    string
	Comment     string
	Featured    []string
	// OneOfMany marks a file that is one of several its tracker link stood
	// for (a lastshare share or pixeldrain list). The row's title names none
	// of them in particular, so every tag but the title applies.
	OneOfMany bool
}

// Patch applies only the tags supplied by the tracker.
func (tc TrackContext) Patch() library.TrackPatch {
	artists := []string{}
	if tc.AlbumArtist != "" {
		artists = append(artists, tc.AlbumArtist)
	}
	artists = append(artists, tc.Featured...)
	if len(artists) == 0 && tc.Artist != "" {
		artists = append(artists, tc.Artist)
	}
	patch := library.TrackPatch{}
	if !tc.OneOfMany {
		patch.Title = &tc.Title
	}
	if tc.Year > 0 {
		patch.Year = &tc.Year
	}
	if tc.Genre != "" {
		patch.Genre = &tc.Genre
	}
	if tc.Composer != "" {
		patch.Composer = &tc.Composer
	}
	if tc.Comment != "" {
		patch.Comments = &tc.Comment
	}
	if len(artists) > 0 {
		patch.Artists = &artists
	}
	if tc.Album != "" {
		patch.AlbumTitle = &tc.Album
		if tc.AlbumArtist != "" {
			patch.AlbumArtist = &tc.AlbumArtist
		}
	}
	return patch
}
