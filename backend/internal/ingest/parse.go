package ingest

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/githubesson/lumen/internal/thirdparty/tag"
)

// Metadata is the normalized subset of tags we care about.
type Metadata struct {
	Title       string
	Artists     []ArtistRef // ordered; first is primary, rest are featured by default
	AlbumArtist string
	Album       string
	TrackNo     int
	TrackTotal  int
	DiscNo      int
	DiscTotal   int
	Year        int
	Genre       string
	Composer    string
	Comment     string
	ISRC        string // normalized, "" when absent or malformed
	Format      string // "MP3", "FLAC", "M4A", "OGG", "WAV", ...
	Picture     *Picture
	Untitled    bool // Title is the file's name, for lack of a tag
}

type ArtistRef struct {
	Name string
	Role string // "primary" | "featured" | "composer"
}

type Picture struct {
	MIMEType string
	Data     []byte
}

var supportedExt = map[string]bool{
	".mp3":  true,
	".flac": true,
	".m4a":  true,
	".mp4":  true,
	".ogg":  true,
	".opus": true,
	".wav":  true,
	".aac":  true,
	".webm": true,
}

// IsSupported returns true if the file extension is one we attempt to ingest.
func IsSupported(path string) bool {
	return supportedExt[strings.ToLower(filepath.Ext(path))]
}

// SupportedExtensions returns the ingest whitelist in stable order.
func SupportedExtensions() []string {
	out := make([]string, 0, len(supportedExt))
	for ext := range supportedExt {
		out = append(out, ext)
	}
	sort.Strings(out)
	return out
}

// ParseFile reads metadata from the file at path.
func ParseFile(path string) (*Metadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parse(newBufferedReadSeeker(f), path)
}

func parse(rs io.ReadSeeker, path string) (*Metadata, error) {
	m, err := readTags(rs)
	if err != nil {
		// tag.ErrNoTagsFound is fine for WAV and similar — fall back to filename.
		if errors.Is(err, tag.ErrNoTagsFound) || strings.Contains(err.Error(), "no tags") || fallbackOnlyContainer(path) {
			return fallbackFromFilename(path), nil
		}
		return nil, fmt.Errorf("read tags: %w", err)
	}
	return fromTags(m, path)
}

// readTags is tag.ReadFrom with a panic turned into an error. The parser
// reads untrusted files: uploads on the request goroutine, and files dropped
// into watched folders off it. Our fork is hardened against the crafted
// files we know of, but a bug left in it must fail that one file, not the
// whole upload batch or the server.
func readTags(rs io.ReadSeeker) (m tag.Metadata, err error) {
	defer recoverTagPanic(&err)
	return tag.ReadFrom(rs)
}

// recoverTagPanic, deferred, turns a panic in the tag library into *err.
func recoverTagPanic(err *error) {
	if p := recover(); p != nil {
		slog.Error("tag parser panicked", "panic", p, "stack", string(debug.Stack()))
		*err = fmt.Errorf("tag parser panic: %v", p)
	}
}

// fromTags normalizes what the tag library read. Its accessors parse too
// (genre references, track "3/12"), so a panic in them is caught as well.
func fromTags(m tag.Metadata, path string) (_ *Metadata, err error) {
	defer recoverTagPanic(&err)
	tr, trTotal := m.Track()
	dsc, dscTotal := m.Disc()

	md := &Metadata{
		Title:       strings.TrimSpace(m.Title()),
		AlbumArtist: strings.TrimSpace(m.AlbumArtist()),
		Album:       strings.TrimSpace(m.Album()),
		TrackNo:     tr,
		TrackTotal:  trTotal,
		DiscNo:      dsc,
		DiscTotal:   dscTotal,
		Year:        m.Year(),
		Genre:       strings.TrimSpace(m.Genre()),
		Composer:    composerTag(m),
		Comment:     strings.TrimSpace(m.Comment()),
		ISRC:        isrcTag(m.Raw()),
		Format:      string(m.Format()),
	}
	md.Artists = splitArtists(m.Artist(), md.Composer)

	if p := m.Picture(); p != nil {
		md.Picture = &Picture{MIMEType: p.MIMEType, Data: append([]byte(nil), p.Data...)}
	}
	if md.Title == "" {
		md.Untitled = true
		md.Title = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return md, nil
}

func fallbackFromFilename(path string) *Metadata {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return &Metadata{
		Title:    base,
		Untitled: true,
		Format:   strings.TrimPrefix(strings.ToUpper(filepath.Ext(path)), "."),
	}
}

func fallbackOnlyContainer(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".webm":
		return true
	}
	return false
}

// composerTag is the file's composer tag. For Vorbis comments (FLAC, Ogg) the
// tag library falls back to PERFORMER and then ARTIST when there's no
// COMPOSER, which would credit the performer as composer; only a COMPOSER
// comment counts.
func composerTag(m tag.Metadata) string {
	if m.Format() == tag.VORBIS {
		c, _ := m.Raw()["composer"].(string)
		return strings.TrimSpace(c)
	}
	return strings.TrimSpace(m.Composer())
}

// isrcTag is the file's ISRC: ID3's TSRC (TRC in v2.2), the Vorbis ISRC
// comment, or iTunes' ----:ISRC atom. The tag library has no accessor for it.
func isrcTag(raw map[string]interface{}) string {
	for _, key := range []string{"TSRC", "TRC", "isrc", "ISRC"} {
		if v, ok := raw[key].(string); ok {
			if isrc := NormalizeISRC(v); isrc != "" {
				return isrc
			}
		}
	}
	return ""
}

// NormalizeISRC returns an ISRC in its compact upper-case form
// (CCXXXYYNNNNN), or "" when s isn't one. Hyphens, spaces and stray bytes
// around the code (MP4 atoms keep a locale prefix) are dropped.
func NormalizeISRC(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	code := b.String()
	if len(code) != 12 {
		return ""
	}
	for i, r := range code {
		letter := r >= 'A' && r <= 'Z'
		// Country code: two letters; year and designation: digits.
		if (i < 2 && !letter) || (i >= 5 && letter) {
			return ""
		}
	}
	return code
}

// splitArtists parses combined artist strings like "Alice feat. Bob & Carol"
// into ordered ArtistRefs. The first entry is the primary; later entries are
// featured. Composer is added separately if set.
func splitArtists(raw, composer string) []ArtistRef {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// Normalize common feat. markers to a single splitter.
	replacers := []string{
		" feat. ", "|",
		" feat ", "|",
		" ft. ", "|",
		" ft ", "|",
		" featuring ", "|",
		" vs. ", "|",
		" vs ", "|",
		" & ", "|",
		" x ", "|",
		", ", "|",
	}
	norm := raw
	for i := 0; i < len(replacers); i += 2 {
		norm = strings.ReplaceAll(norm, replacers[i], replacers[i+1])
	}
	parts := strings.Split(norm, "|")
	out := make([]ArtistRef, 0, len(parts))
	seen := map[string]bool{}
	for i, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		role := "featured"
		if i == 0 {
			role = "primary"
		}
		out = append(out, ArtistRef{Name: name, Role: role})
	}
	if composer != "" && composer != raw {
		key := strings.ToLower(composer)
		if !seen[key] {
			out = append(out, ArtistRef{Name: composer, Role: "composer"})
		}
	}
	return out
}
