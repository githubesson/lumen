package handlers

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/trackref"
)

// Rooms are short-lived sessions on a single server. Only a track reference
// crosses accounts. Each listener fetches metadata and audio as themselves.
type Rooms struct {
	Library interface {
		TrackIsPublic(context.Context, uuid.UUID) (bool, error)
	}
	Sessions   playbackSessionStore
	Background context.Context

	mu    sync.Mutex
	rooms map[string]*room
}

type room struct {
	code            string
	owner           uuid.UUID
	secret          string
	host            *listener
	members         map[*listener]struct{}
	last            roomPlayback
	at              time.Time
	visibleUntil    time.Time
	visibilityTimer *time.Timer
	expiry          *time.Timer
}

// A slow listener only needs the latest snapshot. Never block another
// member on a network write or accumulate a backlog of obsolete seeks.
type listener struct {
	changed chan struct{}

	// Only the socket's reader accesses the visibility cache.
	checked      uuid.UUID
	checkedUntil time.Time
	public       bool
}

type roomPlayback struct {
	TrackID  string  `json:"trackId"`
	Position float64 `json:"position"`
	Playing  bool    `json:"playing"`
}

type roomMessage struct {
	Type   string `json:"type"`
	Code   string `json:"code,omitempty"`
	Secret string `json:"secret,omitempty"`
	roomPlayback
}

type roomSnapshot struct {
	Type       string `json:"type"`
	Code       string `json:"code"`
	Secret     string `json:"secret,omitempty"`
	HostOnline bool   `json:"hostOnline"`
	Count      int    `json:"count"`
	roomPlayback
}

const (
	roomGrace         = 45 * time.Second
	roomTimeout       = 8 * time.Second
	roomVisibilityTTL = 15 * time.Second
	roomRefreshAhead  = 6 * time.Second // two host heartbeats
	maxOwnerRooms     = 3
	maxRoomUpdates    = 20
	maxListeners      = 64
	maxRooms          = 1024
)

func (r *room) notify() {
	for p := range r.members {
		select {
		case p.changed <- struct{}{}:
		default:
		}
	}
}

// An 8-character invite is enough to join. Reclaiming the host socket also
// requires its unshared random capability and the original signed-in account.
func (h *Rooms) enter(user uuid.UUID, msg roomMessage, p *listener) *room {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rooms[msg.Code]
	switch msg.Type {
	case "create":
		if len(h.rooms) >= maxRooms {
			return nil
		}
		// Count rooms in the reconnect grace period too. This scan only
		// runs on creation and is bounded by the server-wide limit.
		owned := 0
		for _, active := range h.rooms {
			if active.owner == user {
				owned++
				if owned >= maxOwnerRooms {
					return nil
				}
			}
		}
		if h.rooms == nil {
			h.rooms = make(map[string]*room)
		}
		var entropy [5]byte
		rand.Read(entropy[:])
		code := base32.StdEncoding.EncodeToString(entropy[:])
		if h.rooms[code] != nil {
			return nil
		}
		r = &room{
			code: code, owner: user, secret: rand.Text(), host: p,
			members: make(map[*listener]struct{}),
		}
		h.rooms[code] = r
	case "restore":
		if r == nil || r.owner != user || r.secret != msg.Secret {
			return nil
		}
		if r.expiry != nil {
			r.expiry.Stop()
			r.expiry = nil
		}
		// The old TCP connection might still be half-open.
		if r.host != nil {
			delete(r.members, r.host)
			close(r.host.changed)
		}
		r.host = p
	case "join":
		if r == nil {
			return nil
		}
		seats := maxListeners
		if r.host == nil {
			seats-- // The host can always reclaim their seat.
		}
		if len(r.members) >= seats {
			return nil
		}
	default:
		return nil
	}
	r.members[p] = struct{}{}
	r.notify()
	return r
}

func (h *Rooms) end(r *room) {
	delete(h.rooms, r.code)
	if r.visibilityTimer != nil {
		r.visibilityTimer.Stop()
	}
	for p := range r.members {
		close(p.changed)
	}
	clear(r.members)
}

func (h *Rooms) exit(r *room, p *listener, explicit bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := r.members[p]; !ok {
		return
	}
	delete(r.members, p)
	if r.host == p {
		if explicit {
			h.end(r)
			return
		}
		r.host = nil
		r.last = r.playbackNow()
		r.last.Playing = false
		// A temporary outage pauses guests. End an abandoned room even
		// when there are no other connections to drive cleanup.
		var expiry *time.Timer
		expiry = time.AfterFunc(roomGrace, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.rooms[r.code] == r && r.host == nil && r.expiry == expiry {
				h.end(r)
			}
		})
		r.expiry = expiry
	}
	r.notify()
}

// Caller holds the room lock. Never send an expired local reference to
// a late joiner, even if the host stops sending updates.
func (r *room) playbackNow() roomPlayback {
	now := time.Now()
	if !r.visibleUntil.IsZero() && !now.Before(r.visibleUntil) {
		return roomPlayback{}
	}
	v := r.last
	if v.Playing {
		v.Position += now.Sub(r.at).Seconds()
	}
	return v
}

// Caller holds the room lock. If the host stays connected but stops
// publishing, guests must still stop when the last visibility check expires.
func (h *Rooms) setVisibilityDeadline(r *room, until time.Time) {
	if until.Equal(r.visibleUntil) {
		return
	}
	if r.visibilityTimer != nil {
		r.visibilityTimer.Stop()
		r.visibilityTimer = nil
	}
	r.visibleUntil = until
	if until.IsZero() {
		return
	}
	r.visibilityTimer = time.AfterFunc(time.Until(until), func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.rooms[r.code] != r || !r.visibleUntil.Equal(until) {
			return
		}
		r.visibilityTimer = nil
		r.visibleUntil = time.Time{}
		r.last = roomPlayback{}
		r.notify()
	})
}

func (h *Rooms) update(ctx context.Context, r *room, p *listener, playback roomPlayback) bool {
	if playback.Position < 0 || playback.Position > 7*24*60*60 || len(playback.TrackID) > 80 {
		return false
	}
	var local uuid.UUID
	if playback.TrackID != "" {
		ref, err := trackref.Parse(playback.TrackID)
		if err != nil {
			return false
		}
		if ref.Source == trackref.SourceTIDAL {
			id, err := strconv.ParseUint(ref.ID, 10, 64)
			if err != nil || id == 0 {
				return false
			}
			playback.TrackID = trackref.Remote(ref.Source, strconv.FormatUint(id, 10))
		} else {
			local = ref.LocalID
			if local == uuid.Nil {
				return false
			}
			playback.TrackID = local.String()
		}
	} else {
		playback = roomPlayback{}
	}

	// A playlist entry can omit the personal-upload flag. Check before
	// publishing even its ID. Cache only the current uninterrupted track,
	// outside the room lock, to avoid a query on every heartbeat.
	if local == uuid.Nil {
		p.checked, p.checkedUntil = uuid.Nil, time.Time{}
	} else {
		// Refresh before the hard expiry so a join between slightly early
		// heartbeats cannot momentarily clear an actively playing track.
		if p.checked != local || time.Until(p.checkedUntil) <= roomRefreshAhead {
			call, done := context.WithTimeout(ctx, roomTimeout)
			public, err := h.Library.TrackIsPublic(call, local)
			done()
			if err != nil {
				return false
			}
			p.checked, p.public, p.checkedUntil = local, public, time.Now().Add(roomVisibilityTTL)
		}
		if !p.public {
			playback = roomPlayback{}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.host != p || h.rooms[r.code] != r {
		return false
	}
	r.last, r.at = playback, time.Now()
	var until time.Time
	if playback.TrackID != "" {
		until = p.checkedUntil
	}
	h.setVisibilityDeadline(r, until)
	r.notify()
	return true
}

func (h *Rooms) snapshot(r *room, p *listener) roomSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := r.members[p]; !ok {
		return roomSnapshot{Type: "ended"}
	}
	out := roomSnapshot{
		Type: "state", Code: r.code, Count: len(r.members), HostOnline: r.host != nil,
		roomPlayback: r.playbackNow(),
	}
	if p == r.host {
		out.Secret = r.secret
	}
	return out
}

func (h *Rooms) Socket(w http.ResponseWriter, req *http.Request) {
	ticker := time.NewTicker(playbackSocketPingInterval)
	defer ticker.Stop()
	h.socket(w, req, ticker.C, time.Now)
}

func (h *Rooms) socket(w http.ResponseWriter, req *http.Request, ticks <-chan time.Time, now func() time.Time) {
	u, ok := requireUser(w, req)
	if !ok {
		return
	}
	token, ok := middleware.SessionTokenFromContext(req.Context())
	if !ok {
		http.Error(w, "session required", http.StatusUnauthorized)
		return
	}
	c, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1024)
	bg := h.Background
	if bg == nil {
		bg = context.Background()
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	write := func(msg roomSnapshot) error {
		call, done := context.WithTimeout(ctx, roomTimeout)
		defer done()
		return wsjson.Write(call, c, msg)
	}
	var hello roomMessage
	start, done := context.WithTimeout(ctx, roomTimeout)
	err = wsjson.Read(start, c, &hello)
	done()
	if err != nil {
		return
	}
	p := &listener{changed: make(chan struct{}, 1)}
	r := h.enter(u.ID, hello, p)
	if r == nil {
		_ = write(roomSnapshot{Type: "unavailable"})
		return
	}
	defer h.exit(r, p, false)

	// A reader must run alongside Ping to process the peer's pong.
	safego.Go("listening room reader", func() {
		defer cancel()
		window, n := now(), 0
		for {
			var msg roomMessage
			if wsjson.Read(ctx, c, &msg) != nil {
				return
			}
			if msg.Type == "leave" {
				h.exit(r, p, true)
				return
			}
			if at := now(); at.Sub(window) >= time.Second {
				window, n = at, 0
			}
			n++
			if n > maxRoomUpdates || hello.Type == "join" || msg.Type != "update" || !h.update(ctx, r, p, msg.roomPlayback) {
				return
			}
		}
	})
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.changed:
			msg := h.snapshot(r, p)
			if write(msg) != nil || msg.Type == "ended" {
				return
			}
		case <-ticks:
			call, done := context.WithTimeout(ctx, roomTimeout)
			_, current, err := h.Sessions.LookupUser(call, token)
			done()
			if err != nil || current == nil || current.ID != u.ID || current.Disabled || current.MustResetPassword {
				_ = write(roomSnapshot{Type: "unauthorized"})
				return
			}
			ping, done := context.WithTimeout(ctx, roomTimeout)
			err = c.Ping(ping)
			done()
			if err != nil {
				return
			}
		}
	}
}
