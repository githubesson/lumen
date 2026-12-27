package handlers

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"io"
	"math"

	xdraw "golang.org/x/image/draw"

	"github.com/githubesson/lumen/internal/colormath"
	"github.com/githubesson/lumen/internal/imagesafe"
	"github.com/githubesson/lumen/internal/library"
)

// accentColorForTrack picks the accent from local cover storage when the
// track has a stored cover, falling back to the remote CDN artwork for
// materialized streamed (TIDAL) rows.
func (h *Share) accentColorForTrack(ctx context.Context, t *library.TrackDetail) string {
	if c := h.accentColorForCover(ctx, t.CoverArtPath); c != "" {
		return c
	}
	if t.CoverURL == "" {
		return ""
	}
	u, err := allowedRemoteCoverURL(t.CoverURL)
	if err != nil {
		return ""
	}
	data, _, err := coverCache.fetchCached(u)
	if err != nil {
		return ""
	}
	return decodeAccent(ctx, bytes.NewReader(data))
}

func (h *Share) accentColorForCover(ctx context.Context, coverKey string) string {
	if coverKey == "" || h.Storage == nil {
		return ""
	}
	body, _, err := h.Storage.Get(ctx, coverKey)
	if err != nil {
		return ""
	}
	defer body.Close()

	return decodeAccent(ctx, body)
}

func decodeAccent(ctx context.Context, body io.Reader) string {
	src, release, err := imagesafe.Decode(ctx, body)
	if err != nil {
		return ""
	}
	defer release()
	raw, ok := extractAccentFromImage(src)
	if !ok {
		return ""
	}
	return oklchToHex(clampAccentDark(raw))
}

func extractAccentFromImage(src image.Image) (colormath.OKLCH, bool) {
	const size = 32
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Src, nil)

	var best colormath.OKLCH
	var fallback colormath.OKLCH
	bestScore := math.Inf(-1)
	fallbackScore := math.Inf(-1)
	hasBest := false
	hasFallback := false

	for y := 0; y < size; y++ {
		row := y * dst.Stride
		for x := 0; x < size; x++ {
			i := row + x*4
			a := dst.Pix[i+3]
			if a < 200 {
				continue
			}
			c := colormath.FromSRGB(float64(dst.Pix[i]), float64(dst.Pix[i+1]), float64(dst.Pix[i+2]))
			if c.L < 0.15 || c.L > 0.92 {
				continue
			}
			score := c.C * (1 - math.Abs(c.L-0.55))
			if c.C >= 0.08 && score > bestScore {
				bestScore = score
				best = c
				hasBest = true
			}
			if score > fallbackScore {
				fallbackScore = score
				fallback = c
				hasFallback = true
			}
		}
	}
	if hasBest {
		return best, true
	}
	return fallback, hasFallback
}

func clampAccentDark(raw colormath.OKLCH) colormath.OKLCH {
	const targetL = 0.72
	const targetC = 0.17
	l := math.Max(targetL-0.04, math.Min(targetL+0.04, raw.L))
	c := math.Max(0.08, math.Min(targetC+0.04, raw.C))
	return colormath.OKLCH{L: l, C: c, H: raw.H}
}

func oklchToHex(c colormath.OKLCH) string {
	rgb := colormath.ToSRGB(c)
	return fmt.Sprintf("#%02x%02x%02x", byte(math.Round(rgb.R)), byte(math.Round(rgb.G)), byte(math.Round(rgb.B)))
}
