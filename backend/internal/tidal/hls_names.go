package tidal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/githubesson/lumen/internal/safego"
	"golang.org/x/sync/singleflight"
)

// A playlist can point at its entries by name instead of by address: the
// server looks the address up in what it got from TIDAL itself. A name stands
// for the same audio every time a track is played, unlike an address, which
// TIDAL signs anew. That's what makes an entry recognizable to a cache, and
// it leaves a client no say in what is fetched under it.

// ErrUnknownHLSEntry reports a name that isn't in any of a track's playlists.
var ErrUnknownHLSEntry = errors.New("tidal playlist has no such entry")

const (
	// hlsNameTTL is how long the server goes by a playlist before it asks
	// TIDAL again, as long as for a stream URL.
	hlsNameTTL = streamCacheTTL
	// maxNamedEntries is about an hour of audio. Longer playlists, and ones
	// whose entries can't be told apart by path, keep addresses.
	maxNamedEntries = 1000
	// maxHLSNameBytes is some 400 tracks of 60 segments. A track whose names
	// had to go costs its next request another look at its playlists.
	maxHLSNameBytes      = 16 << 20
	maxHLSNameTrackBytes = 2 << 20
	// hlsLookupInterval is how often one track's playlists are gone through to
	// find an entry again.
	hlsLookupInterval = 10 * time.Second
	// maxHLSVariants is how many variant playlists that includes.
	maxHLSVariants = 4
)

// HLSLinks builds the URLs a rewritten playlist points at.
type HLSLinks struct {
	Named func(name string) string
	// Raw is for a playlist whose entries can't have names.
	Raw func(rawURL string) string
}

// HLSEntry is what a name in one of a track's playlists stands for.
type HLSEntry struct {
	Track, Name string
	// Fresh means that the server got the entry from TIDAL within the last
	// minutes. Without it, it's an old address, for TIDAL's media host to
	// judge.
	Fresh bool

	url string
	// variant tells a playlist's quality: what the master playlist says about
	// it. parent is the name of the playlist that this entry is in.
	variant, parent string
	at              time.Time
}

type hlsNames struct {
	mu     sync.Mutex
	bytes  int
	tracks map[string]*namedTrack
}

type namedTrack struct {
	entries   map[string]HLSEntry
	bytes     int
	used      time.Time
	refreshed time.Time
	// searched is when all playlists were last gone through, so a made-up
	// name can't have that done over and over.
	searched time.Time
}

// NamedHLSResponse is HLSResponse with entries that go by name.
func (c *Client) NamedHLSResponse(ctx context.Context, id string, incoming *http.Request, links HLSLinks) (*http.Response, error) {
	resp, err := c.trackPlaylist(ctx, id, func(streamURL string) (*http.Response, error) {
		return c.HLSEntryResponse(ctx, HLSEntry{Track: id, url: streamURL, variant: c.streamedQuality(id)}, incoming, links)
	})
	if errors.Is(err, ErrRefused) {
		c.names.distrust(id)
	}
	return resp, err
}

// HLSEntry finds an entry of one of a track's playlists by its name. When the
// server has forgotten it, or was restarted, it goes through the playlists
// again. One it only hasn't had confirmed lately comes back as it is, so that
// playing on never waits for TIDAL's API.
func (c *Client) HLSEntry(ctx context.Context, id, name string) (HLSEntry, error) {
	entry, known := c.names.entry(id, name)
	switch {
	case entry.Fresh:
		return entry, nil
	case known:
		if c.names.refresh(id) {
			c.lookUpHLSNames(id, entry.parent)
		}
		return entry, nil
	case c.names.justSearched(id):
		return HLSEntry{}, ErrUnknownHLSEntry
	}
	select {
	case <-ctx.Done():
		return HLSEntry{}, ctx.Err()
	case res := <-c.lookUpHLSNames(id, ""):
		if entry, known = c.names.entry(id, name); known {
			return entry, nil
		}
		if res.Err != nil {
			return HLSEntry{}, res.Err
		}
		return HLSEntry{}, ErrUnknownHLSEntry
	}
}

// lookUpHLSNames goes through a track's playlists, and of its variants only
// through the one named variant if that's given.
func (c *Client) lookUpHLSNames(id, variant string) <-chan singleflight.Result {
	links := HLSLinks{
		Named: func(string) string { return "" },
		Raw:   func(string) string { return "" },
	}
	return c.streamGroup.DoChan("names:"+id+":"+variant, func() (any, error) {
		return safego.Call("tidal playlist lookup", func() (any, error) {
			ctx, cancel := context.WithTimeout(c.ctx, streamResolveTimeout)
			defer cancel()
			resp, err := c.NamedHLSResponse(ctx, id, nil, links)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			for _, entry := range c.names.variants(id) {
				if variant != "" && entry.Name != variant {
					continue
				}
				resp, err := c.HLSEntryResponse(ctx, entry, nil, links)
				if err != nil {
					return nil, err
				}
				resp.Body.Close()
				if resp.StatusCode == http.StatusForbidden {
					c.ForgetPlaylists(id)
					return nil, mediaRefusal(entry.url, resp.Status)
				}
			}
			if variant == "" {
				c.names.searched(id)
			}
			return nil, nil
		})
	})
}

// HLSEntryResponse fetches an entry. If that's a playlist, its entries go by
// name too.
func (c *Client) HLSEntryResponse(ctx context.Context, from HLSEntry, incoming *http.Request, links HLSLinks) (*http.Response, error) {
	return c.hlsResponse(ctx, from.url, incoming, func(playlist, baseURL string) string {
		from.url = baseURL
		entries, ok := c.nameHLSEntries(playlist, from)
		if !ok {
			return rewriteHLSPlaylist(playlist, from.url, links.Raw)
		}
		at := time.Now()
		if from.Name != "" && time.Since(from.at) >= hlsNameTTL {
			// TIDAL may have refused the track since it gave out this address,
			// so what comes from it is as old as that.
			at = from.at
		}
		c.names.add(from.Track, entries, at)
		return rewriteHLSPlaylist(playlist, from.url, func(rawURL string) string {
			return links.Named(c.hlsName(from, rawURL))
		})
	})
}

// hlsName is what a playlist's entry goes by. It's made of the track, the
// quality and the address without its host and signature.
func (c *Client) hlsName(playlist HLSEntry, rawURL string) string {
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		path = u.EscapedPath()
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{c.cacheKey(playlist.Track), playlist.variant, path}, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// nameHLSEntries lists a playlist's entries by name. ok is false when they
// can't be named: they take too much memory, some differ only in what the name
// leaves out, or the playlist has a form that TIDAL's don't. An encrypted one
// is of no use to a cache, as its key can change while its addresses don't.
func (c *Client) nameHLSEntries(playlist string, from HLSEntry) (entries map[string]HLSEntry, ok bool) {
	parsed, err := parseHLSPlaylist(playlist)
	if err != nil || containsAny(playlist, "BYTERANGE", "#EXT-X-MEDIA:", "#EXT-X-KEY:") {
		return nil, false
	}
	base, _ := url.Parse(from.url)
	variants := map[string]string{}
	for _, v := range parsed.variants {
		variants[resolveHLSURI(base, v.uri)] = v.attrs
	}
	entries, ok = map[string]HLSEntry{}, true
	size := namedTrackBytes
	rewriteHLSPlaylist(playlist, from.url, func(rawURL string) string {
		name := c.hlsName(from, rawURL)
		if other, taken := entries[name]; (taken && other.url != rawURL) || len(entries) >= maxNamedEntries {
			ok = false
		}
		if !ok {
			return ""
		}
		entry := HLSEntry{Track: from.Track, Name: name, url: rawURL, variant: variants[rawURL], parent: from.Name}
		entries[name] = entry
		size += entry.bytes()
		ok = size <= maxHLSNameTrackBytes
		return ""
	})
	return entries, ok
}

func containsAny(s string, subs ...string) bool {
	return slices.ContainsFunc(subs, func(sub string) bool { return strings.Contains(s, sub) })
}

func (n *hlsNames) entry(id, name string) (HLSEntry, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	t := n.tracks[id]
	if t == nil {
		return HLSEntry{}, false
	}
	t.used = time.Now()
	entry, ok := t.entries[name]
	entry.Fresh = ok && time.Since(entry.at) < hlsNameTTL
	return entry, ok
}

// variants lists the variant playlists that TIDAL has listed for a track
// lately.
func (n *hlsNames) variants(id string) (out []HLSEntry) {
	n.mu.Lock()
	defer n.mu.Unlock()
	t := n.tracks[id]
	if t == nil {
		return nil
	}
	for _, entry := range t.entries {
		if entry.variant != "" && time.Since(entry.at) < hlsNameTTL && len(out) < maxHLSVariants {
			out = append(out, entry)
		}
	}
	return out
}

// add keeps what TIDAL gave out at some time, unless there's something newer.
func (n *hlsNames) add(id string, entries map[string]HLSEntry, at time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	size := 0
	for _, entry := range entries {
		size += entry.bytes()
	}
	t := n.track(id)
	if t.bytes+size > maxHLSNameTrackBytes {
		n.remove(id)
		t = n.track(id)
	}
	for name, entry := range entries {
		entry.at = at
		added := entry.bytes()
		if old, ok := t.entries[name]; ok {
			if old.at.After(at) {
				continue
			}
			added -= old.bytes()
		}
		t.entries[name] = entry
		t.bytes += added
		n.bytes += added
	}
	n.trim(id)
}

// track returns what is known of a track, adding it if that's nothing. The
// caller holds n.mu, and calls trim after adding anything.
func (n *hlsNames) track(id string) *namedTrack {
	t := n.tracks[id]
	if t == nil {
		if n.tracks == nil {
			n.tracks = map[string]*namedTrack{}
		}
		t = &namedTrack{entries: map[string]HLSEntry{}, bytes: namedTrackBytes}
		n.tracks[id] = t
		n.bytes += t.bytes
	}
	t.used = time.Now()
	return t
}

// trim forgets the least recently used tracks beyond the limit, but not id.
func (n *hlsNames) trim(id string) {
	for n.bytes > maxHLSNameBytes && len(n.tracks) > 1 {
		oldest := ""
		for other, o := range n.tracks {
			if other != id && (oldest == "" || o.used.Before(n.tracks[oldest].used)) {
				oldest = other
			}
		}
		n.remove(oldest)
	}
}

// namedTrackBytes is about what a track takes in memory without its entries.
const namedTrackBytes = 500

// bytes is about what an entry takes in memory, with its place in the map.
func (e HLSEntry) bytes() int { return len(e.url) + len(e.variant) + 300 }

func (n *hlsNames) remove(id string) {
	if t := n.tracks[id]; t != nil {
		n.bytes -= t.bytes
		delete(n.tracks, id)
	}
}

// refresh reports whether to ask TIDAL for a track's playlists again, which it
// doesn't until some time after the last time.
func (n *hlsNames) refresh(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	t := n.tracks[id]
	if t == nil || time.Since(t.refreshed) < hlsLookupInterval {
		return false
	}
	t.refreshed = time.Now()
	return true
}

func (n *hlsNames) justSearched(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	t := n.tracks[id]
	return t != nil && time.Since(t.searched) < hlsLookupInterval
}

func (n *hlsNames) searched(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.track(id).searched = time.Now()
	n.trim(id)
}

// ForgetPlaylists is ForgetStreamURL for when TIDAL refused an address that
// the server had from one of the track's current playlists: the others don't
// count as confirmed any longer either.
func (c *Client) ForgetPlaylists(id string) {
	c.names.distrust(id)
	c.ForgetStreamURL(id)
}

// distrust has the next request for any of a track's entries ask TIDAL again.
func (n *hlsNames) distrust(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	t := n.tracks[id]
	if t == nil {
		return
	}
	for name, entry := range t.entries {
		entry.at = time.Time{}
		t.entries[name] = entry
	}
}
