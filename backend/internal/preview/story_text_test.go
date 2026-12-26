package preview

import (
	"fmt"
	"image"
	"strings"
	"testing"

	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// Exercise fractional widths, missing glyphs with a fallback advance, and
// kerning that makes "AV..." narrower than "A..." on every test machine.
type storyTextFace struct {
	font.Face
	advances int
}

func (f *storyTextFace) GlyphAdvance(r rune) (fixed.Int26_6, bool) {
	f.advances++
	switch r {
	case '.':
		return fixed.I(1) + 16, true
	case '界':
		return fixed.I(7), false
	}
	return fixed.I(5) + 16, true
}

func (*storyTextFace) Kern(left, right rune) fixed.Int26_6 {
	switch {
	case left == 'A' && right == 'V':
		return -fixed.I(1)
	case left == 'V' && right == '.':
		return -fixed.I(5)
	case left == '.' && right == '.':
		return -16
	}
	return 0
}

func TestEllipsizeTextMatchesMeasureString(t *testing.T) {
	face := &storyTextFace{}
	for _, input := range []string{
		"", " \t\n", "A", "AVATAR", "  AV AV  ", "\u2003界e\u0301🎵 A界V\t", "a\xffbcd界",
	} {
		text := strings.TrimSpace(input)
		runes := []rune(text)
		full := font.MeasureString(face, text).Ceil()
		for limit := -1; limit <= full+1; limit++ {
			want := "..."
			for i := 1; i < len(runes); i++ {
				candidate := string(runes[:i]) + "..."
				if font.MeasureString(face, candidate).Ceil() <= limit {
					want = candidate
				}
			}
			if full <= limit {
				want = text
			}
			if got := ellipsizeText(face, input, limit); got != want {
				t.Fatalf("ellipsizeText(%q, %d) = %q, want %q", input, limit, got, want)
			}
		}
	}
}

func TestEllipsizeTextLinearWork(t *testing.T) {
	face := &storyTextFace{}
	const n = 1500
	ellipsizeText(face, strings.Repeat("A", n), 630)
	if face.advances > 2*n+3 {
		t.Fatalf("measured %d glyphs for %d runes", face.advances, n)
	}
}

func BenchmarkStoryText(b *testing.B) {
	for _, names := range [][]string{replayDisplayFonts, replayRegularFonts, replaySemiboldFonts} {
		if _, err := storyFontFile(names); err != nil {
			b.Skipf("story fonts unavailable: %v", err)
		}
	}
	face, err := storyFontFace(replayDisplayFonts, 50)
	if err != nil {
		b.Fatal(err)
	}
	defer face.Close()
	img := image.NewRGBA(image.Rect(0, 0, 1080, 1920))
	const title = "Concertino Op. 11 II. Minuetto feat. "
	for _, n := range []int{15, 80, 300, 1500} {
		s := strings.Repeat(title, n/len(title)+1)[:n]
		b.Run(fmt.Sprintf("ellipsize-%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = ellipsizeText(face, s, 630)
			}
		})
		b.Run(fmt.Sprintf("drawStoryCard-%d", n), func(b *testing.B) {
			in := Input{Title: s, Artist: s}
			b.ReportAllocs()
			for b.Loop() {
				drawStoryCard(b.Context(), img, in)
			}
		})
	}
}
