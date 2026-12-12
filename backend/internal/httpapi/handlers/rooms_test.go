package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/models"
)

type roomCatalog struct{ shared uuid.UUID }

func (lib roomCatalog) TrackIsPublic(_ context.Context, id uuid.UUID) (bool, error) {
	return id == lib.shared, nil
}

func TestRoomsSocketPlaybackAndReconnect(t *testing.T) {
	sessions := &activitySocketSessions{cookieName: "session", user: &models.User{ID: uuid.New()}}
	catalog := roomCatalog{shared: uuid.New()}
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

func TestRoomsOwnershipAndIsolation(t *testing.T) {
	h := &Rooms{}
	owner, other := uuid.New(), uuid.New()
	peer := func() *listener { return &listener{changed: make(chan struct{}, 1)} }
	host, guest, replacement := peer(), peer(), peer()
	r := h.enter(owner, roomMessage{Type: "create"}, host)
	if h.enter(other, roomMessage{Type: "join", Code: r.code}, guest) != r {
		t.Fatal("signed-in guest with a valid code could not join")
	}
	state := roomPlayback{TrackID: "tidal:123456", Playing: true}
	if h.update(t.Context(), r, guest, state) || h.update(t.Context(), r, host, roomPlayback{TrackID: "https://example.com/song"}) {
		t.Fatal("accepted guest controls or a non-track reference")
	}
	if h.enter(owner, roomMessage{Type: "restore", Code: r.code}, peer()) != nil {
		t.Fatal("an invite alone granted host control")
	}
	restore := roomMessage{Type: "restore", Code: r.code, Secret: r.secret}
	if h.enter(other, restore, peer()) != nil {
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
