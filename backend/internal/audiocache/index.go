package audiocache

import (
	"strconv"
	"time"
)

// index is what is on disk.
type index struct {
	bytes  int64
	files  int
	tracks map[string][]*entry
	users  map[string]*user
}

// user is what one user's plays put in.
type user struct {
	bytes   int64
	files   int
	entries map[*entry]struct{}
}

// entry is one track as one user's plays put it in. Tracks go as a whole: one
// that lost its beginning would start as slowly as one that isn't there.
type entry struct {
	user, track string
	bytes       int64
	created     time.Time // of its oldest segment
	played      time.Time
	saved       time.Time // the played time that is on disk
	segments    map[string]segment
	broken      bool // a file isn't what it should be
	heapIndex   int  // during low-space eviction, -1 once picked for removal
}

type segment struct {
	size int64
	kind string // a key of kinds
}

func (s segment) fileName(name string) string {
	return name + "-" + strconv.FormatInt(s.size, 16) + "-" + s.kind
}

func newIndex() *index {
	return &index{tracks: map[string][]*entry{}, users: map[string]*user{}}
}

func (x *index) user(name string) *user {
	u := x.users[name]
	if u == nil {
		u = &user{entries: map[*entry]struct{}{}}
		x.users[name] = u
	}
	return u
}

func (x *index) entry(n names) *entry {
	for _, e := range x.tracks[n.track] {
		if e.user == n.user {
			return e
		}
	}
	return nil
}

// find returns the entry, whoever's play put it in, that has a segment.
func (x *index) find(n names, now time.Time) (*entry, segment) {
	for _, e := range x.tracks[n.track] {
		if s, ok := e.segments[n.segment]; ok && !e.expired(now) {
			return e, s
		}
	}
	return nil, segment{}
}

func (x *index) trackBytes(track string) (sum int64) {
	for _, e := range x.tracks[track] {
		sum += e.bytes
	}
	return sum
}

func (x *index) add(n names, s segment, created, played time.Time) {
	u, e := x.user(n.user), x.entry(n)
	if e == nil {
		e = &entry{user: n.user, track: n.track, created: created, segments: map[string]segment{}}
		x.tracks[n.track] = append(x.tracks[n.track], e)
		u.entries[e] = struct{}{}
	}
	if created.Before(e.created) {
		e.created = created
	}
	// Adding a file is also what sets its folder's time on disk.
	e.played, e.saved = played, played
	e.segments[n.segment] = s
	size := onDisk(s.size)
	e.bytes += size
	u.bytes += size
	x.bytes += size
	u.files++
	x.files++
}

// remove reports false when the entry isn't there anymore.
func (x *index) remove(e *entry) bool {
	u := x.users[e.user]
	if u == nil {
		return false
	}
	if _, ok := u.entries[e]; !ok {
		return false
	}
	delete(u.entries, e)
	var left []*entry
	for _, other := range x.tracks[e.track] {
		if other != e {
			left = append(left, other)
		}
	}
	if x.tracks[e.track] = left; left == nil {
		delete(x.tracks, e.track)
	}
	u.bytes -= e.bytes
	x.bytes -= e.bytes
	u.files -= len(e.segments)
	x.files -= len(e.segments)
	if u.files == 0 {
		delete(x.users, e.user)
	}
	return true
}

func (x *index) has(e *entry) bool {
	u := x.users[e.user]
	if u == nil {
		return false
	}
	_, ok := u.entries[e]
	return ok
}

func (e *entry) expired(now time.Time) bool {
	return e.broken || now.Sub(e.played) > maxIdle || now.Sub(e.created) > maxAge
}

// oldest is the user's least recently played entry, or nil.
func (u *user) oldest() (out *entry) {
	for e := range u.entries {
		if out == nil || e.played.Before(out.played) {
			out = e
		}
	}
	return out
}

func (x *index) oldest() (out *entry) {
	for _, u := range x.users {
		if e := u.oldest(); e != nil && (out == nil || e.played.Before(out.played)) {
			out = e
		}
	}
	return out
}

// evictionHeap keeps the least recently played track first during a sweep.
type evictionHeap []*entry

func (h evictionHeap) Len() int           { return len(h) }
func (h evictionHeap) Less(i, j int) bool { return h[i].played.Before(h[j].played) }
func (h evictionHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIndex, h[j].heapIndex = i, j
}

func (h *evictionHeap) Push(x any) {
	e := x.(*entry)
	e.heapIndex = len(*h)
	*h = append(*h, e)
}

func (h *evictionHeap) Pop() any {
	last := len(*h) - 1
	e := (*h)[last]
	e.heapIndex = -1
	*h = (*h)[:last]
	return e
}
