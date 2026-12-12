package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/models"
)

type roomCatalog struct {
	shared  uuid.UUID
	lookups int
}

func (lib *roomCatalog) TrackIsPublic(_ context.Context, id uuid.UUID) (bool, error) {
	lib.lookups++
	return id == lib.shared, nil
}

func TestRoomsSocketPlaybackAndReconnect(t *testing.T) {
	sessions := &activitySocketSessions{cookieName: "session", user: &models.User{ID: uuid.New()}}
	catalog := &roomCatalog{shared: uuid.New()}
	h := &Rooms{Sessions: sessions, Background: t.Context(), Library: catalog}
	server := httptest.NewServer(middleware.Authenticate(sessions)(middleware.RequireUser(http.HandlerFunc(h.Socket))))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	send := func(c *websocket.Conn, msg roomMessage) {
		t.Helper()
		if err := wsjson.Write(ctx, c, msg); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c *websocket.Conn) roomSnapshot {
		t.Helper()
		var msg roomSnapshot
		if err := wsjson.Read(ctx, c, &msg); err != nil {
			t.Fatal(err)
		}
		return msg
	}
	dial := func(msg roomMessage) *websocket.Conn {
		t.Helper()
		c := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, "test")
		t.Cleanup(func() { _ = c.CloseNow() })
		send(c, msg)
		return c
	}

	host := dial(roomMessage{Type: "create"})
	start := read(host)
	if start.Type != "state" || len(start.Code) != 8 || start.Secret == "" || start.Count != 1 {
		t.Fatalf("bad initial state %+v", start)
	}
	song := roomPlayback{TrackID: catalog.shared.String(), Position: 30.25, Playing: true}
	send(host, roomMessage{Type: "update", roomPlayback: song})
	if got := read(host); got.TrackID != song.TrackID {
		t.Fatalf("updated track = %q", got.TrackID)
	}
	guest := dial(roomMessage{Type: "join", Code: start.Code})
	got := read(guest)
	if got.Secret != "" || got.TrackID != song.TrackID || !got.Playing || got.Position < song.Position || got.Count != 2 {
		t.Fatalf("invalid guest snapshot %+v", got)
	}
	if got := read(host); got.Count != 2 {
		t.Fatalf("host sees %d listeners", got.Count)
	}
	private := roomPlayback{TrackID: uuid.NewString(), Position: 50, Playing: true}
	send(host, roomMessage{Type: "update", roomPlayback: private})
	if got := read(guest); got.roomPlayback != (roomPlayback{}) {
		t.Fatalf("private playback leaked to the guest: %+v", got)
	}
	song.Playing, song.Position = false, 90.75
	send(host, roomMessage{Type: "update", roomPlayback: song})
	if got := read(guest); got.roomPlayback != song {
		t.Fatalf("paused seek = %+v", got)
	}
	_ = host.CloseNow()
	if got := read(guest); got.HostOnline || got.Playing {
		t.Fatalf("disconnect failed %+v", got)
	}
	host = dial(roomMessage{Type: "restore", Code: start.Code, Secret: start.Secret})
	if got := read(guest); !got.HostOnline || got.Count != 2 {
		t.Fatalf("restoring host failed %+v", got)
	}
	send(host, roomMessage{Type: "leave"})
	if got := read(guest); got.Type != "ended" {
		t.Fatalf("expected room termination, got %+v", got)
	}
	if got := read(dial(roomMessage{Type: "join", Code: start.Code})); got.Type != "unavailable" {
		t.Fatalf("joined expired room %+v", got)
	}
}

func roomPeer() *listener { return &listener{changed: make(chan struct{}, 1)} }

func TestRoomsOwnershipAndIsolation(t *testing.T) {
	h := &Rooms{}
	owner, other := uuid.New(), uuid.New()
	host, guest, replacement := roomPeer(), roomPeer(), roomPeer()
	r := h.enter(owner, roomMessage{Type: "create"}, host)
	if h.enter(other, roomMessage{Type: "join", Code: r.code}, guest) != r {
		t.Fatal("signed-in guest with a valid code could not join")
	}
	state := roomPlayback{TrackID: "tidal:123456", Playing: true}
	if h.update(t.Context(), r, guest, state) || h.update(t.Context(), r, host, roomPlayback{TrackID: "https://example.com/song"}) {
		t.Fatal("accepted guest controls or a non-track reference")
	}
	if h.enter(owner, roomMessage{Type: "restore", Code: r.code}, roomPeer()) != nil {
		t.Fatal("an invite alone granted host control")
	}
	restore := roomMessage{Type: "restore", Code: r.code, Secret: r.secret}
	if h.enter(other, restore, roomPeer()) != nil {
		t.Fatal("a different account reclaimed the host")
	}
	if h.enter(owner, restore, replacement) != r || h.update(t.Context(), r, host, state) {
		t.Fatal("old host retained control")
	}
	h.exit(r, host, true)
	if !h.update(t.Context(), r, replacement, state) || h.snapshot(r, guest).TrackID != state.TrackID {
		t.Fatal("replacement host failed")
	}
	h.exit(r, guest, true)
	if got := h.snapshot(r, replacement).Count; got != 1 {
		t.Fatalf("listeners after leave = %d", got)
	}
	h.exit(r, replacement, true)
}

func TestRoomsGraceExpiryAndOwnerLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &Rooms{}
		owner, other := uuid.New(), uuid.New()
		host, guest := roomPeer(), roomPeer()
		create := roomMessage{Type: "create"}
		r := h.enter(owner, create, host)
		join := roomMessage{Type: "join", Code: r.code}
		h.enter(other, join, guest)
		for i := 1; i < maxOwnerRooms; i++ {
			if h.enter(owner, create, roomPeer()) == nil {
				t.Fatalf("rejected room %d", i+1)
			}
		}
		if h.enter(owner, create, roomPeer()) != nil || h.enter(other, create, roomPeer()) == nil {
			t.Fatal("creation limit should apply per owner")
		}
		song := roomPlayback{TrackID: "tidal:1", Position: 14.5, Playing: true}
		if !h.update(t.Context(), r, host, song) {
			t.Fatal("host update failed")
		}
		time.Sleep(2250 * time.Millisecond)
		h.exit(r, host, false)
		if h.enter(owner, create, roomPeer()) != nil {
			t.Fatal("disconnect bypassed the owner's room limit")
		}
		time.Sleep(roomGrace - time.Second)
		if got := h.snapshot(r, guest); got.HostOnline || got.Playing || got.TrackID != song.TrackID || got.Position != 16.75 {
			t.Fatalf("playhead should freeze exactly at disconnect: %+v", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := h.snapshot(r, guest); got.Type != "ended" {
			t.Fatalf("guest in expired room: %+v", got)
		}
		restore := roomMessage{Type: "restore", Code: r.code, Secret: r.secret}
		if h.enter(owner, restore, roomPeer()) != nil || h.enter(other, join, roomPeer()) != nil {
			t.Fatal("expired room still accepts connections")
		}
		if h.enter(owner, create, roomPeer()) == nil {
			t.Fatal("expired room retained owner's slot")
		}
	})
}

func TestRoomsLimitsAndHostSeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &Rooms{}
		owner := uuid.New()
		host := roomPeer()
		r := h.enter(owner, roomMessage{Type: "create"}, host)
		join := roomMessage{Type: "join", Code: r.code}
		for i := 1; i < maxListeners; i++ {
			if h.enter(uuid.New(), join, roomPeer()) != r {
				t.Fatalf("rejected guest %d", i)
			}
		}
		if h.enter(uuid.New(), join, roomPeer()) != nil {
			t.Fatal("overfilled active room")
		}
		h.exit(r, host, false)
		if h.enter(uuid.New(), join, roomPeer()) != nil {
			t.Fatal("guest took the host's seat")
		}
		for i := 1; i < maxRooms; i++ {
			h.rooms[strconv.Itoa(i)] = &room{}
		}
		if h.enter(uuid.New(), roomMessage{Type: "create"}, roomPeer()) != nil {
			t.Fatal("exceeded server room limit")
		}
		replacement := roomPeer()
		if h.enter(owner, roomMessage{Type: "restore", Code: r.code, Secret: r.secret}, replacement) != r {
			t.Fatal("host could not return to a full room")
		}
		time.Sleep(roomGrace)
		synctest.Wait()
		if got := h.snapshot(r, replacement); !got.HostOnline || got.Count != maxListeners {
			t.Fatalf("restored room after original expiry: %+v", got)
		}
	})
}

func TestRoomsKeepPublicTrackAcrossVisibilityRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := uuid.New()
		lib := &roomCatalog{shared: id}
		h := &Rooms{Library: lib}
		host := roomPeer()
		r := h.enter(uuid.New(), roomMessage{Type: "create"}, host)
		// A slightly early heartbeat lands just before the 15-second
		// expiry. A guest can join at any point between two updates.
		const beat = 2995 * time.Millisecond
		for i := range 20 {
			if !h.update(t.Context(), r, host, roomPlayback{TrackID: id.String(), Playing: true}) {
				t.Fatal("heartbeat rejected")
			}
			time.Sleep(beat / 2)
			guest := roomPeer()
			h.enter(uuid.New(), roomMessage{Type: "join", Code: r.code}, guest)
			if got := h.snapshot(r, guest); got.TrackID != id.String() || !got.Playing {
				t.Fatalf("heartbeat %d: interrupted public track: %+v", i, got)
			}
			h.exit(r, guest, true)
			time.Sleep(beat - beat/2)
		}
		if lib.lookups < 2 || lib.lookups >= 20 {
			t.Fatalf("expected periodic visibility checks, got %d", lib.lookups)
		}
	})
}

func TestRoomsCanonicalTrackAndVisibility(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := uuid.New()
		lib := &roomCatalog{shared: id}
		h := &Rooms{Library: lib}
		host, guest := roomPeer(), roomPeer()
		r := h.enter(uuid.New(), roomMessage{Type: "create"}, host)
		h.enter(uuid.New(), roomMessage{Type: "join", Code: r.code}, guest)
		check := func(raw, want string) {
			t.Helper()
			if !h.update(t.Context(), r, host, roomPlayback{TrackID: raw, Playing: true, Position: 1}) {
				t.Fatalf("rejected %q", raw)
			}
			got := h.snapshot(r, guest).roomPlayback
			if got.TrackID != want || (want == "" && got != (roomPlayback{})) {
				t.Fatalf("published %+v for %q, want %q", got, raw, want)
			}
		}
		check("  LOCAL%3A"+strings.ToUpper(id.String()), id.String())
		time.Sleep(3 * time.Second)
		check(id.String(), id.String())
		if lib.lookups != 1 {
			t.Fatalf("repeated visibility lookup on heartbeat: %d calls", lib.lookups)
		}
		lib.shared = uuid.Nil
		<-guest.changed // consume the last heartbeat
		time.Sleep(roomVisibilityTTL - 3*time.Second)
		synctest.Wait()
		select {
		case <-guest.changed:
		default:
			t.Fatal("idle host left existing guests playing after the visibility check expired")
		}
		if got := h.snapshot(r, guest).roomPlayback; got != (roomPlayback{}) {
			t.Fatalf("expired visibility still sent to listeners: %+v", got)
		}
		check(id.String(), "")
		lib.shared = id
		time.Sleep(roomVisibilityTTL)
		check(id.String(), id.String())
		lib.shared = uuid.Nil
		check(" TiDaL%3A000123 ", "tidal:123")
		check(id.String(), "")
		lib.shared = id
		check("", "")
		check(id.String(), id.String())
		check("tidal:321", "tidal:321")
		<-guest.changed
		time.Sleep(roomVisibilityTTL)
		synctest.Wait()
		if got := h.snapshot(r, guest); got.TrackID != "tidal:321" || len(guest.changed) != 0 {
			t.Fatalf("old visibility timer interrupted a later track: %+v", got)
		}
		for _, invalid := range []string{"tidal:foo", "tidal:0", uuid.Nil.String()} {
			if h.update(t.Context(), r, host, roomPlayback{TrackID: invalid}) {
				t.Fatalf("accepted invalid track %q", invalid)
			}
		}
	})
}

type revokedRoomSessions struct{}

func (revokedRoomSessions) LookupUser(context.Context, string) (auth.SessionInfo, *models.User, error) {
	return auth.SessionInfo{}, nil, auth.ErrSessionNotFound
}

func TestRoomsSocketCutoff(t *testing.T) {
	for _, test := range []string{"revoked session", "excessive updates"} {
		t.Run(test, func(t *testing.T) {
			sessions := &activitySocketSessions{cookieName: "session", user: &models.User{ID: uuid.New()}}
			h := &Rooms{Sessions: revokedRoomSessions{}, Background: t.Context()}
			ticks := make(chan time.Time, 1)
			// Keep every update in the same rate window even on slow runners.
			now := func() time.Time { return time.Unix(1, 0) }
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				h.socket(w, req, ticks, now)
			})
			server := httptest.NewServer(middleware.Authenticate(sessions)(middleware.RequireUser(handler)))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			host := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, "test")
			defer host.CloseNow()
			send := func(msg roomMessage) {
				t.Helper()
				if err := wsjson.Write(ctx, host, msg); err != nil {
					t.Fatal(err)
				}
			}
			read := func(want string) roomSnapshot {
				t.Helper()
				var msg roomSnapshot
				if err := wsjson.Read(ctx, host, &msg); err != nil || msg.Type != want {
					t.Fatalf("want %q, got %+v, error %v", want, msg, err)
				}
				return msg
			}
			send(roomMessage{Type: "create"})
			start := read("state")
			if test == "revoked session" {
				ticks <- time.Now()
				read("unauthorized")
			} else {
				update := roomMessage{Type: "update", roomPlayback: roomPlayback{TrackID: "tidal:1"}}
				for range maxRoomUpdates {
					send(update)
					read("state")
				}
				send(update)
			}
			var msg roomSnapshot
			if err := wsjson.Read(ctx, host, &msg); err == nil || ctx.Err() != nil {
				t.Fatalf("expected server to disconnect, got %+v, error %v", msg, err)
			}
			// Stop the grace timer for this disconnected test host.
			replacement := roomPeer()
			restore := roomMessage{Type: "restore", Code: start.Code, Secret: start.Secret}
			if r := h.enter(sessions.user.ID, restore, replacement); r != nil {
				h.exit(r, replacement, true)
			}
		})
	}
}
