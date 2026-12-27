package preview

import "math"

func clampF(v, lo, hi float64) float64 {
	return math.Max(lo, math.Min(hi, v))
}

func clamp01(v float64) float64 {
	return clampF(v, 0, 1)
}

func clamp255(v float64) int {
	return int(math.Round(clampF(v, 0, 255)))
}
