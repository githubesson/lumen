package tidal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// playlistHost serves one track's playlists: a master with one variant, which
// lists the given entries.
type playlistHost struct {
	hifi     *httptest.Server
	attrs    atomic.Pointer[string]
	resolved atomic.Int32
	masters  atomic.Int32
	variants atomic.Int32
	refuse   atomic.Bool
	refuseIn atomic.Bool                   // only the variant, not the master
	hold     atomic.Pointer[chan struct{}] // hifi-api answers when it closes
	entries  []string
}

func newPlaylistHost(t *testing.T, entries ...string) *playlistHost {
	h := &playlistHost{entries: entries}
	attrs := "BANDWIDTH=900000"
	h.attrs.Store(&attrs)
	h.hifi = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold := h.hold.Load(); hold != nil {
			<-*hold
		}
		if h.refuse.Load() {
			http.Error(w, `{"detail":"no"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"data":{"attributes":{"formats":["FLAC"],"uri":"https://fake.audio.tidal.com/%s/master.m3u8?t=%d"}}}}`,
			r.URL.Query().Get("id"), h.resolved.Add(1))
	}))
	t.Cleanup(h.hifi.Close)
	return h
}

func (h *playlistHost) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	switch {
	case h.refuse.Load(), h.refuseIn.Load() && strings.HasSuffix(r.URL.Path, "/main.m3u8"):
		w.WriteHeader(http.StatusForbidden)
	case strings.HasSuffix(r.URL.Path, "/master.m3u8"):
		h.masters.Add(1)
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:%s\nmain.m3u8?%s\n", *h.attrs.Load(), r.URL.RawQuery)
	default:
		h.variants.Add(1)
		fmt.Fprintf(w, "#EXTM3U\n#EXTINF:4,\n%s?%s\n", strings.Join(h.entries, "?"+r.URL.RawQuery+"\n#EXTINF:4,\n"), r.URL.RawQuery)
	}
	return w.Result(), nil
}

func (h *playlistHost) client() *Client {
	return NewClient(Config{HifiAPIURL: h.hifi.URL, MediaClient: &http.Client{Transport: h}})
}

// names plays a track and returns what its segments go by.
func (h *playlistHost) names(t *testing.T, c *Client, id string) []string {
	t.Helper()
	var out []string
	links := HLSLinks{
		Named: func(name string) string { out = append(out, name); return name },
		Raw:   func(string) string { t.Error("a playlist without names"); return "" },
	}
	resp, err := c.NamedHLSResponse(context.Background(), id, nil, links)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	variant, err := c.HLSEntry(context.Background(), id, out[0])
	if err != nil {
		t.Fatal(err)
	}
	out = nil
	if resp, err = c.HLSEntryResponse(context.Background(), variant, nil, links); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return out
}

// age makes everything the client got from TIDAL older.
func age(c *Client, by time.Duration) {
	c.mu.Lock()
	for key, cached := range c.streamCache {
		cached.ExpiresAt = cached.ExpiresAt.Add(-by)
		c.streamCache[key] = cached
	}
	c.mu.Unlock()
	c.names.mu.Lock()
	defer c.names.mu.Unlock()
	for _, t := range c.names.tracks {
		t.refreshed, t.searched = t.refreshed.Add(-by), t.searched.Add(-by)
		for name, entry := range t.entries {
			entry.at = entry.at.Add(-by)
			t.entries[name] = entry
		}
	}
}

func TestHLSNamesStandForTheAudio(t *testing.T) {
	h := newPlaylistHost(t, "0.mp4", "1.mp4")
	c := h.client()
	first := h.names(t, c, "1")
	if len(first) != 2 || first[0] == first[1] {
		t.Fatalf("names = %v", first)
	}
	age(c, time.Hour)
	if again := h.names(t, c, "1"); h.resolved.Load() != 2 || again[0] != first[0] || again[1] != first[1] {
		t.Errorf("a new signature changed the names from %v to %v", first, again)
	}
	if other := h.names(t, c, "2"); other[0] == first[0] {
		t.Error("two tracks share a name")
	}
	quality := h.client()
	quality.cfg.Quality = "HIGH"
	if other := h.names(t, quality, "1"); other[0] == first[0] {
		t.Error("two qualities share a name")
	}
	attrs := "BANDWIDTH=300000"
	h.attrs.Store(&attrs)
	if other := h.names(t, c, "1"); other[0] == first[0] {
		t.Error("two variants share a name")
	}
}

// Playing on never waits for TIDAL's API: an entry it hasn't confirmed for a
// while is used as it is, and confirmed in the background.
func TestStaleHLSEntryIsConfirmedInTheBackground(t *testing.T) {
	h := newPlaylistHost(t, "0.mp4")
	c := h.client()
	name := h.names(t, c, "1")[0]
	entry, err := c.HLSEntry(context.Background(), "1", name)
	if err != nil || !entry.Fresh || !strings.HasSuffix(entry.url, "?t=1") {
		t.Fatalf("entry %+v, err %v", entry, err)
	}

	age(c, hlsNameTTL)
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	h.hold.Store(&hold)
	start := time.Now()
	for range 3 {
		if entry, err = c.HLSEntry(context.Background(), "1", name); err != nil || entry.Fresh || !strings.HasSuffix(entry.url, "?t=1") {
			t.Fatalf("with TIDAL's API hanging: entry %+v, err %v", entry, err)
		}
	}
	if waited := time.Since(start); waited > streamResolveTimeout/2 {
		t.Fatalf("waited %s for TIDAL's API", waited)
	}
	release()

	for deadline := time.Now().Add(5 * time.Second); !entry.Fresh; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never confirmed")
		}
		age(c, hlsLookupInterval)
		if entry, err = c.HLSEntry(context.Background(), "1", name); err != nil {
			t.Fatal(err)
		}
	}
	if strings.HasSuffix(entry.url, "?t=1") {
		t.Error("the entry still has its old address")
	}
}

func TestRefusedTrackHasNoFreshHLSEntries(t *testing.T) {
	h := newPlaylistHost(t, "0.mp4")
	c := h.client()
	name := h.names(t, c, "1")[0]
	h.refuse.Store(true)
	if _, err := c.NamedHLSResponse(context.Background(), "1", nil, HLSLinks{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v", err)
	}
	if entry, _ := c.HLSEntry(context.Background(), "1", name); entry.Fresh {
		t.Error("an entry of a refused track counts as confirmed")
	}
	// After a restart there's no old address either.
	if entry, err := h.client().HLSEntry(context.Background(), "1", name); !errors.Is(err, ErrRefused) {
		t.Errorf("entry %+v, err %v", entry, err)
	}
}

// The media host refusing a playlist while the server looks for a name counts
// as much as when it's a player that asks.
func TestRefusedVariantLeavesNoFreshHLSEntries(t *testing.T) {
	h := newPlaylistHost(t, "0.mp4")
	c := h.client()
	name := h.names(t, c, "1")[0]
	h.refuseIn.Store(true)
	if _, err := c.HLSEntry(context.Background(), "1", "made-up"); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v", err)
	}
	if entry, known := c.names.entry("1", name); !known || entry.Fresh {
		t.Errorf("an entry of a refused playlist counts as confirmed (known: %v)", known)
	}
}

// A playlist's old address may still work after TIDAL refused the track. What
// it lists isn't confirmed by that.
func TestOldPlaylistConfirmsNothing(t *testing.T) {
	h := newPlaylistHost(t, "0.mp4")
	c := h.client()
	name := h.names(t, c, "1")[0]
	segment, _ := c.names.entry("1", name)
	c.ForgetPlaylists("1")
	variant, known := c.names.entry("1", segment.parent)
	if !known || variant.Fresh {
		t.Fatalf("variant %+v, known: %v", variant, known)
	}
	links := HLSLinks{Named: func(name string) string { return name }}
	reload := func() {
		t.Helper()
		resp, err := c.HLSEntryResponse(context.Background(), variant, nil, links)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	reload()
	if entry, known := c.names.entry("1", name); !known || entry.Fresh {
		t.Errorf("entry %+v, known: %v; want an unconfirmed one", entry, known)
	}

	// Nor does it replace what TIDAL gave out since.
	age(c, time.Hour)
	h.names(t, c, "1")
	reload()
	if entry, _ := c.names.entry("1", name); !entry.Fresh || strings.HasSuffix(entry.url, "?t=1") {
		t.Errorf("entry %+v, want the new address", entry)
	}
}

func TestMadeUpHLSNamesAreLookedUpOnce(t *testing.T) {
	for _, form := range []string{"names", "addresses"} {
		h := newPlaylistHost(t, "0.mp4")
		if form == "addresses" {
			attrs := "BANDWIDTH=1\n#EXT-X-MEDIA:TYPE=AUDIO"
			h.attrs.Store(&attrs)
		}
		c := h.client()
		for i := range 50 {
			if _, err := c.HLSEntry(context.Background(), "1", fmt.Sprint("made-up", i)); !errors.Is(err, ErrUnknownHLSEntry) {
				t.Fatalf("err = %v", err)
			}
		}
		if resolved, masters, variants := h.resolved.Load(), h.masters.Load(), h.variants.Load(); resolved != 1 || masters != 1 || variants > 1 {
			t.Errorf("50 made-up names in a playlist of %s had TIDAL asked for %d streams and %d+%d playlists", form, resolved, masters, variants)
		}
	}
}

func TestLongHLSAddressesAreNotKept(t *testing.T) {
	h := newPlaylistHost(t)
	for i := range maxNamedEntries {
		h.entries = append(h.entries, fmt.Sprintf("%d-%02300d.mp4", i, 0))
	}
	c := h.client()
	var named, raw int
	links := HLSLinks{
		Named: func(name string) string { named++; return name },
		Raw:   func(string) string { raw++; return "" },
	}
	variant := HLSEntry{Track: "1", url: "https://fake.audio.tidal.com/1/main.m3u8?t=1"}
	resp, err := c.HLSEntryResponse(context.Background(), variant, nil, links)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if named != 0 || raw != maxNamedEntries || c.names.bytes != 0 {
		t.Errorf("%d names, %d addresses, %d bytes kept", named, raw, c.names.bytes)
	}
}

func TestMemoryForHLSNamesIsBounded(t *testing.T) {
	h := newPlaylistHost(t)
	long := func(prefix int) {
		h.entries = nil
		for i := range maxNamedEntries {
			h.entries = append(h.entries, fmt.Sprintf("%d-%0200d.mp4", prefix, i))
		}
	}
	c := h.client()
	for i := range 10 {
		long(i) // a track whose playlist is never the same
		h.names(t, c, "playing")
	}
	playing := h.names(t, c, "playing")[0]
	for i := range 40 {
		// Somebody who goes through tracks doesn't make the server forget the
		// one that somebody else is playing.
		if entry, known := c.names.entry("playing", playing); !known || !entry.Fresh {
			t.Fatalf("forgot the track that is playing after %d others", i)
		}
		h.names(t, c, fmt.Sprint(i))
		total := 0
		for _, track := range c.names.tracks {
			size := namedTrackBytes
			for _, entry := range track.entries {
				size += entry.bytes()
			}
			if size != track.bytes || size > maxHLSNameTrackBytes {
				t.Fatalf("a track takes %d bytes, counted as %d, allowed %d", size, track.bytes, maxHLSNameTrackBytes)
			}
			total += size
		}
		if total != c.names.bytes || total > maxHLSNameBytes {
			t.Fatalf("names take %d bytes, counted as %d, allowed %d", total, c.names.bytes, maxHLSNameBytes)
		}
	}
	if len(c.names.tracks) < 10 {
		t.Errorf("only %d tracks have names", len(c.names.tracks))
	}
}
