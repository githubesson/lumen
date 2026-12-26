package discovery

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func sample(n int) []*song {
	tracks := make([]*song, n)
	for i := range tracks {
		tracks[i] = &song{
			id:     uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprint(i))),
			artist: fmt.Sprintf("Artist %d", i%8), genre: fmt.Sprintf("Genre %d", i%4),
			energy: -1,
		}
	}
	return tracks
}

func home(songs []*song, viewer uuid.UUID, now time.Time) ([]selection, selection) {
	today := now.UTC().Truncate(24 * time.Hour)
	artists, genres := affinities(songs, today)
	return dailySelections(dailyPicks(songs, viewer, today, artists, genres)), releaseRadar(songs, artists, today)
}

func TestDailyMixes(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	songs := sample(160)
	user := uuid.New()
	songs[0].favorite = true
	mixes, radar := home(songs, user, day)
	if len(mixes) != 3 || mixes[0].ids[0] != songs[0].id || len(radar.ids) != 0 {
		t.Fatalf("expected 3 daily mixes headed by the favorite and no radar, got %v and %v", mixes, radar)
	}
	seen := map[uuid.UUID]bool{}
	for i, m := range mixes {
		if m.id != fmt.Sprintf("daily-%d", i+1) || len(m.ids) != pageSize {
			t.Fatalf("bad mix: %+v", m)
		}
		for _, id := range m.ids {
			if seen[id] {
				t.Fatalf("repeated track: %s", id)
			}
			seen[id] = true
		}
	}
	slices.Reverse(songs)
	repeat, _ := home(songs, user, day.Add(23*time.Hour))
	if !reflect.DeepEqual(repeat, mixes) {
		t.Error("changed during the same UTC day")
	}
	tomorrow, _ := home(songs, user, day.Add(24*time.Hour))
	other, _ := home(songs, uuid.New(), day)
	if reflect.DeepEqual(tomorrow, mixes) || reflect.DeepEqual(other, mixes) {
		t.Error("shuffle should depend on both listener and calendar day")
	}
}

// The daily mixes stop ranking early. They must still pick what a full ranking
// would, whether or not one artist dominates or few songs are familiar.
func TestDiversifyLimit(t *testing.T) {
	const n, limit = 4000, 25
	rnd := rand.New(rand.NewPCG(1, 2))
	for _, familiar := range []int{0, 3, 40, n / 2, n} {
		for _, artists := range []int{1, 7, 900} {
			full := make([]ranked, n)
			for i := range full {
				s := &song{id: uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprint(i))), favorite: rnd.IntN(n) < familiar, album: uuid.UUID{byte(rnd.IntN(200))}}
				if a := rnd.IntN(artists + 1); a > 0 {
					s.artist = fmt.Sprint(a)
				}
				// Round some scores to get ties.
				full[i] = ranked{s, math.Round(rnd.Float64()*400) / 50}
			}
			limited := diversify(slices.Clone(full), limit)
			full = diversify(full, 0)
			seed := &song{}
			if !slices.Equal(interleave(seed, limited, limit), interleave(seed, full, limit)) {
				t.Errorf("%d familiar songs, %d artists: a limit changed the picks", familiar, artists)
			}
			if familiar == n/2 && artists == 900 && len(limited) > n/10 {
				t.Errorf("ranked %d of %d songs for %d", len(limited), n, limit)
			}
		}
	}
}

func TestDailyColdStart(t *testing.T) {
	for n := 0; n < 80; n++ {
		songs := sample(n)
		for _, s := range songs {
			s.artist = ""
		}
		mixes, r := home(songs, uuid.Nil, time.Now())
		if len(r.ids) > 0 {
			t.Error("no artist affinity yet")
		}
		if n == 0 {
			if len(mixes) > 0 {
				t.Error("empty catalog")
			}
			continue
		}
		if len(mixes) != 1 || len(mixes[0].ids) != min(pageSize, n) {
			t.Fatalf("size=%d: %v", n, mixes)
		}
	}
}

func TestReleaseRadar(t *testing.T) {
	day := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	songs := sample(9)
	for _, s := range songs {
		s.artist = "A"
		s.year = 2026
		s.added = day
	}
	songs[0].released = "2025-12-19" // 27 days ago
	songs[1].released = "2025-12-18"
	songs[2].released = "2026-01-16"
	songs[3].released = "2026-01-15"
	songs[4].released = "2026-01-15"
	songs[3].album = uuid.New()
	songs[4].album = songs[3].album
	songs[5].artist = "Unknown"
	songs[5].released = "2026-01-14"
	songs[6].year = 2010
	songs[7].released = "2026-02-31"
	fans := map[string]float64{"A": 1}
	r := releaseRadar(songs, fans, day)
	if len(r.ids) != 2 || (r.ids[0] != songs[3].id && r.ids[0] != songs[4].id) || r.ids[1] != songs[0].id {
		t.Fatalf("expected 2 releases in recency order, got %v", r.ids)
	}
	r = releaseRadar(songs[5:], fans, day)
	if !slices.Equal(r.ids, []uuid.UUID{songs[8].id}) || !strings.Contains(r.subtitle, "Recently added") {
		t.Fatalf("year-only fallback should be explicit: %+v", r)
	}
}

func TestRadioPages(t *testing.T) {
	for _, n := range []int{1, 2, 24, 25, 26, 50, 51, 100} {
		songs := sample(n)
		seed := songs[0]
		seen := make(map[uuid.UUID]bool)
		for page := 0; ; page++ {
			m := radioPage(radioOrder(songs, seed, 42), page)
			if page == 0 && m.ids[0] != seed.id {
				t.Fatal("first track must be the seed")
			}
			if len(m.ids) != min(pageSize, n-len(seen)) {
				t.Fatalf("size %d page %d returned %d", n, page, len(m.ids))
			}
			for _, id := range m.ids {
				if seen[id] {
					t.Fatalf("duplicate %s", id)
				}
				seen[id] = true
			}
			if m.next == 0 {
				break
			}
			if m.next != page+1 {
				t.Fatalf("unexpected continuation %d", m.next)
			}
			for _, s := range songs {
				if seen[s.id] {
					s.plays++
				}
			}
			slices.Reverse(songs)
		}
		if len(seen) != n {
			t.Fatalf("%d of %d songs", len(seen), n)
		}
		if len(radioPage(radioOrder(songs, seed, 42), 1<<30).ids) != 0 {
			t.Error("page past the end should be empty")
		}
	}
}

func TestRadioSimilarity(t *testing.T) {
	songs := sample(3)
	seed, match, other := songs[0], songs[1], songs[2]
	match.artist = seed.artist
	if radioOrder(songs, seed, 0)[1] != match.id {
		t.Fatal("artist affinity lost")
	}
	match.artist = "unknown"
	seed.energy, seed.brightness, seed.bpm = .3, .2, 105
	match.energy, match.brightness, match.bpm = .31, .22, 106
	other.energy, other.brightness, other.bpm = .9, .95, 165
	if radioOrder(songs, seed, 0)[1] != match.id {
		t.Fatal("audio similarity lost")
	}
}

func TestRadarGroupsRemoteOnlyAlbums(t *testing.T) {
	songs := sample(4)
	for _, s := range songs {
		s.released = "2026-03-16"
		s.artist = "One"
		s.tidalAlbum = "123"
		s.releaseTitle = "Album"
	}
	songs[2].tidalAlbum = "124" // Same title, different version
	songs[3].tidalAlbum = "125"
	songs[3].releaseTitle = "Another record"
	r := releaseRadar(songs, map[string]float64{"One": 2}, time.Date(2026, 3, 17, 0, 0, 0, 0, time.UTC))
	if len(r.ids) != 2 || !slices.Contains(r.ids, songs[3].id) {
		t.Fatalf("expected one song from each remote release, got %v", r.ids)
	}
}

func TestDailyMixVariety(t *testing.T) {
	songs := sample(90)
	seeds := dailySeeds(songs, nil, nil, 41)
	if len(seeds) != 3 || seeds[0].genre == seeds[1].genre || seeds[0].genre == seeds[2].genre || seeds[1].genre == seeds[2].genre {
		t.Fatalf("expected three distinct genres among equally scored artists: %v", seeds)
	}
	songs[0].plays = 1
	songs[1].plays = 0
	songs[2].plays = 1
	songs[3].plays = 0
	picks := interleave(songs[0], []ranked{{s: songs[2]}, {s: songs[1]}, {s: songs[3]}}, 4)
	if !slices.Equal(picks, songs[:4]) {
		t.Fatal("expected a familiar song followed by an unplayed one")
	}
}

func TestDailyMixAlternatesAfterUnplayedSeed(t *testing.T) {
	songs := sample(4)
	songs[1].plays = 1
	songs[3].favorite = true
	got := interleave(songs[0], []ranked{{s: songs[2]}, {s: songs[1]}, {s: songs[3]}}, 4)
	if !slices.Equal(got, songs) {
		t.Fatal("expected an unfamiliar seed followed by a familiar song")
	}
}

func TestDistinctTIDALAlbumsSharingLibraryAlbum(t *testing.T) {
	songs := sample(3)
	album := uuid.New()
	for i, s := range songs {
		s.album = album
		s.tidalAlbum = fmt.Sprint(i)
		s.released = "2026-03-16"
	}
	songs[2].tidalAlbum = songs[1].tidalAlbum
	if similarity(songs[0], songs[1]) != 0 || similarity(songs[1], songs[2]) != 1 {
		t.Fatal("album similarity must respect distinct TIDAL IDs")
	}
	r := releaseRadar(songs, map[string]float64{"Artist 0": 1, "Artist 1": 1, "Artist 2": 1}, time.Date(2026, 3, 17, 0, 0, 0, 0, time.UTC))
	if len(r.ids) != 2 || !slices.Contains(r.ids, songs[0].id) {
		t.Fatalf("distinct releases collapsed by library album: %v", r.ids)
	}
}
