package tidal

import (
	"context"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/githubesson/lumen/internal/safego"
)

const (
	recentTrackTTL  = 10 * time.Minute
	maxRecentTracks = 4096
	// trackLookups is how many tracks Tracks looks up at once. TIDAL limits
	// request rates without saying how; four at a time is what opening an
	// artist page already sends it.
	trackLookups = 4
)

type recentTrack struct {
	track Track
	at    time.Time
}

// remember keeps tracks TIDAL just listed, as it sent them, so that adding
// one needs no lookup. A track the listing left something out of is skipped,
// for a lookup to fill in.
func (c *Client) remember(tracks []Track) {
	now := time.Now()
	c.recentMu.Lock()
	defer c.recentMu.Unlock()
	if len(c.recent)+len(tracks) > maxRecentTracks {
		maps.DeleteFunc(c.recent, func(_ string, r recentTrack) bool { return now.Sub(r.at) >= recentTrackTTL })
	}
	for _, t := range tracks {
		if !validID(t.ID) || t.Title == "" || t.ISRC == "" || t.AlbumID == "" || t.AlbumTitle == "" || t.CoverID == "" || len(t.Artists) == 0 {
			continue
		}
		if _, known := c.recent[t.ID]; !known && len(c.recent) >= maxRecentTracks {
			// Any will do, as in storeCachedStreamLocked.
			for id := range c.recent {
				delete(c.recent, id)
				break
			}
		}
		c.recent[t.ID] = recentTrack{t, now}
	}
}

func (c *Client) recentTrack(id string) (Track, bool) {
	c.recentMu.Lock()
	defer c.recentMu.Unlock()
	r, ok := c.recent[strings.TrimSpace(id)]
	if !ok || time.Since(r.at) >= recentTrackTTL {
		return Track{}, false
	}
	return r.track, true
}

// Tracks returns the tracks with these ids in order, up to the first whose
// lookup failed, and that failure. It only looks up those TIDAL hasn't listed
// lately.
func (c *Client) Tracks(ctx context.Context, ids []string) ([]Track, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tracks := make([]Track, len(ids))
	errs := make([]error, len(ids))
	slots := make(chan struct{}, trackLookups)
	var wg sync.WaitGroup
	alone := true
	for i, id := range ids {
		var ok bool
		if tracks[i], ok = c.recentTrack(id); ok {
			continue
		}
		slots <- struct{}{}
		if errs[i] = ctx.Err(); errs[i] != nil {
			break
		}
		// Every lookup's context descends from the one before it. A failure
		// so stops the lookups after it, but none before it: one of those
		// may fail too, and the first failure in order is the one to report.
		lookup, stop := context.WithCancel(ctx)
		defer stop()
		ctx = lookup
		wg.Go(func() {
			defer func() { <-slots }()
			tracks[i], errs[i] = safego.Call("tidal track lookup", func() (Track, error) {
				return c.Track(lookup, id)
			})
			if errs[i] != nil {
				stop()
			}
		})
		if alone {
			// When TIDAL is down or limiting us, find out with one request.
			wg.Wait()
			alone = false
		}
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return tracks[:i], err
		}
	}
	return tracks, nil
}
