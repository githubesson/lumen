package audiocache

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// segmentSize is what the tests' segments hold. Each takes segmentSpace.
const (
	segmentSize  = 10_000
	segmentSpace = 4 * blockSize
)

type clock struct{ at atomic.Int64 }

func (c *clock) now() time.Time          { return time.Unix(0, c.at.Load()) }
func (c *clock) advance(d time.Duration) { c.at.Add(int64(d)) }

func newClock() *clock {
	c := &clock{}
	// Noon, so a few hours more are the same day.
	c.at.Store(time.Now().Truncate(24 * time.Hour).Add(12 * time.Hour).UnixNano())
	return c
}

// open returns a cache of maxBytes in dir that has read what is there.
func open(t *testing.T, dir string, maxBytes int64, now *clock) *Cache {
	t.Helper()
	c := New(Config{Dir: dir, MaxBytes: maxBytes, Secret: []byte("secret")})
	c.now = now.now
	c.free = func(string) (uint64, bool) { return 1 << 40, true }
	c.reload()
	t.Cleanup(func() { settle(t, c) }) // before the folder is removed
	return c
}

func (c *Cache) reload() {
	c.writing.Lock()
	defer c.writing.Unlock()
	c.load()
}

func newCache(t *testing.T, maxBytes int64) (*Cache, *clock) {
	t.Helper()
	now := newClock()
	return open(t, filepath.Join(t.TempDir(), "tidal-audio"), maxBytes, now), now
}

// content is what TIDAL has for a segment.
func content(k Key) []byte {
	h := fnv.New64()
	io.WriteString(h, k.Track+"/"+k.Segment)
	b := make([]byte, segmentSize)
	rand.New(rand.NewSource(int64(h.Sum64()))).Read(b)
	return b
}

func answer(status int, contentType string, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status, ContentLength: int64(len(body)),
		Header: http.Header{"Content-Type": {contentType}},
		Body:   io.NopCloser(bytes.NewReader(body)),
	}
}

// play gets a segment the way the server does, checks it, and reports whether
// it came from TIDAL.
func play(t *testing.T, c *Cache, k Key) (fetched bool) {
	t.Helper()
	audio, resp := c.Get(k), (*http.Response)(nil)
	if audio == nil {
		fetched = true
		var err error
		audio, resp, err = c.Fetch(context.Background(), k, func(context.Context) (*http.Response, error) {
			return answer(200, "audio/mp4", content(k)), nil
		})
		if err != nil {
			t.Fatalf("play %v: %v", k, err)
		}
	}
	var body io.Reader = audio
	if audio == nil {
		defer resp.Body.Close()
		body = resp.Body
	} else {
		defer audio.Close()
	}
	got, err := io.ReadAll(body)
	if err != nil || !bytes.Equal(got, content(k)) {
		t.Fatalf("play %v: got %d bytes that aren't the segment's (err %v)", k, len(got), err)
	}
	return fetched
}

func settle(t *testing.T, c *Cache) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		busy := len(c.fetches) > 0 || c.memory != 0 || len(c.userMemory) != 0
		c.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a fetch never finished, or never gave its memory back")
		}
	}
}

// playTrack plays one segment after the other. A new file and its folder get
// the test's time, as they would the real one.
func playTrack(t *testing.T, c *Cache, user, track string, segments int) (fetched int) {
	t.Helper()
	for i := range segments {
		k := Key{user, track, fmt.Sprint(i)}
		if !play(t, c, k) {
			continue
		}
		fetched++
		settle(t, c)
		c.mu.Lock()
		n := c.names(k)
		e, s := c.index.find(n, c.now())
		c.mu.Unlock()
		if e != nil {
			_ = os.Chtimes(filepath.Join(c.path(e), s.fileName(n.segment)), c.now(), c.now())
			_ = os.Chtimes(c.path(e), c.now(), c.now())
		}
	}
	return fetched
}

// diskUse is the space of all files and folders in dir.
func diskUse(dir string) (size int64, files int) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			size += blockSize
			return nil
		}
		if info, err := d.Info(); err == nil {
			size += (info.Size() + blockSize - 1) / blockSize * blockSize
			files++
		}
		return nil
	})
	return size, files
}

func (c *Cache) has(user, track string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.index.entry(c.names(Key{user, track, ""})) != nil
}

func TestPlayingAgainComesFromDisk(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	if got := playTrack(t, c, "ann", "1", 5); got != 5 {
		t.Fatalf("first play fetched %d of 5 segments", got)
	}
	if got := playTrack(t, c, "ann", "1", 5); got != 0 {
		t.Errorf("playing again fetched %d segments", got)
	}
	if got := playTrack(t, c, "bob", "1", 5); got != 0 {
		t.Errorf("a second listener fetched %d segments", got)
	}
	audio := c.Get(Key{"ann", "1", "0"})
	defer audio.Close()
	if audio.Type != "audio/mp4" || audio.ETag == "" {
		t.Errorf("type %q, etag %q", audio.Type, audio.ETag)
	}
}

func TestSizeDropsTheLeastRecentlyPlayedTrack(t *testing.T) {
	const max = 40 * segmentSpace
	c, now := newCache(t, max)
	// Four users with a quarter each fill it.
	for i, user := range []string{"ann", "bob", "cid", "dee"} {
		for track := range 2 {
			playTrack(t, c, user, fmt.Sprintf("%d-%d", i, track), 5)
			now.advance(time.Minute)
		}
	}
	if c.index.bytes != max {
		t.Fatalf("holds %d bytes, want %d", c.index.bytes, max)
	}
	playTrack(t, c, "bob", "0-0", 1) // so ann's second track is the oldest
	now.advance(time.Minute)
	playTrack(t, c, "eve", "new", 5)
	if used, _ := diskUse(c.dir); used > max {
		t.Errorf("%d bytes on disk, allowed %d", used, max)
	}
	for _, tc := range []struct {
		user, track string
		want        bool
	}{{"ann", "0-0", true}, {"ann", "0-1", false}, {"bob", "1-0", true}, {"dee", "3-1", true}, {"eve", "new", true}} {
		if got := c.has(tc.user, tc.track); got != tc.want {
			t.Errorf("%s's track %s kept: %v, want %v", tc.user, tc.track, got, tc.want)
		}
	}
}

func TestNumberOfFiles(t *testing.T) {
	c, now := newCache(t, 1<<30)
	c.maxFiles = 40
	for user := range 6 {
		for track := range 5 {
			playTrack(t, c, fmt.Sprint(user), fmt.Sprintf("%d-%d", user, track), 4)
			now.advance(time.Second)
			if _, files := diskUse(c.dir); files > c.maxFiles {
				t.Fatalf("%d files on disk, allowed %d", files, c.maxFiles)
			}
			if u := c.index.user(c.names(Key{User: fmt.Sprint(user)}).user); u.files > c.maxFiles/userShare {
				t.Fatalf("%d files of one user, allowed %d", u.files, c.maxFiles/userShare)
			}
		}
	}
	if _, files := diskUse(c.dir); files < c.maxFiles-4 {
		t.Errorf("only %d files on disk of %d allowed", files, c.maxFiles)
	}
}

func TestSizeHoldsUnderConcurrentWrites(t *testing.T) {
	const max = 60 * segmentSpace
	c, _ := newCache(t, max)
	c.now = time.Now
	done := make(chan struct{})
	var most int64
	var watch sync.WaitGroup
	watch.Add(1)
	go func() {
		defer watch.Done()
		for {
			// A file being moved into place while this looks can be counted
			// twice.
			if used, _ := diskUse(c.dir); used > most {
				if again, _ := diskUse(c.dir); again > most {
					most = min(used, again)
				}
			}
			select {
			case <-done:
				return
			default:
			}
		}
	}()
	var players sync.WaitGroup
	for user := range 12 {
		players.Add(1)
		go func() {
			defer players.Done()
			for i := range 200 {
				play(t, c, Key{fmt.Sprint(user), fmt.Sprint(user%3, i/8), fmt.Sprint(i % 8)})
				c.mu.Lock()
				if c.index.bytes > max {
					t.Errorf("%d bytes in the index, allowed %d", c.index.bytes, max)
				}
				c.mu.Unlock()
			}
		}()
	}
	players.Wait()
	settle(t, c)
	close(done)
	watch.Wait()
	// On one CPU the watcher can miss the last writes. Include the
	// settled cache in the peak, keeping every earlier observation.
	used, files := diskUse(c.dir)
	if used > most {
		most = used
	}
	// Beyond the files: the cache's folder, and one file on its way in.
	if most > max+blockSize {
		t.Errorf("up to %d bytes on disk, allowed %d", most, max)
	}
	if most < max/2 {
		t.Errorf("the disk never held more than %d bytes of %d", most, max)
	}
	if files != c.index.files {
		t.Errorf("%d files on disk, %d in the index", files, c.index.files)
	}
	bytes, count := c.index.bytes, c.index.files
	c.reload()
	if c.index.bytes != bytes || c.index.files != count {
		t.Errorf("the disk holds %d bytes in %d files, the index had %d in %d", c.index.bytes, c.index.files, bytes, count)
	}
}

func TestRestartCarriesOnWithWhatIsOnDisk(t *testing.T) {
	c, now := newCache(t, 40*segmentSpace)
	for i, track := range []string{"old", "older", "new"} {
		playTrack(t, c, "ann", track, 3)
		now.advance(time.Duration(i+1) * time.Hour)
	}
	playTrack(t, c, "ann", "old", 1) // the most recent now
	used := c.index.bytes

	now.advance(time.Minute)
	c = open(t, c.dir, 40*segmentSpace, now)
	if c.index.bytes != used || c.index.files != 9 {
		t.Fatalf("after a restart: %d bytes in %d files, want %d in 9", c.index.bytes, c.index.files, used)
	}
	if got := c.written[c.names(Key{User: "ann"}).user]; got != used {
		t.Errorf("counts %d bytes for today, want %d", got, used)
	}
	playTrack(t, c, "ann", "more", 3)
	if !c.has("ann", "old") || c.has("ann", "older") || !c.has("ann", "new") {
		t.Error("the least recently played track wasn't the one that went")
	}

	// With a lower limit, down to that at once.
	c = open(t, c.dir, 12*segmentSpace, now)
	if disk, _ := diskUse(c.dir); disk > 12*segmentSpace/userShare+2*blockSize || !c.has("ann", "more") {
		t.Errorf("%d bytes on disk after the limit was lowered", disk)
	}
}

func TestCrashLeftoversAreNeverServed(t *testing.T) {
	c, now := newCache(t, 100*segmentSpace)
	playTrack(t, c, "ann", "1", 3)
	n := c.names(Key{"ann", "1", "1"})
	folder := filepath.Join(c.dir, n.user, n.track)
	cut := filepath.Join(folder, segment{size: segmentSize, kind: "a"}.fileName(n.segment))
	if err := os.Truncate(cut, 100); err != nil {
		t.Fatal(err)
	}
	// A segment that's half there while the server runs isn't either, and
	// takes its track along.
	if audio := c.Get(Key{"ann", "1", "1"}); audio != nil {
		t.Fatal("served a truncated file")
	}
	for deadline := time.Now().Add(5 * time.Second); exists(folder); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the truncated track is still on disk")
		}
	}

	playTrack(t, c, "ann", "1", 3)
	leftovers := []string{
		filepath.Join(c.dir, tmpPrefix+"123"),
		filepath.Join(folder, "notes.txt"),
		filepath.Join(folder, segment{size: 5, kind: "a"}.fileName(n.segment)),
		cut,
	}
	for _, path := range leftovers {
		if err := os.WriteFile(path, []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The same segment twice, both whole.
	twin := segment{size: 4, kind: "a"}.fileName(c.names(Key{"ann", "1", "2"}).segment)
	if err := os.WriteFile(filepath.Join(folder, twin), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	c = open(t, c.dir, 100*segmentSpace, now)
	for _, path := range leftovers {
		if exists(path) {
			t.Errorf("%s is still there after a restart", filepath.Base(path))
		}
	}
	if _, files := diskUse(c.dir); files != 2 || c.index.files != 2 {
		t.Errorf("%d files on disk and %d in the index, want 2", files, c.index.files)
	}
	if got := playTrack(t, c, "ann", "1", 3); got != 1 {
		t.Errorf("fetched %d segments, want the one that was cut", got)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestTurnedOffKeepsNothingAndClearsTheFolder(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	playTrack(t, c, "ann", "1", 3)
	off := New(Config{Dir: c.dir})
	if off != nil || exists(c.dir) {
		t.Fatalf("cache %v, folder exists: %v", off, exists(c.dir))
	}
	for range 2 {
		if !play(t, off, Key{"ann", "1", "0"}) {
			t.Error("played from a cache that is off")
		}
	}
	if exists(c.dir) {
		t.Error("the folder is back")
	}
}

func TestApartFromMusic(t *testing.T) {
	top := t.TempDir()
	dir := filepath.Join(top, "cache", "tidal-audio")
	library := filepath.Join(dir, "library")
	song := filepath.Join(library, "song.flac")
	if err := os.MkdirAll(library, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(song, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, music := range []string{top, dir, library} {
		for _, max := range []int64{0, 1 << 30} {
			if New(Config{Dir: dir, MaxBytes: max, MusicRoots: []string{t.TempDir(), music}}) != nil {
				t.Errorf("there is a cache in %s, with music in %s", dir, music)
			}
		}
	}
	// Links don't hide it, whether or not the folder exists yet.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(top, link); err != nil {
		t.Fatal(err)
	}
	for dir, music := range map[string]string{
		filepath.Join(link, "new", "tidal-audio"): top,
		filepath.Join(top, "new", "tidal-audio"):  link,
		top:                                       filepath.Join(link, "cache"),
	} {
		if New(Config{Dir: dir, MaxBytes: 1 << 30, MusicRoots: []string{music}}) != nil {
			t.Errorf("there is a cache in %s, with music in %s", dir, music)
		}
	}
	if New(Config{Dir: filepath.Join(link, "new", "tidal-audio"), MaxBytes: 1 << 30, MusicRoots: []string{library}}) == nil {
		t.Error("no cache next to the music")
	}
	// Turning it off only deletes what it wrote, whatever else is there.
	New(Config{Dir: dir})
	if !exists(song) {
		t.Error("deleted a song")
	}
}

// Files that can't be deleted keep counting, so there's never more on disk
// than allowed.
func TestWhatCannotBeDeletedCounts(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	const max = 40 * segmentSpace
	c, now := newCache(t, max)
	playTrack(t, c, "ann", "1", 5)
	now.advance(time.Minute)
	playTrack(t, c, "ann", "2", 5)
	readOnly(t, filepath.Join(c.dir, c.names(Key{User: "ann"}).user), 0o500)
	check := func(when string) {
		t.Helper()
		if _, files := diskUse(c.dir); files != 10 || c.index.files != 10 {
			t.Errorf("%s: %d files on disk, %d counted, want 10", when, files, c.index.files)
		}
	}
	for track := range 3 {
		now.advance(writeRetry)
		playTrack(t, c, "ann", fmt.Sprint("new", track), 2)
	}
	check("after playing on")
	c.sweep()
	c.maxBytes /= 2
	c.reload()
	check("after a restart with a lower limit")
}

// One segment of a track being gone takes all of that listener's copy along,
// also when somebody else runs into it who has a part of their own.
func TestBrokenTrackGoesAsAWhole(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	playTrack(t, c, "ann", "1", 2)
	play(t, c, Key{"bob", "1", "2"})
	settle(t, c)
	n := c.names(Key{"ann", "1", "0"})
	ann, bob := filepath.Join(c.dir, n.user, n.track), filepath.Join(c.dir, c.names(Key{User: "bob"}).user, n.track)
	if err := os.Remove(filepath.Join(ann, segment{size: segmentSize, kind: "a"}.fileName(n.segment))); err != nil {
		t.Fatal(err)
	}
	if c.Get(Key{"bob", "1", "0"}) != nil {
		t.Fatal("played a file that is gone")
	}
	for deadline := time.Now().Add(5 * time.Second); exists(ann); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the rest of the track is still there")
		}
	}
	settle(t, c)
	c.writing.Lock()
	defer c.writing.Unlock()
	if _, files := diskUse(c.dir); files != 1 || c.index.files != 1 || !exists(bob) {
		t.Errorf("%d files on disk and %d in the index, want bob's 1", files, c.index.files)
	}
}

// A bad sector, say, only costs one play.
func TestFileThatCannotBeReadIsGivenUp(t *testing.T) {
	for _, locked := range []bool{false, true} { // the second: it can't be deleted either
		c, now := newCache(t, 100*segmentSpace)
		playTrack(t, c, "ann", "1", 2)
		k := Key{"bob", "1", "0"}
		audio := c.Get(k)
		if audio == nil {
			t.Fatal("not on disk")
		}
		if locked {
			if os.Geteuid() == 0 {
				t.Skip("root can delete anything")
			}
			n := c.names(Key{"ann", "1", "0"})
			readOnly(t, filepath.Join(c.dir, n.user, n.track), 0o500)
		}
		audio.close() // reading fails from here on
		if _, err := io.ReadAll(audio); err == nil {
			t.Fatal("no error")
		}
		if !play(t, c, k) {
			t.Errorf("played from the same file again (locked: %v)", locked)
		}
		settle(t, c)
		if locked {
			if c.index.files != 3 {
				t.Errorf("%d files count, want ann's 2 that are still there and bob's new one", c.index.files)
			}
			continue
		}
		now.advance(writeRetry)
		if play(t, c, k) {
			t.Error("wasn't kept again")
		}
	}
}

func TestLowFreeSpace(t *testing.T) {
	c, now := newCache(t, 40*segmentSpace)
	var free atomic.Int64
	free.Store(1 << 30)
	c.free = func(string) (uint64, bool) { return uint64(free.Load()), true }
	c.minFree = 1 << 20
	for track := range 3 {
		playTrack(t, c, "ann", fmt.Sprint(track), 3)
		now.advance(time.Minute)
	}
	_, before := diskUse(c.dir)

	free.Store(c.minFree + segmentSpace - 1)
	if playTrack(t, c, "bob", "9", 3) != 3 || c.has("bob", "9") {
		t.Error("kept a segment that took the last free space")
	}
	c.sweep()
	if _, files := diskUse(c.dir); files != before {
		t.Errorf("%d files left of %d with enough space", files, before)
	}

	// Another program took the space: give some back, the oldest first.
	free.Store(c.minFree - 1)
	c.sweep()
	if c.has("ann", "0") || !c.has("ann", "2") {
		t.Errorf("kept the oldest: %v, the newest: %v", c.has("ann", "0"), c.has("ann", "2"))
	}

	free.Store(1 << 30)
	now.advance(writeRetry)
	playTrack(t, c, "bob", "9", 3)
	if !c.has("bob", "9") {
		t.Error("keeps nothing with space to spare again")
	}
}

func TestLowSpaceAfterExpiry(t *testing.T) {
	c, now := newCache(t, 40*segmentSpace)
	playTrack(t, c, "ann", "expired", 2)
	now.advance(maxIdle + time.Minute)
	playTrack(t, c, "ann", "replayed", 2)
	now.advance(time.Minute)
	playTrack(t, c, "bob", "first", 3)
	now.advance(time.Minute)
	playTrack(t, c, "ann", "second", 2)
	now.advance(time.Minute)
	playTrack(t, c, "bob", "new", 3)
	now.advance(time.Minute)

	// A play after the age check changes which tracks should go. With
	// four segments and one byte needed, the first two whole tracks go.
	c.minFree = 1
	c.free = func(string) (uint64, bool) {
		a := c.Get(Key{"bob", "replayed", "0"})
		if a == nil {
			t.Fatal("missed the replay")
		}
		a.Close()
		return 0, true
	}
	c.sweep()
	if !c.has("ann", "replayed") || !c.has("bob", "new") {
		t.Fatal("the two most recently played tracks should be left")
	}
	if _, files := diskUse(c.dir); files != 5 || c.index.files != 5 || c.index.bytes != 5*segmentSpace {
		t.Fatalf("%d files left, counted %d files and %d bytes", files, c.index.files, c.index.bytes)
	}
	for name, want := range map[string]int{"ann": 2, "bob": 3} {
		u := c.index.users[c.names(Key{User: name}).user]
		if u == nil || u.files != want || u.bytes != int64(want)*segmentSpace {
			t.Errorf("%s's counts: %+v, want %d segments", name, u, want)
		}
	}
}

func TestPlaysBetweenEvictions(t *testing.T) {
	c, now := newCache(t, 40*segmentSpace)
	for _, track := range []string{"first", "second", "third", "fourth", "fifth"} {
		playTrack(t, c, "ann", track, 1)
		now.advance(time.Minute)
	}
	// Between picking a track and deleting its files, a play can still
	// open it. Only plays of other tracks can change the next choice.
	c.writing.Lock()
	defer c.writing.Unlock()
	for e := range c.index.users[c.names(Key{User: "ann"}).user].entries {
		heap.Push(&c.evicting, e)
	}
	pick := func(want string) {
		t.Helper()
		if e := heap.Pop(&c.evicting).(*entry); e.track != c.names(Key{Track: want}).track {
			t.Fatalf("expected %s to be the least recently played", want)
		}
	}
	touch := func(track string) {
		t.Helper()
		a := c.Get(Key{"ann", track, "0"})
		if a == nil {
			t.Fatal("missed a play during eviction")
		}
		a.Close()
	}
	pick("first")
	touch("first")
	touch("second")
	pick("third")
	now.advance(-time.Hour) // a play can also move a timestamp back
	touch("fifth")
	pick("fifth")
	pick("fourth")
	pick("second")
}

func TestLowSpaceStopsOnFailedRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	c, now := newCache(t, 40*segmentSpace)
	for _, track := range []string{"first", "locked", "last"} {
		playTrack(t, c, "ann", track, 2)
		now.advance(time.Minute)
	}
	locked := c.index.entry(c.names(Key{"ann", "locked", "0"}))
	readOnly(t, c.path(locked), 0o500)
	c.minFree = 1
	c.free = func(string) (uint64, bool) { return 0, true }
	c.sweep()
	if c.has("ann", "first") || !c.has("ann", "locked") || !c.has("ann", "last") {
		t.Fatal("should have stopped at the first track that could not be deleted")
	}
	if _, files := diskUse(c.dir); files != 4 || c.index.files != 4 || c.index.bytes != 4*segmentSpace {
		t.Fatalf("%d files left, counted %d files and %d bytes", files, c.index.files, c.index.bytes)
	}
	readOnly(t, c.path(locked), 0o700)
	c.sweep()
	if c.index.files != 0 || c.index.bytes != 0 || len(c.index.users) != 0 {
		t.Error("did not reclaim all the remaining space once deletion succeeded")
	}
}

func TestAUserOnlyPushesOutTheirOwn(t *testing.T) {
	const max = 40 * segmentSpace
	c, now := newCache(t, max)
	playTrack(t, c, "bob", "bobs", 5) // older than anything of ann's
	for track := range 15 {
		now.advance(24 * time.Hour / 5) // so the daily limit isn't what holds
		playTrack(t, c, "ann", fmt.Sprint(track), 4)
		if u := c.index.user(c.names(Key{User: "ann"}).user); u.bytes > max/userShare {
			t.Fatalf("ann's plays take %d bytes, allowed %d", u.bytes, max/userShare)
		}
	}
	if got := playTrack(t, c, "bob", "bobs", 5); got != 0 {
		t.Errorf("bob had to fetch %d segments again", got)
	}
	if c.has("ann", "12") || !c.has("ann", "13") || !c.has("ann", "14") {
		t.Error("ann doesn't have her two last tracks")
	}
}

func TestATrackIsNotRemovedForItsOwnEnd(t *testing.T) {
	c, _ := newCache(t, 40*segmentSpace)
	playTrack(t, c, "ann", "long", 15)
	if got := playTrack(t, c, "ann", "long", 10); got != 0 {
		t.Errorf("fetched %d of the first 10 segments again", got)
	}
}

func TestDailyLimit(t *testing.T) {
	const max = 41 * segmentSpace // half of it isn't a whole number of segments
	c, now := newCache(t, max)
	written := func() int64 {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.today()[c.names(Key{User: "ann"}).user]
	}
	for track := range 10 {
		playTrack(t, c, "ann", fmt.Sprint(track), 5)
		now.advance(time.Minute)
	}
	if got := written(); got > max/2 || got < max/2-segmentSpace {
		t.Errorf("ann's plays wrote %d bytes in a day, allowed %d", got, max/2)
	}
	if c.has("ann", "9") || !c.has("ann", "3") {
		t.Error("not the first tracks of the day are kept")
	}
	if playTrack(t, c, "bob", "b", 5) != 5 || !c.has("bob", "b") {
		t.Error("ann's limit is bob's too")
	}
	now.advance(24 * time.Hour)
	playTrack(t, c, "ann", "tomorrow", 5)
	if !c.has("ann", "tomorrow") {
		t.Error("the limit still holds the next day")
	}
}

func TestAges(t *testing.T) {
	c, now := newCache(t, 100*segmentSpace)
	playTrack(t, c, "ann", "once", 2)
	playTrack(t, c, "ann", "daily", 2)
	for day := 1; day <= 30; day++ {
		now.advance(24 * time.Hour)
		c = open(t, c.dir, 100*segmentSpace, now) // the times are on disk
		c.sweep()
		if got, want := c.has("ann", "once"), day <= 7; got != want {
			t.Fatalf("day %d without a play: kept %v", day, got)
		}
		if got := playTrack(t, c, "bob", "daily", 2); got != 0 {
			t.Fatalf("day %d of playing daily: fetched %d segments", day, got)
		}
	}
	playTrack(t, c, "ann", "daily", 3) // more of it doesn't make it younger
	now.advance(time.Minute)
	// Not even before the next sweep.
	if got := playTrack(t, c, "bob", "daily", 1); got != 1 {
		t.Error("played a copy of more than 30 days old")
	}
	c.sweep()
	if c.has("ann", "daily") || !c.has("bob", "daily") {
		t.Error("the old copy is still there, or the new one isn't")
	}
}

func TestLongTracksAreNotKeptWhole(t *testing.T) {
	c, _ := newCache(t, 1000*segmentSpace)
	c.maxTrack = 6*segmentSpace + blockSize
	playTrack(t, c, "ann", "1", 10)
	playTrack(t, c, "bob", "1", 10) // the limit is the track's, whoever plays it
	if _, files := diskUse(c.dir); files != 6 {
		t.Errorf("%d segments of one track on disk, allowed 6", files)
	}
}

func TestFolderDeletedWhileRunning(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	playTrack(t, c, "ann", "1", 3)
	playTrack(t, c, "ann", "2", 3)
	if err := os.RemoveAll(c.dir); err != nil {
		t.Fatal(err)
	}
	if got := playTrack(t, c, "ann", "1", 3); got != 3 {
		t.Errorf("fetched %d segments, want all 3", got)
	}
	if got := playTrack(t, c, "ann", "1", 3); got != 0 {
		t.Errorf("fetched %d segments of a track that was kept again", got)
	}
	c.sweep()
	if _, files := diskUse(c.dir); files != 3 || c.index.files != 3 {
		t.Errorf("%d files on disk and %d in the index, want 3", files, c.index.files)
	}
}

func TestDiskThatCannotBeWritten(t *testing.T) {
	c, now := newCache(t, 100*segmentSpace)
	playTrack(t, c, "ann", "1", 2)
	// A file where the folder should be fails for root as well.
	parent := filepath.Dir(c.dir)
	good := c.dir
	c.dir = filepath.Join(parent, "file")
	if err := os.WriteFile(c.dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := playTrack(t, c, "ann", "2", 3); got != 3 {
		t.Errorf("fetched %d segments, want 3", got)
	}
	c.dir = good
	playTrack(t, c, "ann", "3", 1)
	k := Key{"ann", "3", "0"} // one that was on its way when the disk failed
	c.store(c.names(k), segment{size: segmentSize, kind: "a"}, content(k))
	if c.has("ann", "3") {
		t.Error("tried the disk again right after it failed")
	}
	now.advance(writeRetry)
	playTrack(t, c, "ann", "3", 1)
	if !c.has("ann", "3") {
		t.Error("still keeps nothing after the disk was fixed")
	}
}

func TestReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	c, now := newCache(t, 40*segmentSpace)
	playTrack(t, c, "ann", "1", 5)
	readOnly(t, c.dir, 0o500)
	if got := playTrack(t, c, "ann", "1", 5); got != 0 {
		t.Errorf("fetched %d segments that are on disk", got)
	}
	for track := range 5 {
		if got := playTrack(t, c, "bob", fmt.Sprint("bobs", track), 5); got != 5 {
			t.Errorf("fetched %d segments, want 5", got)
		}
		now.advance(writeRetry)
	}
	now.advance(2 * maxIdle)
	c.sweep()
	readOnly(t, c.dir, 0o700)
	// The files it couldn't remove still count once they can be read again.
	c.sweep()
	if _, files := diskUse(c.dir); files != 0 {
		t.Errorf("%d old files left", files)
	}
}

func readOnly(t *testing.T, dir string, mode fs.FileMode) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			// Before going in, so writable folders can be walked.
			err = os.Chmod(path, mode)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
}

func TestUnreadableFileIsNotGivenUp(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read anything")
	}
	c, _ := newCache(t, 100*segmentSpace)
	playTrack(t, c, "ann", "1", 2)
	n := c.names(Key{"ann", "1", "0"})
	file := filepath.Join(c.dir, n.user, n.track, segment{size: segmentSize, kind: "a"}.fileName(n.segment))
	for _, mode := range []fs.FileMode{0, 0o600} {
		if err := os.Chmod(file, mode); err != nil {
			t.Fatal(err)
		}
		if fetched := play(t, c, Key{"bob", "1", "0"}); fetched != (mode == 0) {
			t.Errorf("mode %o: fetched %v", mode, fetched)
		}
		settle(t, c)
	}
}

func TestFilesArePrivateAndSayNothing(t *testing.T) {
	c, _ := newCache(t, 100*segmentSpace)
	const user, track = "8d3b1f1e-7a34-4c0e-9a52-0f1f0a4f6f55", "77646168"
	playTrack(t, c, user, track, 2)
	seen := 0
	err := filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		} else {
			seen++
			if filepath.Ext(path) != "" {
				t.Errorf("%s has an extension, which the library scanner may go by", path)
			}
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", path, got, want)
		}
		if rel, _ := filepath.Rel(c.dir, path); strings.Contains(rel, track) || strings.Contains(rel, user) {
			t.Errorf("%s names the user or the track", rel)
		}
		return nil
	})
	if err != nil || seen != 2 {
		t.Fatalf("%d files, err %v", seen, err)
	}
	// Nor can somebody with a list of tracks tell from the names.
	other := &Cache{secret: []byte("another")}
	if other.names(Key{user, track, "0"}) == c.names(Key{user, track, "0"}) {
		t.Error("the names don't depend on the secret")
	}
}

func TestNothingIsKeptBeforeTheDiskWasRead(t *testing.T) {
	c := New(Config{Dir: filepath.Join(t.TempDir(), "tidal-audio"), MaxBytes: 1 << 30, Secret: []byte("s")})
	for range 2 {
		if !play(t, c, Key{"ann", "1", "0"}) {
			t.Error("played from a cache that isn't ready")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if play(t, c, Key{"ann", "1", "0"}); c.Get(Key{"ann", "1", "0"}) != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("keeps nothing while running")
		}
	}
	cancel()
	<-done
}

var errUpstream = errors.New("upstream")
