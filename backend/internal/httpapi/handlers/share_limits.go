package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"github.com/githubesson/lumen/internal/safego"
)

const (
	// maxConcurrentTIDALAudio bounds TIDAL downloads made for preview/story
	// renders. Each can be up to maxPreviewSourceBytes in the (often
	// RAM-backed) temp dir, and the public signed endpoints reach this without
	// a session.
	maxConcurrentTIDALAudio = 2
	// publicBuildTimeout bounds a coalesced public build, which runs detached
	// from any one request so a disconnecting client can't fail it for others.
	publicBuildTimeout = 7 * time.Minute
	// publicBuildFailureTTL is how long a failed public build is remembered.
	// Without it every request for a broken track re-downloads it in full.
	publicBuildFailureTTL  = 5 * time.Minute
	maxPublicBuildFailures = 4096
)

var (
	tidalAudioSem    = semaphore.NewWeighted(maxConcurrentTIDALAudio)
	publicBuilds     singleflight.Group
	publicBuildFails = newFailureCache(publicBuildFailureTTL, maxPublicBuildFailures)

	errRecentBuildFailure = errors.New("preview build failed recently")
)

// audioResolveError marks a failure to materialize the source audio so the
// handler can answer with writeAudioResolveError.
type audioResolveError struct{ err error }

func (e audioResolveError) Error() string { return e.err.Error() }
func (e audioResolveError) Unwrap() error { return e.err }

// nestedBuildError marks the failure of a build inside another one, under a key
// of its own. It is remembered for that key only: once the inner build has
// worked, nothing keeps the outer one from trying again.
type nestedBuildError struct{ err error }

func (e nestedBuildError) Error() string { return e.err.Error() }
func (e nestedBuildError) Unwrap() error { return e.err }

// buildPublicMedia runs build at most once concurrently per key and, after a
// failure, short-circuits the key for publicBuildFailureTTL. The key must
// cover everything the output depends on (kind, track, start, duration).
func buildPublicMedia(r *http.Request, key string, build func(context.Context) (string, error)) (string, error) {
	return runPublicBuild(r.Context(), key, true, build)
}

// runPublicBuild is buildPublicMedia for a caller that has a context rather
// than a request. With useFailures false, a build it starts goes ahead after a
// recent failure and isn't remembered for its own.
func runPublicBuild(ctx context.Context, key string, useFailures bool, build func(context.Context) (string, error)) (string, error) {
	for {
		if useFailures && publicBuildFails.recent(key) {
			return "", errRecentBuildFailure
		}
		started := false
		ch := publicBuilds.DoChan(key, func() (any, error) {
			started = true
			// A caller that passed the check above may only reach DoChan after
			// another caller's build failed; don't start a fresh one then.
			if useFailures && publicBuildFails.recent(key) {
				return "", errRecentBuildFailure
			}
			// Detached so one client disconnecting can't fail the build for the
			// others waiting on it.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publicBuildTimeout)
			defer cancel()
			// DoChan re-raises a panic on a goroutine nothing can recover, which
			// would kill the process. A build that panics fails like any other,
			// so it is also remembered below.
			out, err := safego.Call("public media build", func() (string, error) {
				return build(ctx)
			})
			if err != nil {
				if useFailures && !errors.As(err, new(nestedBuildError)) {
					publicBuildFails.add(key)
				}
				return "", err
			}
			return out, nil
		})
		select {
		case res := <-ch:
			if res.Err == nil {
				return res.Val.(string), nil
			}
			if useFailures && !started && !publicBuildFails.recent(key) && !errors.As(res.Err, new(nestedBuildError)) {
				// This joined a build nobody was waiting for yet (useFailures
				// false), so its failure doesn't count. Start one that does.
				continue
			}
			return "", res.Err
		case <-ctx.Done():
			// Stop waiting; the shared build keeps running for other callers.
			return "", ctx.Err()
		}
	}
}

func publicBuildKey(kind, trackID string, startSec, durationSec int) string {
	return kind + "|" + trackID + "|" + strconv.Itoa(startSec) + "|" + strconv.Itoa(durationSec)
}

// writePublicBuildError maps a buildPublicMedia failure to a response.
func writePublicBuildError(w http.ResponseWriter, err error, failMsg string) {
	var audioErr audioResolveError
	switch {
	case errors.Is(err, errRecentBuildFailure):
		w.Header().Set("Retry-After", strconv.Itoa(int(publicBuildFailureTTL/time.Second)))
		http.Error(w, "preview temporarily unavailable", http.StatusServiceUnavailable)
	case errors.As(err, &audioErr):
		writeAudioResolveError(w, audioErr.err)
	default:
		http.Error(w, failMsg, http.StatusInternalServerError)
	}
}

// failureCache remembers keys for a fixed TTL, bounded to max entries.
type failureCache struct {
	ttl time.Duration
	max int

	mu    sync.Mutex
	until map[string]time.Time
}

func newFailureCache(ttl time.Duration, max int) *failureCache {
	return &failureCache{ttl: ttl, max: max, until: map[string]time.Time{}}
}

func (c *failureCache) recent(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.until[key]
	if !ok {
		return false
	}
	if time.Now().After(t) {
		delete(c.until, key)
		return false
	}
	return true
}

func (c *failureCache) add(key string) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.until) >= c.max {
		for k, t := range c.until {
			if now.After(t) {
				delete(c.until, k)
			}
		}
		if len(c.until) >= c.max {
			slog.Warn("preview failure cache full; resetting", "entries", len(c.until))
			c.until = map[string]time.Time{}
		}
	}
	c.until[key] = now.Add(c.ttl)
}
