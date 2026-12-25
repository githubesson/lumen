package ingest

import (
	"context"
	"crypto/sha256"
	"io"
	"sync"

	"github.com/githubesson/lumen/internal/storage"
)

// maxCachedCovers bounds coverCache. Files of one album arrive together, so
// the last few hundred pictures cover a scan; an entry is a hash and a key.
const maxCachedCovers = 256

type pictureHash = [sha256.Size]byte

// coverCache remembers which stored cover each source picture became. An
// album's tracks usually embed the same picture, and decoding, scaling and
// encoding it again for every one of them took most of a scan.
type coverCache struct {
	mu     sync.Mutex
	stored map[pictureHash]string // storage keys
	order  []pictureHash          // stored's keys, oldest first
	busy   map[pictureHash]chan struct{}
}

// claim waits until no other caller works on the picture, so files ingested
// at the same time store their shared cover once. release must be called. A
// failure is never shared: the next caller tries for itself.
func (c *coverCache) claim(ctx context.Context, source pictureHash) (release func(), err error) {
	for {
		c.mu.Lock()
		done, taken := c.busy[source]
		if !taken {
			done = make(chan struct{})
			if c.busy == nil {
				c.busy = map[pictureHash]chan struct{}{}
			}
			c.busy[source] = done
			c.mu.Unlock()
			return func() {
				c.mu.Lock()
				delete(c.busy, source)
				c.mu.Unlock()
				close(done)
			}, nil
		}
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *coverCache) get(source pictureHash) (key string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key, ok = c.stored[source]
	return key, ok
}

func (c *coverCache) add(source pictureHash, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stored == nil {
		c.stored = map[pictureHash]string{}
	}
	if _, ok := c.stored[source]; !ok {
		if len(c.order) == maxCachedCovers {
			delete(c.stored, c.order[0])
			c.order = append(c.order[:0], c.order[1:]...)
		}
		c.order = append(c.order, source)
	}
	c.stored[source] = key
}

// refreshCover renews a stored cover's mtime in place of the rewrite that
// would otherwise keep it from the orphan sweep (see StoreCoverImage). It
// reports false when the object is gone or damaged, and has to be stored
// again.
func (s *Service) refreshCover(ctx context.Context, key string) bool {
	toucher, ok := s.Storage.(storage.Toucher)
	if !ok || ctx.Err() != nil {
		return false
	}
	s.coverMu.RLock()
	defer s.coverMu.RUnlock()
	if err := toucher.Touch(ctx, key); err != nil {
		return false
	}
	stored, _, err := s.Storage.Get(ctx, key)
	if err != nil {
		return false
	}
	defer stored.Close()
	sum := sha256.New()
	_, err = io.Copy(sum, storage.ContextReader(ctx, stored))
	return err == nil && key == coverKey(sum.Sum(nil))
}
