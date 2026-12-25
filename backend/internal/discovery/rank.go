// Package discovery builds per-listener mixes and seeded radio from the
// visible catalog. Recommendations need no audio scan or external service.
package discovery

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const pageSize = 25

// Only these features travel through ranking. In particular there is no
// per-song lookup of album art, aliases, history or audio files.
type song struct {
	id, album                          uuid.UUID
	artist, genre                      string
	year, plays                        int
	favorite                           bool
	added, played                      time.Time
	released, tidalAlbum, releaseTitle string
	bpm, energy, brightness            float64
}

func (s song) familiar() bool { return s.favorite || s.plays > 0 }

// SplitMix64 finalizer. Use the same shuffle across processes, and don't
// depend on the order in which the database returned rows.
func shuffle(x uint64) uint64 {
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func random(id uuid.UUID, seed uint64) float64 {
	return float64(shuffle(key(id)^seed)>>11) / (1 << 53)
}

func key(id uuid.UUID) uint64 {
	return binary.LittleEndian.Uint64(id[:8]) ^ binary.LittleEndian.Uint64(id[8:])
}

// Distinct TIDAL releases (especially compilations) can share the same
// library album, which is keyed by title and album artist.
type albumKey struct {
	tidal string
	local uuid.UUID
}

func (s song) albumKey() albumKey {
	if s.tidalAlbum != "" {
		return albumKey{tidal: s.tidalAlbum}
	}
	return albumKey{local: s.album}
}

// Missing analysis is neutral. Some tracks have no confident tempo estimate
// but still have usable energy and spectral brightness measurements.
func similarity(a, b *song) float64 {
	var score float64
	if a.artist != "" && a.artist == b.artist {
		score += 3
	}
	if a.genre != "" && a.genre == b.genre {
		score += 2
	}
	if album := a.albumKey(); album != (albumKey{}) && album == b.albumKey() {
		score += 1
	}
	if a.year > 0 && b.year > 0 {
		score += max(0, 1-math.Abs(float64(a.year)-float64(b.year))/10)
	}
	if a.energy >= 0 && b.energy >= 0 {
		score += 1.5 - 2*math.Abs(a.energy-b.energy) - math.Abs(a.brightness-b.brightness)
	}
	if a.bpm > 0 && b.bpm > 0 {
		score += max(-.5, 1-math.Abs(a.bpm-b.bpm)/15)
	}
	return score
}

type ranked struct {
	s     *song
	score float64
}

func sortScores(list []ranked) {
	slices.SortFunc(list, func(a, b ranked) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return bytes.Compare(a.s.id[:], b.s.id[:])
	})
}

// A second pass spaces out repeat artists and albums. A catalog of a single
// artist can still fill the queue, and tracks never disappear at page breaks.
// With a limit, the result may end early, but still starts with the limit best
// familiar and the limit best unfamiliar songs in the order of a full ranking.
func diversify(list []ranked, limit int) []ranked {
	unseen := map[bool]int{}
	if limit > 0 {
		for _, r := range list {
			unseen[r.s.familiar()]++
		}
	}
	sortScores(list)
	artists := make(map[string]int)
	albums := make(map[albumKey]int)
	best := map[bool][]float64{} // ascending, at most limit
	// The second pass only lowers scores. A song whose own score is below the
	// limit best already seen can't join them, nor can the songs after it.
	settled := func(familiar bool, score float64) bool {
		return unseen[familiar] == 0 || len(best[familiar]) == limit && score < best[familiar][0]
	}
	for i, r := range list {
		if limit > 0 && settled(true, r.score) && settled(false, r.score) {
			list = list[:i]
			break
		}
		if name := r.s.artist; name != "" {
			list[i].score -= float64(artists[name]) * .85
			artists[name]++
		}
		if album := r.s.albumKey(); album != (albumKey{}) {
			list[i].score -= float64(albums[album]) * 1.35
			albums[album]++
		}
		if limit > 0 {
			group := r.s.familiar()
			unseen[group]--
			at, _ := slices.BinarySearch(best[group], list[i].score)
			best[group] = slices.Insert(best[group], at, list[i].score)
			if len(best[group]) > limit {
				best[group] = best[group][1:]
			}
		}
	}
	sortScores(list)
	return list
}

type selection struct {
	id, title, subtitle string
	ids                 []uuid.UUID
	next                int
}

func radioOrder(songs []*song, seed *song, salt uint64) []uuid.UUID {
	list := make([]ranked, 0, len(songs))
	for _, s := range songs {
		if s.id == seed.id {
			continue
		}
		// Exclude listening counts and clock time: playing the first page
		// should never move tracks into or out of the next page.
		list = append(list, ranked{s, similarity(seed, s) + random(s.id, salt)*1.5})
	}
	list = diversify(list, 0)
	order := make([]uuid.UUID, 1, len(list)+1)
	order[0] = seed.id
	for _, r := range list {
		order = append(order, r.s.id)
	}
	return order
}

func radioPage(order []uuid.UUID, page int) selection {
	out := selection{id: "radio", title: "Song Radio"}
	if page < 0 || page > len(order)/pageSize {
		return out
	}
	end := min((page+1)*pageSize, len(order))
	out.ids = order[page*pageSize : end]
	if end < len(order) {
		out.next = page + 1
	}
	return out
}

func affinities(songs []*song, today time.Time) (map[string]float64, map[string]float64) {
	artists := make(map[string]float64)
	genres := make(map[string]float64)
	for _, s := range songs {
		if !s.familiar() {
			continue
		}
		weight := math.Log1p(float64(s.plays))
		if s.favorite {
			weight += 3
		}
		if s.played.After(today.AddDate(0, 0, -30)) {
			weight++
		}
		if s.artist != "" {
			artists[s.artist] += weight
		}
		if s.genre != "" {
			genres[s.genre] += weight
		}
	}
	return artists, genres
}

func dailyPicks(songs []*song, viewer uuid.UUID, today time.Time, artists, genres map[string]float64) [][]uuid.UUID {
	salt := key(viewer) ^ shuffle(uint64(today.Unix()))
	seeds := dailySeeds(songs, artists, genres, salt)
	mixes := make([][]uuid.UUID, len(seeds))
	used := make(map[uuid.UUID]bool)
	for _, seed := range seeds {
		used[seed.id] = true
	}
	recent := today.AddDate(0, 0, -2)
	for i, seed := range seeds {
		list := make([]ranked, 0, len(songs))
		for _, s := range songs {
			if used[s.id] {
				continue
			}
			score := similarity(seed, s) + min(2, math.Log1p(artists[s.artist])) + random(s.id, salt^key(seed.id))*3
			if s.favorite {
				score += 1
			}
			if s.played.After(recent) {
				score -= 2
			}
			list = append(list, ranked{s, score})
		}
		size := min(pageSize, len(songs)/len(seeds))
		selected := interleave(seed, diversify(list, size), size)
		for _, s := range selected {
			mixes[i] = append(mixes[i], s.id)
			used[s.id] = true
		}
	}
	return mixes
}

// Titles come from the original slot, even if a different mix has lost all
// its tracks. Build the subtitle from current, accessible artist credits.
func dailySelections(picks [][]uuid.UUID) []selection {
	out := make([]selection, len(picks))
	for i, ids := range picks {
		n := strconv.Itoa(i + 1)
		out[i] = selection{id: "daily-" + n, title: "Daily Mix " + n, ids: ids}
	}
	return out
}

func dailySubtitle(tracks []Track) string {
	names := make([]string, 0, 3)
	for _, t := range tracks {
		if t.Artist != "" && !slices.Contains(names, t.Artist) {
			names = append(names, t.Artist)
			if len(names) == 3 {
				break
			}
		}
	}
	if len(names) == 0 {
		return "From your library"
	}
	return strings.Join(names, ", ")
}

// Choose a different artist for each mix. Favor a range of genres when
// similarly popular artists compete, with a rotating sample for new users.
func dailySeeds(songs []*song, artists, genres map[string]float64, salt uint64) []*song {
	anchors := make([]ranked, 0, len(songs))
	for _, s := range songs {
		score := math.Log1p(artists[s.artist]) + .5*math.Log1p(genres[s.genre]) + random(s.id, salt)
		if s.familiar() {
			score += 2
		}
		anchors = append(anchors, ranked{s, score})
	}
	sortScores(anchors)
	var seeds []*song
	for range min(3, max(1, len(songs)/12)) {
		var best *song
		score := -math.MaxFloat64
		for _, r := range anchors {
			if r.score <= score {
				break
			}
			if slices.ContainsFunc(seeds, func(a *song) bool { return a.artist == r.s.artist }) {
				continue
			}
			adjusted := r.score
			if slices.ContainsFunc(seeds, func(a *song) bool { return a.genre == r.s.genre }) {
				adjusted -= 1.5
			}
			if adjusted > score {
				best, score = r.s, adjusted
			}
		}
		if best == nil {
			break
		}
		seeds = append(seeds, best)
	}
	return seeds
}

// Alternate between discoveries and familiar music whenever possible, keeping
// the ranking within each group. One group can fill in for the other.
func interleave(seed *song, list []ranked, size int) []*song {
	known, fresh := make([]*song, 0, size), make([]*song, 0, size)
	for _, r := range list {
		q := &fresh
		if r.s.familiar() {
			q = &known
		}
		if len(*q) < size {
			*q = append(*q, r.s)
		}
		if len(known) == size && len(fresh) == size {
			break
		}
	}
	selected := []*song{seed}
	for len(selected) < size && (len(known) > 0 || len(fresh) > 0) {
		if len(fresh) == 0 || len(known) > 0 && !selected[len(selected)-1].familiar() {
			selected = append(selected, known[0])
			known = known[1:]
		} else {
			selected = append(selected, fresh[0])
			fresh = fresh[1:]
		}
	}
	return selected
}

func releaseRadar(songs []*song, artists map[string]float64, today time.Time) selection {
	out := selection{id: "release-radar", title: "Release Radar", subtitle: "New releases from artists you listen to"}
	start := today.AddDate(0, 0, -27)
	var releases, additions []ranked
	for _, s := range songs {
		if artists[s.artist] == 0 {
			continue
		}
		if s.released != "" {
			date, err := time.Parse(time.DateOnly, s.released)
			if err == nil && !date.Before(start) && !date.After(today) {
				// Prefer an unplayed local song when choosing among the
				// tracks of the same release. Remote rows have no local add time.
				score := float64(date.Unix())
				if s.added.Unix() > 0 {
					score += 2
				}
				if !s.familiar() {
					score++
				}
				releases = append(releases, ranked{s, score})
			}
		} else if s.year == today.Year() && !s.added.Before(start) && s.added.Before(today.AddDate(0, 0, 1)) {
			additions = append(additions, ranked{s, float64(s.added.Unix())})
		}
	}
	// A file timestamp is never a release date. Keep the two feeds separate
	// even when that means returning fewer than a full page.
	if len(releases) == 0 && len(additions) > 0 {
		releases = additions
		out.subtitle = "Recently added from this year’s releases by artists you play"
	}
	sortScores(releases)
	// A materialized TIDAL track can lack a library album id. Group those
	// by remote album too, and collapse alternate versions when the cached
	// artist, title and full date agree.
	albums := make(map[albumKey]bool)
	versions := make(map[string]bool)
	for _, r := range releases {
		s := r.s
		version := s.artist + "\x00" + strings.ToLower(s.releaseTitle) + "\x00" + s.released
		album := s.albumKey()
		if (album != (albumKey{}) && albums[album]) || (s.releaseTitle != "" && s.released != "" && versions[version]) {
			continue
		}
		albums[album] = true
		versions[version] = true
		out.ids = append(out.ids, r.s.id)
		if len(out.ids) == pageSize {
			break
		}
	}
	return out
}
