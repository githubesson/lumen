// Package songmatch tells whether two songs are the same recording, going by
// their titles and artists.
package songmatch

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var (
	titlePartPattern = regexp.MustCompile(`[\[\]()]|\s[-\x{2013}\x{2014}]\s`)
	// Parts of a title that don't tell recordings apart. Any other, such as
	// "Live", "Instrumental" or "Remix", has to be in both titles.
	sameRecordingPattern = regexp.MustCompile(`(?i)^\s*(?:explicit|album version|bonus track|` +
		`(?:(?:\d{4}|digital(?:ly)?)\s+)*remaster(?:ed)?(?:\s+(?:\d{4}|version|edition))*)\s*$`)
	producerPattern    = regexp.MustCompile(`(?i)^\s*prod\b.*$`)
	titleCreditPattern = regexp.MustCompile(`(?i)^\s*(?:feat|ft|featuring|with)\b.*$|\s(?:feat\.?|ft\.|featuring)\s.*$`)
	// A credit that runs on into one of these isn't only a credit.
	recordingWordPattern = regexp.MustCompile(`(?i)\b(?:live|instrumental|karaoke|acoustic|demo|cover|(?:re)?mix(?:ed)?|edit|version|slowed|sped)\b`)
	performerPattern     = regexp.MustCompile(`(?i)[,&+;]|\s(?:/|and|(?-i:x))\s|(?:^|\s)(?:feat|ft|featuring|with)\b\.?`)
)

// Same reports whether two songs have the same title and performers. Remasters
// and explicit versions count as the same, other versions don't: "Levitating" by
// Dua Lipa and by Dua Lipa & DaBaby have the same length and different lyrics.
func Same(titleA, artistA, titleB, artistB string) bool {
	nameA, performersA := identity(titleA, artistA)
	nameB, performersB := identity(titleB, artistB)
	return nameA != "" && nameA == nameB && len(performersA) > 0 && slices.Equal(performersA, performersB)
}

var (
	placeholderTitle  = regexp.MustCompile(`^(?:(?:audio )?track ?\d*|untitled(?: \d+)?|unknown(?: title| track)?)$`)
	placeholderArtist = regexp.MustCompile(`^(?:unknown(?: artist)?|various(?: artists)?)$`)
)

// Named reports whether a title and artist say which song it is, unlike the
// "Track 01" by "Unknown Artist" that rippers fill in.
func Named(title, artist string) bool {
	title, artist = Comparable(title), Comparable(artist)
	return title != "" && !placeholderTitle.MatchString(title) &&
		artist != "" && !placeholderArtist.MatchString(artist)
}

// identity gives a song's name and its performers in a comparable form. Sources
// credit guests in either the title or the artist, so those named in the title
// are moved to the performers.
func identity(title, artist string) (string, []string) {
	if Comparable(artist) == "" {
		return "", nil
	}
	credits := []string{norm.NFKC.String(artist)}
	var name []string
	for _, part := range titlePartPattern.Split(norm.NFKC.String(title), -1) {
		if sameRecordingPattern.MatchString(part) || producerPattern.MatchString(part) {
			continue
		}
		name = append(name, titleCreditPattern.ReplaceAllStringFunc(part, func(credit string) string {
			if recordingWordPattern.MatchString(credit) {
				return credit
			}
			credits = append(credits, credit)
			return ""
		}))
	}
	var performers []string
	for _, credit := range credits {
		for _, performer := range performerPattern.Split(credit, -1) {
			if performer = strings.TrimPrefix(Comparable(performer), "the "); performer != "" {
				performers = append(performers, performer)
			}
		}
	}
	slices.Sort(performers)
	return Comparable(strings.Join(name, " ")), slices.Compact(performers)
}

// Comparable reduces a value to its lowercase letters and digits, without
// accents, so that spellings and punctuation don't matter.
func Comparable(value string) string {
	var comparable strings.Builder
	space := false
	for _, r := range norm.NFKD.String(strings.ToLower(value)) {
		switch {
		case unicode.Is(unicode.Mn, r):
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && comparable.Len() > 0 {
				comparable.WriteByte(' ')
			}
			comparable.WriteRune(r)
			space = false
		default:
			space = true
		}
	}
	return comparable.String()
}
