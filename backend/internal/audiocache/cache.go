// Package audiocache keeps segments of recently played TIDAL audio on disk,
// so playing them again doesn't fetch them again. Nothing depends on what it
// holds: a segment it doesn't have, or won't keep, is fetched as if there
// were no cache.
//
// Files live at <dir>/<user>/<track>/<segment>-<size>-<kind>. The names are
// keyed hashes, so they don't say who played what. A track folder's
// modification time is when the track was last played and a file's is when it
// was fetched, which is all that's needed to carry on after a restart.
package audiocache

import (
	"cmp"
	"container/heap"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/githubesson/lumen/internal/pathsafe"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/storage"
)

const (
	// maxIdle and maxAge are how long a track stays without being played, and
	// in any case.
	maxIdle = 7 * 24 * time.Hour
	maxAge  = 30 * 24 * time.Hour

	// One user's plays can take a quarter of the cache: of its size, its
	// files and the memory for fetching. They can fill that quarter twice a
	// day.
	userShare   = 4
	dailyWrites = 2

	maxFiles = 50_000
	// A 4 s segment is about 0.5 MB in CD quality and 3 MB in 24-bit/192 kHz.
	maxSegment = 8 << 20
	maxTrack   = 256 << 20
	// maxMemory is for segments that are being fetched. A user's share of it
	// fits the largest one.
	maxMemory = userShare * maxSegment

	sweepInterval = 10 * time.Minute
	// writeRetry is how long to leave the disk alone after it was full or
	// failed.
	writeRetry = time.Minute
	// playedPrecision limits how often playing a track writes that down.
	playedPrecision = time.Hour

	tmpPrefix = "tmp-"
	blockSize = 4 << 10
)

// kinds are the media types that are kept, by the letter their files carry.
// TIDAL's audio segments are MP4 or MPEG-TS files, which can also go by the
// video type of those.
var kinds = map[string]string{
	"a": "audio/mp4", "b": "video/mp4", "c": "audio/aac",
	"d": "audio/flac", "e": "audio/mpeg", "f": "video/mp2t",
}

type Config struct {
	// Dir belongs to the cache alone.
	Dir string
	// MaxBytes caps the files on disk. With 0 there is no cache.
	MaxBytes int64
	// MusicRoots can't be in Dir, nor Dir in one of them: these are copies,
	// not a part of the library.
	MusicRoots []string
	// MinFreeBytes is how much space the volume must have left.
	MinFreeBytes int64
	// Secret keys the file names. With a different one, what is on disk is no
	// longer found and ages out.
	Secret []byte
	Logger *slog.Logger
}

// Cache is safe for concurrent use. A nil *Cache keeps nothing.
type Cache struct {
	dir                                    string
	secret                                 []byte
	log                                    *slog.Logger
	maxBytes, minFree, maxTrack, maxMemory int64
	maxFiles                               int
	now                                    func() time.Time
	free                                   func(string) (uint64, bool)

	// writing is held while files are added or removed. That's one change at
	// a time, so the disk never holds more than the index was checked for.
	// Playing never waits for it.
	writing sync.Mutex

	mu sync.Mutex
	// index is nil until the disk has been read. It lists a file for as long
	// as that may be on disk, so what can't be deleted keeps counting.
	index    *index
	evicting evictionHeap // only while a sweep is making space
	retryAt  time.Time    // no writes before this
	day      int64
	written  map[string]int64 // by user, on day

	fetches    map[string]*fetch // by segment
	memory     int64
	userMemory map[string]int64
}

// New returns nil, for no cache, when it is turned off or can't be where it's
// told to. What a cache that has been turned off had kept is deleted.
func New(cfg Config) *Cache {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	for _, root := range cfg.MusicRoots {
		music, dir := []string{root, followLinks(root)}, []string{cfg.Dir, followLinks(cfg.Dir)}
		if withinAny(music, dir) || withinAny(dir, music) {
			log.Warn("tidal audio cache is off: its folder and a music folder are in one another", "dir", cfg.Dir, "music", root)
			return nil
		}
	}
	c := &Cache{
		dir: cfg.Dir, secret: cfg.Secret, log: log,
		maxBytes: cfg.MaxBytes, minFree: cfg.MinFreeBytes,
		maxTrack: maxTrack, maxMemory: maxMemory, maxFiles: maxFiles,
		now: time.Now, free: storage.FreeBytes,
		written: map[string]int64{},
		fetches: map[string]*fetch{}, userMemory: map[string]int64{},
	}
	if c.maxBytes > 0 {
		return c
	}
	c.load() // with nothing allowed, it all goes
	if err := os.Remove(c.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("tidal audio cache is off, but its folder could not be deleted", "dir", c.dir, "err", err)
	}
	return nil
}

func withinAny(roots, paths []string) bool {
	return slices.ContainsFunc(paths, func(path string) bool { return pathsafe.WithinAnyRoot(roots, path) })
}

// followLinks returns where path really is. What doesn't exist yet will be
// where its parent is.
func followLinks(path string) string {
	path, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if real, err := filepath.EvalSymlinks(path); err == nil || filepath.Dir(path) == path {
		return cmp.Or(real, path)
	}
	return filepath.Join(followLinks(filepath.Dir(path)), filepath.Base(path))
}

// Run reads what is on disk and then keeps it within its age and space limits
// until ctx ends. Nothing is kept or found before that.
func (c *Cache) Run(ctx context.Context) {
	c.writing.Lock()
	x := c.load()
	files, bytes := x.files, x.bytes
	c.writing.Unlock()
	c.log.Info("tidal audio cache ready", "dir", c.dir, "files", files, "mb", bytes>>20, "max_mb", c.maxBytes>>20)
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		safego.Run("tidal audio cache sweep", c.sweep)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Key names a segment of a track, and the user playing it.
type Key struct{ User, Track, Segment string }

// names is a Key as it goes on disk.
type names struct{ user, track, segment string }

func (c *Cache) names(k Key) names {
	name := func(parts ...string) string {
		mac := hmac.New(sha256.New, c.secret)
		mac.Write([]byte(strings.Join(parts, "\x00")))
		return hex.EncodeToString(mac.Sum(nil)[:16])
	}
	return names{
		user:    name("audiocache user", k.User),
		track:   name("audiocache track", k.Track),
		segment: name("audiocache segment", k.Track, k.Segment),
	}
}

func (c *Cache) path(e *entry) string { return filepath.Join(c.dir, e.user, e.track) }

// onDisk is the space a file of size takes, and no less than its share of the
// folders.
func onDisk(size int64) int64 { return (size+blockSize-1)/blockSize*blockSize + blockSize }

// etag stands for a segment's content: its name is that of one part of one
// encoding of a track.
func etag(n names, size int64) string {
	return `"` + n.segment + "-" + strconv.FormatInt(size, 16) + `"`
}

// Get opens a segment that is on disk, or returns nil.
func (c *Cache) Get(k Key) *Audio {
	if c == nil {
		return nil
	}
	return c.open(c.names(k))
}

func (c *Cache) open(n names) *Audio {
	c.mu.Lock()
	if c.index == nil {
		c.mu.Unlock()
		return nil
	}
	now := c.now()
	e, s := c.index.find(n, now)
	if e == nil {
		c.mu.Unlock()
		return nil
	}
	e.played = now
	if len(c.evicting) > 0 && e.heapIndex >= 0 {
		heap.Fix(&c.evicting, e.heapIndex)
	}
	save := now.Sub(e.saved) >= playedPrecision
	if save {
		e.saved = now
	}
	c.mu.Unlock()

	f, err := os.Open(filepath.Join(c.path(e), s.fileName(n.segment)))
	if err == nil {
		var info fs.FileInfo
		if info, err = f.Stat(); err == nil && info.Size() == s.size {
			if save {
				_ = os.Chtimes(c.path(e), now, now)
			}
			return &Audio{
				ReadSeeker: &onDiskAudio{ReadSeeker: f, failed: func() { c.discard(e) }},
				Type:       kinds[s.kind], ETag: etag(n, s.size), close: func() { f.Close() },
			}
		}
		f.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil // too many open files, say
	}
	// Somebody removed or changed the file.
	c.discard(e)
	return nil
}

// onDiskAudio is a segment's file. One that can't be read must not come from
// there the next time too.
type onDiskAudio struct {
	io.ReadSeeker
	failed func()
}

func (a *onDiskAudio) Read(p []byte) (int, error) {
	n, err := a.ReadSeeker.Read(p)
	if err != nil && err != io.EOF {
		a.failed()
	}
	return n, err
}

// discard removes a track with a file that isn't what it should be: the rest
// of it can't be trusted either. It isn't played from here anymore, even if
// its files can't be deleted.
func (c *Cache) discard(e *entry) {
	c.mu.Lock()
	e.broken = true
	c.mu.Unlock()
	cleanUp := func() {
		defer c.writing.Unlock()
		c.mu.Lock()
		there := c.index.has(e) // or it has gone, and may have been replaced
		c.mu.Unlock()
		if there {
			_ = c.remove(e)
		}
	}
	if c.writing.TryLock() {
		cleanUp()
	} else {
		// Playing doesn't wait for a write.
		safego.Go("tidal audio cache clean-up", func() {
			c.writing.Lock()
			cleanUp()
		})
	}
}

// store keeps a fetched segment if the limits allow it.
func (c *Cache) store(n names, s segment, data []byte) {
	c.writing.Lock()
	defer c.writing.Unlock()
	c.mu.Lock()
	failing, wait := !c.retryAt.IsZero(), c.now().Before(c.retryAt)
	c.mu.Unlock()
	if wait {
		return
	}
	err := c.write(n, s, data)
	c.mu.Lock()
	if err != nil {
		c.retryAt = c.now().Add(writeRetry)
	} else {
		c.retryAt = time.Time{}
	}
	c.mu.Unlock()
	if err != nil && !failing {
		c.log.Warn("tidal audio cache: not keeping what is played until this is solved", "err", err)
	}
}

func (c *Cache) write(n names, s segment, data []byte) error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	size := onDisk(s.size)
	if free, ok := c.free(c.dir); ok && c.minFree > 0 && int64(free) < c.minFree+size {
		return errors.New("the volume is low on free space")
	}
	if ok, err := c.makeRoom(n, size); !ok {
		return err
	}
	// Written aside and then moved, so a crash can't leave part of a segment
	// under a name that counts. If the disk loses the end of a file after
	// all, its size no longer matches its name.
	f, err := os.CreateTemp(c.dir, tmpPrefix)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	dir := filepath.Join(c.dir, n.user, n.track)
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, s.fileName(n.segment)))
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.index.add(n, s, now, now)
	c.today()[n.user] += size
	return nil
}

// makeRoom removes tracks until size more bytes fit, and reports whether they
// do. A user over their share loses their own least recently played tracks.
// Only the whole cache being full costs somebody else's, and a track is never
// removed to make room for more of itself.
func (c *Cache) makeRoom(n names, size int64) (bool, error) {
	for {
		out, ok := c.inTheWay(n, size)
		if out == nil {
			return ok, nil
		}
		if err := c.remove(out); err != nil {
			return false, err
		}
	}
}

// inTheWay returns the next entry that has to go for size more bytes. With
// none, ok tells whether they fit.
func (c *Cache) inTheWay(n names, size int64) (out *entry, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if e, _ := c.index.find(n, now); e != nil {
		return nil, false // fetched twice
	}
	own, u := c.index.entry(n), c.index.user(n.user)
	switch {
	case own != nil && own.expired(now):
		out, own = own, nil
	case c.today()[n.user]+size > c.dailyLimit(), c.index.trackBytes(n.track)+size > c.maxTrack:
		return nil, false
	case u.bytes+size > c.maxBytes/userShare, u.files >= c.maxFiles/userShare:
		out = u.oldest()
	case c.index.bytes+size > c.maxBytes, c.index.files >= c.maxFiles:
		out = c.index.oldest()
	default:
		return nil, true
	}
	if out == own {
		return nil, false
	}
	return out, false
}

func (c *Cache) dailyLimit() int64 { return c.maxBytes / userShare * dailyWrites }

// today returns what each user's plays wrote today. The caller holds c.mu.
func (c *Cache) today() map[string]int64 {
	if d := day(c.now()); d != c.day {
		c.day = d
		clear(c.written)
	}
	return c.written
}

func day(t time.Time) int64 { return t.Unix() / (24 * 60 * 60) }

// remove deletes an entry's files and then takes it off the index. The caller
// holds c.writing.
func (c *Cache) remove(e *entry) error {
	if err := c.removeFiles(e); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.index.remove(e)
	return nil
}

func (c *Cache) removeFiles(e *entry) error {
	if err := os.RemoveAll(c.path(e)); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(c.dir, e.user)) // unless there's more in it
	return nil
}

// sweep removes what is too old, and gives space back when the volume runs
// low: TIDAL auto-download waits for the same space.
func (c *Cache) sweep() {
	c.writing.Lock()
	defer c.writing.Unlock()
	c.mu.Lock()
	var all []*entry
	for _, u := range c.index.users {
		for e := range u.entries {
			all = append(all, e)
		}
	}
	c.mu.Unlock()
	var failed error
	for _, e := range all {
		_, err := os.Stat(c.path(e))
		c.mu.Lock()
		gone := e.expired(c.now()) || errors.Is(err, fs.ErrNotExist)
		c.mu.Unlock()
		if gone {
			failed = cmp.Or(failed, c.remove(e))
		}
	}
	if failed != nil {
		c.log.Warn("tidal audio cache: could not remove old files", "err", failed)
	}
	free, ok := c.free(c.dir)
	if !ok || int64(free) >= c.minFree {
		return
	}
	// Reuse the slice for the tracks still here. While we hold writing,
	// only plays can change their order, and open fixes it under mu.
	c.mu.Lock()
	c.evicting = all[:0]
	for _, u := range c.index.users {
		for e := range u.entries {
			c.evicting.Push(e)
		}
	}
	heap.Init(&c.evicting)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.evicting = nil
		c.mu.Unlock()
	}()

	// A bit more than needed, or one download later it would be low again.
	for need := c.minFree - int64(free) + c.maxBytes/10; need > 0; {
		c.mu.Lock()
		if len(c.evicting) == 0 {
			c.mu.Unlock()
			return
		}
		e := heap.Pop(&c.evicting).(*entry)
		c.mu.Unlock()
		if c.remove(e) != nil {
			return
		}
		need -= e.bytes
	}
}

// load replaces the index with what is on disk, without what a crash left
// behind and what is over the limits, should those have been lowered. The
// caller holds c.writing.
func (c *Cache) load() *index {
	x, now := newIndex(), c.now()
	written := map[string]int64{}
	_ = os.Chmod(c.dir, 0o700)
	users, _ := os.ReadDir(c.dir)
	for _, u := range users {
		userDir := filepath.Join(c.dir, u.Name())
		if strings.HasPrefix(u.Name(), tmpPrefix) {
			_ = os.Remove(userDir)
		}
		if !u.IsDir() || !isName(u.Name()) {
			continue
		}
		tracks, _ := os.ReadDir(userDir)
		for _, t := range tracks {
			info, err := t.Info()
			if err != nil || !t.IsDir() || !isName(t.Name()) {
				continue
			}
			played := info.ModTime()
			dir := filepath.Join(userDir, t.Name())
			files, _ := os.ReadDir(dir)
			for _, f := range files {
				name, s, ok := parseFileName(f.Name())
				info, err := f.Info()
				n := names{user: u.Name(), track: t.Name(), segment: name}
				if e := x.entry(n); ok && e != nil {
					_, twice := e.segments[name]
					ok = !twice
				}
				if !ok || err != nil || info.Size() != s.size {
					_ = os.RemoveAll(filepath.Join(dir, f.Name()))
					continue
				}
				x.add(n, s, info.ModTime(), played)
				if day(info.ModTime()) == day(now) {
					written[u.Name()] += onDisk(s.size)
				}
			}
			_ = os.Remove(dir) // unless there's something in it
		}
		_ = os.Remove(userDir)
	}
	remove := func(e *entry) bool { return c.removeFiles(e) == nil && x.remove(e) }
	for _, u := range x.users {
		for u.files > 0 && (u.bytes > c.maxBytes/userShare || u.files > c.maxFiles/userShare) && remove(u.oldest()) {
		}
	}
	for x.files > 0 && (x.bytes > c.maxBytes || x.files > c.maxFiles) && remove(x.oldest()) {
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.index = x
	for user, n := range written {
		c.today()[user] = max(c.today()[user], n)
	}
	return x
}

func isName(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 16
}

func parseFileName(file string) (name string, s segment, ok bool) {
	parts := strings.Split(file, "-")
	if len(parts) != 3 || !isName(parts[0]) || kinds[parts[2]] == "" {
		return "", segment{}, false
	}
	size, err := strconv.ParseInt(parts[1], 16, 64)
	return parts[0], segment{size: size, kind: parts[2]}, err == nil && size > 0
}
