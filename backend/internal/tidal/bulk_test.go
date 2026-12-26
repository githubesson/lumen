package tidal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCatalog answers track lookups and counts them. Its hook, when set, runs
// first and may answer the request itself.
type fakeCatalog struct {
	*Client
	hook func(w http.ResponseWriter, r *http.Request, id string) (answered bool)

	mu               sync.Mutex
	lookups          []string
	inFlight, atOnce int
}

func trackJSON(id string) string {
	return fmt.Sprintf(`{"id":%s,"title":"Song %s","version":"Live","duration":200,"trackNumber":3,"volumeNumber":1,"isrc":"USABC%s","artist":{"name":"Artist"},"artists":[{"name":"Artist"},{"name":"Guest"}],"album":{"id":7,"title":"Record","cover":"a-b"}}`, id, id, id)
}

func newFakeCatalog(t *testing.T) *fakeCatalog {
	f := &fakeCatalog{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		switch r.URL.Path {
		case "/info/":
			f.mu.Lock()
			f.lookups = append(f.lookups, id)
			f.inFlight++
			f.atOnce = max(f.atOnce, f.inFlight)
			f.mu.Unlock()
			defer func() {
				f.mu.Lock()
				f.inFlight--
				f.mu.Unlock()
			}()
			if f.hook != nil && f.hook(w, r, id) {
				return
			}
			fmt.Fprintf(w, `{"data":%s}`, trackJSON(id))
		case "/album/":
			// The album knows more than its items say: a lookup of one of
			// them wouldn't report the album artist either.
			fmt.Fprintf(w, `{"data":{"id":7,"title":"Record","cover":"a-b","numberOfTracks":3,"artist":{"name":"Various Artists"},"items":[{"type":"track","item":%s},{"type":"video","item":%s},{"type":"track","item":{"id":13,"title":"No details"}}]}}`, trackJSON("11"), trackJSON("12"))
		case "/search/":
			fmt.Fprintf(w, `{"data":{"items":[%s]}}`, trackJSON("21"))
		case "/lumen/artist":
			fmt.Fprintf(w, `{"albums":{"items":[]},"tracks":[%s],"failed_sections":[]}`, trackJSON("31"))
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	t.Cleanup(server.Close)
	f.Client = NewClient(Config{HifiAPIURL: server.URL})
	return f
}

func (f *fakeCatalog) counts() (lookups, atOnce int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.lookups), f.atOnce
}

func numbered(from, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = strconv.Itoa(from + i)
	}
	return ids
}

func trackIDs(tracks []Track) []string {
	ids := make([]string, len(tracks))
	for i, t := range tracks {
		ids[i] = t.ID
	}
	return ids
}

func TestTracksReusesWhatTIDALJustListed(t *testing.T) {
	ctx := context.Background()
	f := newFakeCatalog(t)
	if _, err := f.Album(ctx, "7", 100, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.SearchTracks(ctx, "song", 25, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ArtistReleases(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	listed := []string{"31", "11", "21"}
	got, err := f.Tracks(ctx, listed)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := f.counts(); n != 0 {
		t.Errorf("listed tracks took %d lookups, want none", n)
	}
	for i, id := range listed {
		want, err := f.Track(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		want.MaxQuality = "" // a stream hint, not saved with a track
		if !reflect.DeepEqual(got[i], want) {
			t.Errorf("listed track %s = %+v, a lookup says %+v", id, got[i], want)
		}
	}
	// Nothing but a number is looked up, so nothing else may skip that either.
	bad := got[0]
	bad.ID = "31a"
	f.remember([]Track{bad})
	if tracks, err := f.Tracks(ctx, []string{"31a"}); !errors.Is(err, ErrInvalidID) {
		t.Errorf("a listing with a bad id gave %v, %v, want ErrInvalidID", tracks, err)
	}
	// A video, and an item listed without its album or performers.
	before, _ := f.counts()
	if _, err := f.Tracks(ctx, []string{"12", "13"}); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.counts(); n != before+2 {
		t.Errorf("%d lookups for unusable listings, want 2", n-before)
	}
}

func TestRecentTracksAreBounded(t *testing.T) {
	c := NewClient(Config{})
	track := func(id int) Track {
		return Track{ID: strconv.Itoa(id), Title: "t", ISRC: "i", AlbumID: "7", AlbumTitle: "a", CoverID: "c", Artists: []string{"x"}}
	}
	for page := range 2 * maxRecentTracks / 100 {
		tracks := make([]Track, 100)
		for i := range tracks {
			tracks[i] = track(page*100 + i)
		}
		c.remember(tracks)
		if _, ok := c.recentTrack(tracks[99].ID); !ok {
			t.Fatal("the last listed track was not kept")
		}
	}
	if len(c.recent) != maxRecentTracks {
		t.Errorf("%d tracks kept, want %d", len(c.recent), maxRecentTracks)
	}
	for id, r := range c.recent {
		r.at = r.at.Add(-recentTrackTTL)
		c.recent[id] = r
		if _, ok := c.recentTrack(id); ok {
			t.Fatal("an old listing was reused")
		}
	}
	c.remember([]Track{track(1)})
	if len(c.recent) != 1 {
		t.Errorf("%d tracks kept after the rest expired, want 1", len(c.recent))
	}
}

func TestTracksLooksUpAFewAtATimeInOrder(t *testing.T) {
	f := newFakeCatalog(t)
	f.hook = func(_ http.ResponseWriter, _ *http.Request, id string) bool {
		if id == "1" {
			time.Sleep(50 * time.Millisecond)
			if _, atOnce := f.counts(); atOnce != 1 {
				t.Error("the first lookup did not go alone")
			}
		}
		n, _ := strconv.Atoi(id)
		time.Sleep(time.Duration(n%5) * time.Millisecond)
		return false
	}
	ids := numbered(1, 40)
	tracks, err := f.Tracks(context.Background(), ids)
	if err != nil || !reflect.DeepEqual(trackIDs(tracks), ids) {
		t.Fatalf("got %v, %v", trackIDs(tracks), err)
	}
	if n, atOnce := f.counts(); n != len(ids) || atOnce < 2 || atOnce > trackLookups {
		t.Errorf("%d lookups, up to %d at once, want %d and 2 to %d", n, atOnce, len(ids), trackLookups)
	}
}

func TestTracksReportsTheFirstFailureInOrder(t *testing.T) {
	f := newFakeCatalog(t)
	laterFailed := make(chan struct{})
	f.hook = func(w http.ResponseWriter, r *http.Request, id string) bool {
		switch id {
		case "6":
			<-laterFailed // fails after track 7 has
			time.Sleep(20 * time.Millisecond)
			http.Error(w, `{"detail":"first in order"}`, http.StatusForbidden)
		case "7":
			http.Error(w, `{"detail":"first in time"}`, http.StatusForbidden)
			close(laterFailed)
		case "8", "9", "10":
			// Not needed any more: must be let go rather than waited for.
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Errorf("lookup %s was left running", id)
			}
		default:
			return false
		}
		return true
	}
	tracks, err := f.Tracks(context.Background(), numbered(1, 40))
	if !reflect.DeepEqual(trackIDs(tracks), numbered(1, 5)) || err == nil || !strings.Contains(err.Error(), "first in order") {
		t.Fatalf("got %v, %v", trackIDs(tracks), err)
	}
	if n, _ := f.counts(); n > 6+trackLookups {
		t.Errorf("%d lookups for a request that failed at its 6th track", n)
	}
}

// hifi-api has already retried and backed off by the time it passes a 429 on.
func TestTracksStopsWhenTIDALIsLimiting(t *testing.T) {
	f := newFakeCatalog(t)
	f.hook = func(w http.ResponseWriter, _ *http.Request, _ string) bool {
		http.Error(w, `{"detail":"Upstream API error"}`, http.StatusTooManyRequests)
		return true
	}
	if tracks, err := f.Tracks(context.Background(), numbered(1, 40)); err == nil || len(tracks) != 0 {
		t.Fatalf("got %v, %v", tracks, err)
	}
	if n, _ := f.counts(); n != 1 {
		t.Errorf("%d lookups while rate limited, want 1", n)
	}
}

func TestTracksStopsWithItsRequest(t *testing.T) {
	f := newFakeCatalog(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.hook = func(_ http.ResponseWriter, r *http.Request, id string) bool {
		if n, _ := strconv.Atoi(id); n < 6 {
			return false
		}
		cancel()
		<-r.Context().Done()
		return true
	}
	tracks, err := f.Tracks(ctx, numbered(1, 40))
	if err == nil || len(tracks) > 5 {
		t.Fatalf("got %v, %v", trackIDs(tracks), err)
	}
	if n, _ := f.counts(); n > 5+trackLookups {
		t.Errorf("%d lookups, some after the request was dropped", n)
	}
}
