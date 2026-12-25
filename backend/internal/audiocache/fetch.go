package audiocache

import (
	"context"
	"io"
	"mime"
	"net/http"
	"sync"

	"github.com/githubesson/lumen/internal/safego"
)

// Audio is a whole segment, on disk or still arriving. Its size is known
// either way.
type Audio struct {
	io.ReadSeeker
	Type string
	ETag string

	close func()
}

func (a *Audio) Close() { a.close() }

// fetch is one download of a segment, shared by everybody who asks for it
// meanwhile. It's held in memory, so that a slow or broken disk can't get in
// the way of playing it.
type fetch struct {
	names  names
	cancel context.CancelFunc
	// started is closed once kind and data are set, or else resp or err.
	started chan struct{}
	kind    string
	data    []byte
	// resp is an answer that won't be kept, for the first listener to take.
	resp chan *http.Response

	mu   sync.Mutex
	n    int           // how much of data has arrived
	more chan struct{} // closed when n or err changes
	err  error

	// Guarded by Cache.mu.
	listeners int
	arrived   bool // nothing left to download
	over      bool // and stored, or not
	reserved  int64
}

// Fetch gets a segment that isn't on disk with get, together with anybody
// else who wants it, and keeps it if the limits allow. An answer that can't
// be kept comes back as it is, for the caller to relay. get may outlive ctx,
// but stops when nobody is listening anymore.
func (c *Cache) Fetch(ctx context.Context, k Key, get func(context.Context) (*http.Response, error)) (*Audio, *http.Response, error) {
	if c == nil {
		resp, err := get(ctx)
		return nil, resp, err
	}
	n := c.names(k)
	f, stored := c.join(ctx, n, get)
	if stored {
		// Somebody else's fetch finished just now.
		if a := c.open(n); a != nil {
			return a, nil, nil
		}
	}
	if f == nil {
		resp, err := get(ctx)
		return nil, resp, err
	}
	leave := sync.OnceFunc(func() { c.leave(f) })
	select {
	case <-f.started:
	case <-ctx.Done():
		leave()
		return nil, nil, ctx.Err()
	}
	if f.data != nil {
		return &Audio{
			ReadSeeker: io.NewSectionReader(&arriving{ctx: ctx, f: f}, 0, int64(len(f.data))),
			Type:       kinds[f.kind], ETag: etag(n, int64(len(f.data))), close: leave,
		}, nil, nil
	}
	select {
	case resp := <-f.resp:
		if resp != nil {
			stop := context.AfterFunc(ctx, leave)
			resp.Body = &leaveOnClose{resp.Body, func() { stop(); leave() }}
			return nil, resp, nil
		}
	default:
	}
	leave()
	if f.err != nil {
		return nil, nil, f.err
	}
	resp, err := get(ctx)
	return nil, resp, err
}

type leaveOnClose struct {
	io.ReadCloser
	leave func()
}

func (l *leaveOnClose) Close() error {
	defer l.leave()
	return l.ReadCloser.Close()
}

// join adds a listener to the segment's fetch, starting one if there's none.
// It returns nil when the segment wouldn't be kept, or is stored by now.
func (c *Cache) join(ctx context.Context, n names, get func(context.Context) (*http.Response, error)) (f *fetch, stored bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.fetches[n.segment]; f != nil {
		f.listeners++
		return f, false
	}
	if c.index == nil || c.now().Before(c.retryAt) ||
		c.today()[n.user] >= c.dailyLimit() || c.index.trackBytes(n.track) >= c.maxTrack {
		return nil, false
	}
	if e, _ := c.index.find(n, c.now()); e != nil {
		return nil, true
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f = &fetch{
		names: n, cancel: cancel, listeners: 1,
		started: make(chan struct{}), more: make(chan struct{}), resp: make(chan *http.Response, 1),
	}
	c.fetches[n.segment] = f
	go c.run(ctx, f, get)
	return f, false
}

func (c *Cache) leave(f *fetch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f.listeners--; f.listeners > 0 {
		return
	}
	if !f.arrived {
		f.cancel()
		c.drop(f)
	}
	c.release(f)
}

// drop keeps later listeners off a fetch. The caller holds c.mu.
func (c *Cache) drop(f *fetch) {
	if c.fetches[f.names.segment] == f {
		delete(c.fetches, f.names.segment)
	}
}

// release gives back the memory of a fetch that nobody uses anymore. The
// caller holds c.mu.
func (c *Cache) release(f *fetch) {
	if f.listeners > 0 || !f.over {
		return
	}
	select {
	case resp := <-f.resp:
		resp.Body.Close() // nobody took it
	default:
	}
	f.cancel()
	c.memory -= f.reserved
	if c.userMemory[f.names.user] -= f.reserved; c.userMemory[f.names.user] <= 0 {
		delete(c.userMemory, f.names.user)
	}
	f.reserved = 0
}

func (c *Cache) run(ctx context.Context, f *fetch, get func(context.Context) (*http.Response, error)) {
	_, err := safego.Call("tidal audio fetch", func() (struct{}, error) { return struct{}{}, c.download(ctx, f, get) })
	if err != nil {
		f.advance(0, err)
		select {
		case <-f.started:
		default:
			close(f.started)
		}
	}
	c.mu.Lock()
	f.arrived = true
	keep := err == nil && f.data != nil
	if !keep {
		c.drop(f)
	}
	c.mu.Unlock()
	if keep {
		// Listeners can still join, so the segment is on disk before the next
		// one would have to fetch it again.
		safego.Run("tidal audio cache write", func() {
			c.store(f.names, segment{size: int64(len(f.data)), kind: f.kind}, f.data)
		})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	f.over = true
	c.drop(f)
	c.release(f)
}

func (c *Cache) download(ctx context.Context, f *fetch, get func(context.Context) (*http.Response, error)) error {
	resp, err := get(ctx)
	if err != nil {
		return err
	}
	kind := c.reserve(f, resp)
	if kind == "" {
		f.resp <- resp
		close(f.started)
		return nil
	}
	defer resp.Body.Close()
	f.kind, f.data = kind, make([]byte, resp.ContentLength)
	close(f.started)
	for n := 0; n < len(f.data); {
		m, err := resp.Body.Read(f.data[n:min(n+64<<10, len(f.data))])
		n += m
		f.advance(m, nil)
		if err == io.EOF && n < len(f.data) {
			err = io.ErrUnexpectedEOF
		}
		if err != nil && err != io.EOF {
			return err
		}
	}
	return nil
}

// reserve returns the kind of an answer that can be kept, with the memory for
// it set aside: a complete one of audio, of a known and reasonable size.
func (c *Cache) reserve(f *fetch, resp *http.Response) string {
	size := resp.ContentLength
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || resp.StatusCode != http.StatusOK || size <= 0 || size > maxSegment {
		return ""
	}
	for kind, t := range kinds {
		if t != mediaType {
			continue
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.memory+size > c.maxMemory || c.userMemory[f.names.user]+size > c.maxMemory/userShare {
			return ""
		}
		c.memory += size
		c.userMemory[f.names.user] += size
		f.reserved = size
		return kind
	}
	return ""
}

func (f *fetch) advance(n int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n += n
	f.err = err
	close(f.more)
	f.more = make(chan struct{})
}

// arriving reads a fetch's data, waiting for what isn't there yet.
type arriving struct {
	ctx context.Context
	f   *fetch
}

func (r *arriving) ReadAt(p []byte, off int64) (int, error) {
	for {
		r.f.mu.Lock()
		n, more, err := int64(r.f.n), r.f.more, r.f.err
		r.f.mu.Unlock()
		if off < n {
			read := copy(p, r.f.data[off:n])
			return read, nil
		}
		if err != nil {
			return 0, err
		}
		select {
		case <-more:
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
	}
}
