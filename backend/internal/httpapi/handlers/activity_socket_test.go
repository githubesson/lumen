package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/activity"
	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/models"
)

func TestActivitySocketBroadcastsPersonalizedSnapshots(t *testing.T) {
	userID := uuid.New()
	sessions := &activitySocketSessions{
		cookieName: "test_session",
		user:       &models.User{ID: userID, Username: "listener"},
	}
	store := &activitySocketStore{rows: make(map[string]activity.Activity)}
	background, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &Activity{
		Store:      store,
		Hub:        activity.NewHub(),
		Sessions:   sessions,
		Background: background,
	}
	handler := middleware.Authenticate(sessions)(
		middleware.RequireUser(http.HandlerFunc(h.Socket)),
	)
	server := httptest.NewServer(handler)
	defer server.Close()

	ctx, cancelDial := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDial()
	deviceA := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, "a")
	defer deviceA.CloseNow()
	deviceB := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, "b")
	defer deviceB.CloseNow()

	if initial := readActivitySocketMessage(t, ctx, deviceA); initial.Activity != nil {
		t.Fatalf("device A initial activity = %+v, want nil", initial.Activity)
	}
	if initial := readActivitySocketMessage(t, ctx, deviceB); initial.Activity != nil {
		t.Fatalf("device B initial activity = %+v, want nil", initial.Activity)
	}

	volume := 0.42
	muted := true
	if err := wsjson.Write(ctx, deviceA, playbackSocketClientMessage{
		Type:     "activity.update",
		Protocol: playbackSocketProtocolVersion,
		Revision: 1,
		Activity: &playbackActivityReq{
			DeviceID:    "a",
			DeviceName:  "Phone",
			TrackID:     "track-1",
			Title:       "First track",
			PositionSec: 12,
			IsPlaying:   true,
			Volume:      &volume,
			Muted:       &muted,
		},
	}); err != nil {
		t.Fatalf("write update: %v", err)
	}

	updated := readActivitySocketMessage(t, ctx, deviceB)
	if updated.Type != "activity.snapshot" || updated.Protocol != playbackSocketProtocolVersion {
		t.Fatalf("unexpected server envelope: %+v", updated)
	}
	if updated.Activity == nil || updated.Activity.DeviceID != "a" || updated.Activity.PositionSec != 12 {
		t.Fatalf("device B activity = %+v, want device A at 12s", updated.Activity)
	}
	if updated.Activity.Volume != volume || !updated.Activity.Muted {
		t.Fatalf("device B volume = %v muted = %v, want %v/true", updated.Activity.Volume, updated.Activity.Muted, volume)
	}

	if err := wsjson.Write(ctx, deviceA, playbackSocketClientMessage{
		Type:     "activity.clear",
		Protocol: playbackSocketProtocolVersion,
		Revision: 2,
		DeviceID: "a",
	}); err != nil {
		t.Fatalf("write clear: %v", err)
	}
	if cleared := readActivitySocketMessage(t, ctx, deviceB); cleared.Activity != nil {
		t.Fatalf("device B cleared activity = %+v, want nil", cleared.Activity)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.currentReads != 0 || store.recentReads != 3 {
		t.Fatalf("socket reads = %d current / %d recent, want one shared read per initial/update/clear snapshot", store.currentReads, store.recentReads)
	}
}

func TestActivitySocketRoutesRemoteControlCommands(t *testing.T) {
	userID := uuid.New()
	sessions := &activitySocketSessions{
		cookieName: "test_session",
		user:       &models.User{ID: userID, Username: "controller"},
	}
	store := &activitySocketStore{rows: make(map[string]activity.Activity)}
	background, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &Activity{
		Store:      store,
		Hub:        activity.NewHub(),
		Sessions:   sessions,
		Background: background,
	}
	handler := middleware.Authenticate(sessions)(
		middleware.RequireUser(http.HandlerFunc(h.Socket)),
	)
	server := httptest.NewServer(handler)
	defer server.Close()

	ctx, cancelDial := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDial()
	controller := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, "phone")
	defer controller.CloseNow()
	target := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, "desktop")
	defer target.CloseNow()
	readActivitySocketMessage(t, ctx, controller)
	readActivitySocketMessage(t, ctx, target)

	writeSocketMessage(t, ctx, controller, playbackSocketClientMessage{
		Type:           "device.hello",
		Protocol:       playbackSocketProtocolVersion,
		Revision:       1,
		DeviceName:     "iPhone",
		Capabilities:   []string{"playback", "seek", "volume", "queue"},
		ControlEnabled: true,
	})
	writeSocketMessage(t, ctx, target, playbackSocketClientMessage{
		Type:           "device.hello",
		Protocol:       playbackSocketProtocolVersion,
		Revision:       1,
		DeviceName:     "Desktop",
		Capabilities:   []string{"playback", "seek", "volume", "queue"},
		ControlEnabled: true,
	})

	controllerDevices := readDeviceSnapshotContaining(t, ctx, controller, "desktop")
	if len(controllerDevices.Devices) != 2 {
		t.Fatalf("controller devices = %+v, want two", controllerDevices.Devices)
	}
	readDeviceSnapshotContaining(t, ctx, target, "phone")

	queue := json.RawMessage(`{"revision":"queue-1","tracks":[{"id":"t70","title":"Song","duration_ms":1000},{"id":"t71","title":"Next","duration_ms":1000}],"index":0,"offset":70,"total":120,"shuffle":true,"repeat":"all"}`)
	writeSocketMessage(t, ctx, target, playbackSocketClientMessage{
		Type: "activity.update", Protocol: playbackSocketProtocolVersion, Revision: 2,
		Activity: &playbackActivityReq{DeviceID: "desktop", DeviceName: "Desktop", TrackID: "t70", Title: "Song", IsPlaying: true},
		Queue:    queue,
	})
	for {
		snapshot := readDeviceSnapshotContaining(t, ctx, controller, "desktop")
		found := false
		for _, device := range snapshot.Devices {
			if device.DeviceID == "desktop" && len(device.Queue) > 0 {
				var got map[string]any
				if err := json.Unmarshal(device.Queue, &got); err != nil {
					t.Fatal(err)
				}
				if got["revision"] != "queue-1" || got["offset"] != float64(70) || got["shuffle"] != true {
					t.Fatalf("unexpected queue: %s", device.Queue)
				}
				found = true
			}
		}
		if found {
			break
		}
	}
	// A controller connecting after playback began receives the existing queue.
	late := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, "late-phone")
	defer late.CloseNow()
	writeSocketMessage(t, ctx, late, playbackSocketClientMessage{
		Type: "device.hello", Protocol: playbackSocketProtocolVersion, Revision: 1,
		DeviceName: "Late phone", Capabilities: []string{"queue"}, ControlEnabled: true,
	})
	snapshot := readDeviceSnapshotContaining(t, ctx, late, "desktop")
	for _, device := range snapshot.Devices {
		if device.DeviceID == "desktop" && len(device.Queue) == 0 {
			t.Fatal("late controller missed queue")
		}
	}

	commandID := uuid.NewString()
	writeSocketMessage(t, ctx, controller, playbackSocketClientMessage{
		Type:           "playback.command",
		Protocol:       playbackSocketProtocolVersion,
		Revision:       2,
		CommandID:      commandID,
		TargetDeviceID: "desktop",
		Action:         "set_playing",
		Args:           json.RawMessage(`{"playing":false}`),
	})
	routed := readSocketMessageType(t, ctx, target, "playback.command")
	if routed.CommandID != commandID || routed.SourceDeviceID != "phone" ||
		routed.TargetDeviceID != "desktop" || routed.Action != "set_playing" {
		t.Fatalf("routed command = %+v", routed)
	}
	if string(routed.Args) != `{"playing":false}` {
		t.Fatalf("routed args = %s", routed.Args)
	}

	writeSocketMessage(t, ctx, target, playbackSocketClientMessage{
		Type:      "playback.command_result",
		Protocol:  playbackSocketProtocolVersion,
		Revision:  3,
		CommandID: commandID,
		Status:    "applied",
	})
	result := readSocketMessageType(t, ctx, controller, "playback.command_result")
	if result.CommandID != commandID || result.Status != "applied" ||
		result.TargetDeviceID != "desktop" {
		t.Fatalf("command result = %+v", result)
	}

	writeSocketMessage(t, ctx, controller, playbackSocketClientMessage{
		Type:           "playback.command",
		Protocol:       playbackSocketProtocolVersion,
		Revision:       3,
		CommandID:      uuid.NewString(),
		TargetDeviceID: "offline-device",
		Action:         "next",
		Args:           json.RawMessage(`{}`),
	})
	offline := readSocketMessageType(t, ctx, controller, "playback.command_result")
	if offline.Status != "offline" || offline.TargetDeviceID != "offline-device" {
		t.Fatalf("offline result = %+v", offline)
	}
	writeSocketMessage(t, ctx, target, playbackSocketClientMessage{
		Type: "activity.clear", Protocol: playbackSocketProtocolVersion, Revision: 4, DeviceID: "desktop",
	})
	for {
		snapshot := readDeviceSnapshotContaining(t, ctx, controller, "desktop")
		cleared := false
		for _, device := range snapshot.Devices {
			if device.DeviceID == "desktop" && device.Activity == nil && len(device.Queue) == 0 {
				cleared = true
			}
		}
		if cleared {
			break
		}
	}

}

// The number of frames per update isn't fixed, so this reads until a position
// arrives and looks at every device snapshot on the way.
func TestActivitySocketSendsEachQueueOnce(t *testing.T) {
	sessions := &activitySocketSessions{
		cookieName: "test_session",
		user:       &models.User{ID: uuid.New(), Username: "listener"},
	}
	background, stop := context.WithCancel(context.Background())
	defer stop()
	h := &Activity{
		Store:      &activitySocketStore{rows: make(map[string]activity.Activity)},
		Hub:        activity.NewHub(),
		Sessions:   sessions,
		Background: background,
	}
	server := httptest.NewServer(middleware.Authenticate(sessions)(
		middleware.RequireUser(http.HandlerFunc(h.Socket)),
	))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	connect := func(query, name string) *websocket.Conn {
		conn := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, query)
		writeSocketMessage(t, ctx, conn, playbackSocketClientMessage{
			Type: "device.hello", Protocol: playbackSocketProtocolVersion, Revision: 1, DeviceName: name, ControlEnabled: true,
		})
		return conn
	}
	player := connect("player&queue_delta=1", "Player")
	defer player.CloseNow()
	current := connect("current&queue_delta=1", "Current")
	defer current.CloseNow()
	older := connect("older", "Older")
	defer older.CloseNow()

	revision := uint64(1)
	publish := func(position int, queue string) {
		revision++
		writeSocketMessage(t, ctx, player, playbackSocketClientMessage{
			Type: "activity.update", Protocol: playbackSocketProtocolVersion, Revision: revision,
			Activity: &playbackActivityReq{DeviceID: "player", DeviceName: "Player", TrackID: "a", Title: "A", PositionSec: position, IsPlaying: true},
			Queue:    json.RawMessage(queue),
		})
	}
	// until returns the player's entry in every snapshot up to a position.
	until := func(conn *websocket.Conn, position int) []playbackDeviceResp {
		var entries []playbackDeviceResp
		for {
			for _, device := range readSocketMessageType(t, ctx, conn, "devices.snapshot").Devices {
				if device.DeviceID != "player" {
					continue
				}
				entries = append(entries, device)
				if device.Activity != nil && device.Activity.PositionSec == position {
					return entries
				}
			}
		}
	}
	count := func(entries []playbackDeviceResp) (queues, unchanged int) {
		for _, entry := range entries {
			if len(entry.Queue) > 0 {
				queues++
			}
			if entry.QueueUnchanged {
				unchanged++
			}
			if len(entry.Queue) > 0 && entry.QueueUnchanged {
				t.Fatalf("both a queue and queue_unchanged: %+v", entry)
			}
		}
		return queues, unchanged
	}

	const first = `{"revision":"one","tracks":[{"id":"a","title":"A","duration_ms":1000}],"index":0,"offset":0,"total":1,"shuffle":false,"repeat":"off"}`
	publish(1, first)
	received := until(current, 1)
	for position := 2; position <= 6; position++ {
		// One at a time, or the server would combine their snapshots.
		publish(position, "")
		received = append(received, until(current, position)...)
	}
	if queues, unchanged := count(received); queues != 1 || unchanged < 5 {
		t.Fatalf("5 heartbeats sent the queue %d times and marked it unchanged %d times, want 1 and at least 5", queues, unchanged)
	}
	if queues, unchanged := count(until(player, 6)); queues != 0 || unchanged != 0 {
		t.Fatalf("player got its own queue back: %d queues, %d unchanged", queues, unchanged)
	}
	// A client that never asked for queue_delta reads a missing queue as empty.
	entries := until(older, 6)
	if last := entries[len(entries)-1]; len(last.Queue) == 0 || last.QueueUnchanged {
		t.Fatalf("older client missed the queue: %+v", last)
	}

	publish(7, strings.Replace(first, "one", "two", 1))
	publish(8, "")
	entries = until(current, 8)
	if queues, _ := count(entries); queues != 1 {
		t.Fatalf("edited queue sent %d times, want 1", queues)
	}
	// A new connection starts from nothing, so its first snapshot has the queue.
	current.CloseNow()
	current = connect("current&queue_delta=1", "Current")
	defer current.CloseNow()
	received = until(current, 8)
	publish(9, "")
	received = append(received, until(current, 9)...)
	if queues, unchanged := count(received); queues != 1 || unchanged == 0 || len(received[0].Queue) == 0 {
		t.Fatalf("reconnect got the queue %d times and %d unchanged, want it once and first", queues, unchanged)
	}
}

// Every step looks at the whole list, so a row that swaps or drops out in
// between fails here.
func TestDeviceListHasOneRowPerBrowser(t *testing.T) {
	hub, user := activity.NewHub(), uuid.New()
	track := json.RawMessage(`{"tracks":[{"id":"a"}]}`)
	tabs := map[string]*activity.Subscription{}
	closers := map[string]func(){}
	open := func(id, browser string) {
		tabs[id], closers[id] = hub.Register(user, id)
		hub.Announce(tabs[id], "Device", nil, true, browser)
	}
	playing := map[string]*playbackActivityResp{}
	step := func(name, receiver string, want ...string) {
		t.Helper()
		slices.Sort(want)
		// Paused tabs must stay visible even when all queues are omitted.
		full := hub.Devices(user)
		seen := make(map[string]uint64)
		for _, device := range full {
			seen[device.DeviceID] = device.QueueVersion
		}
		for _, snapshot := range [][]activity.Device{full, hub.DevicesFor(tabs[receiver], seen)} {
			var got []string
			for _, device := range foldBrowserTabs(snapshot, receiver, playing) {
				got = append(got, device.DeviceID)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: %s sees %v, want %v", name, receiver, got, want)
			}
		}
	}

	open("phone", "")
	open("desktop", "")
	// IDs sort against the order the tabs open in, so only that order can keep
	// the row in place.
	open("tab5", "chrome")
	open("tab4", "chrome")
	open("tab3", "chrome")
	open("other", "firefox")
	step("idle tabs", "phone", "phone", "desktop", "tab5", "other")
	step("idle tabs", "tab4", "phone", "desktop", "tab4", "other")
	open("tab2", "chrome")
	step("another idle tab opened", "phone", "phone", "desktop", "tab5", "other")
	closers["tab3"]()
	step("another idle tab closed", "phone", "phone", "desktop", "tab5", "other")
	closers["tab5"]()
	step("the row's own tab closed", "phone", "phone", "desktop", "tab4", "other")

	hub.UpdateQueue(tabs["tab2"], track)
	step("one tab playing", "phone", "phone", "desktop", "tab2", "other")
	step("one tab playing", "tab4", "phone", "desktop", "tab2", "tab4", "other")
	step("one tab playing", "tab2", "phone", "desktop", "tab2", "other")
	hub.UpdateQueue(tabs["tab4"], track)
	step("two tabs playing", "phone", "phone", "desktop", "tab2", "tab4", "other")
	open("tab1", "chrome")
	step("an idle tab beside them", "phone", "phone", "desktop", "tab2", "tab4", "other")
	step("an idle tab beside them", "tab1", "phone", "desktop", "tab1", "tab2", "tab4", "other")
	hub.UpdateQueue(tabs["tab4"], nil)
	hub.UpdateQueue(tabs["tab2"], nil)
	step("a controlled tab ran out of tracks beside an older idle one", "phone", "phone", "desktop", "tab2", "other")

	// Published over REST, which has no queue.
	playing["tab1"] = &playbackActivityResp{}
	step("a track without a queue", "phone", "phone", "desktop", "tab1", "other")
	delete(playing, "tab1")

	// A page from before browser_id uses the shared ID as its device ID.
	open("chrome", "")
	step("an older idle tab", "phone", "phone", "desktop", "tab2", "other")
	hub.UpdateQueue(tabs["chrome"], track)
	step("an older tab playing", "phone", "phone", "desktop", "chrome", "other")
}

func TestActivitySocketFoldsBrowserTabs(t *testing.T) {
	sessions := &activitySocketSessions{
		cookieName: "test_session",
		user:       &models.User{ID: uuid.New(), Username: "listener"},
	}
	background, stop := context.WithCancel(context.Background())
	defer stop()
	h := &Activity{
		Store:      &activitySocketStore{rows: make(map[string]activity.Activity)},
		Hub:        activity.NewHub(),
		Sessions:   sessions,
		Background: background,
	}
	server := httptest.NewServer(middleware.Authenticate(sessions)(
		middleware.RequireUser(http.HandlerFunc(h.Socket)),
	))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connect := func(id, browser string) *websocket.Conn {
		conn := dialActivitySocket(t, ctx, server.URL, sessions.cookieName, id)
		writeSocketMessage(t, ctx, conn, playbackSocketClientMessage{
			Type: "device.hello", Protocol: playbackSocketProtocolVersion, Revision: 1,
			DeviceName: id, BrowserID: browser, Capabilities: []string{"playback"}, ControlEnabled: true,
		})
		return conn
	}
	sees := func(conn *websocket.Conn, want ...string) {
		t.Helper()
		for {
			var got []string
			for _, device := range readSocketMessageType(t, ctx, conn, "devices.snapshot").Devices {
				got = append(got, device.DeviceID)
			}
			if slices.Equal(got, want) {
				return
			}
		}
	}

	phone := connect("phone", "")
	defer phone.CloseNow()
	first := connect("tab1", "browser")
	defer first.CloseNow()
	sees(phone, "phone", "tab1")
	second := connect("tab2", "browser")
	defer second.CloseNow()
	sees(second, "phone", "tab2")

	// A tab without a row still controls others, and answers commands.
	for _, route := range []struct {
		from, to *websocket.Conn
		target   string
	}{{second, phone, "phone"}, {phone, second, "tab2"}} {
		writeSocketMessage(t, ctx, route.from, playbackSocketClientMessage{
			Type: "playback.command", Protocol: playbackSocketProtocolVersion, Revision: 2,
			CommandID: uuid.NewString(), TargetDeviceID: route.target, Action: "next",
		})
		if got := readSocketMessageType(t, ctx, route.to, "playback.command"); got.TargetDeviceID != route.target {
			t.Fatalf("command reached %q, want %q", got.TargetDeviceID, route.target)
		}
	}

	writeSocketMessage(t, ctx, second, playbackSocketClientMessage{
		Type: "activity.update", Protocol: playbackSocketProtocolVersion, Revision: 3,
		Activity: &playbackActivityReq{DeviceID: "tab2", DeviceName: "tab2", TrackID: "a", Title: "A", IsPlaying: true},
	})
	sees(phone, "phone", "tab2")
	sees(first, "phone", "tab1", "tab2")
}

func dialActivitySocket(
	t *testing.T,
	ctx context.Context,
	serverURL string,
	cookieName string,
	deviceID string,
) *websocket.Conn {
	t.Helper()
	header := http.Header{}
	header.Set("Cookie", (&http.Cookie{Name: cookieName, Value: "valid"}).String())
	url := "ws" + strings.TrimPrefix(serverURL, "http") + "/?device_id=" + deviceID
	conn, response, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		if response != nil {
			t.Fatalf("dial device %s: %v (HTTP %s)", deviceID, err, response.Status)
		}
		t.Fatalf("dial device %s: %v", deviceID, err)
	}
	return conn
}

func readActivitySocketMessage(
	t *testing.T,
	ctx context.Context,
	conn *websocket.Conn,
) playbackSocketServerMessage {
	t.Helper()
	var msg playbackSocketServerMessage
	if err := wsjson.Read(ctx, conn, &msg); err != nil {
		t.Fatalf("read socket message: %v", err)
	}
	return msg
}

func writeSocketMessage(
	t *testing.T,
	ctx context.Context,
	conn *websocket.Conn,
	msg playbackSocketClientMessage,
) {
	t.Helper()
	if err := wsjson.Write(ctx, conn, msg); err != nil {
		t.Fatalf("write socket message %s: %v", msg.Type, err)
	}
}

func readSocketMessageType(
	t *testing.T,
	ctx context.Context,
	conn *websocket.Conn,
	wantType string,
) playbackSocketServerMessage {
	t.Helper()
	for {
		msg := readActivitySocketMessage(t, ctx, conn)
		if msg.Type == wantType {
			return msg
		}
	}
}

func readDeviceSnapshotContaining(
	t *testing.T,
	ctx context.Context,
	conn *websocket.Conn,
	deviceID string,
) playbackSocketServerMessage {
	t.Helper()
	for {
		msg := readSocketMessageType(t, ctx, conn, "devices.snapshot")
		for _, device := range msg.Devices {
			if device.DeviceID == deviceID {
				return msg
			}
		}
	}
}

type activitySocketSessions struct {
	cookieName string
	user       *models.User
}

func (s *activitySocketSessions) CookieName() string { return s.cookieName }

func (s *activitySocketSessions) LookupUser(
	context.Context,
	string,
) (auth.SessionInfo, *models.User, error) {
	return auth.SessionInfo{UserID: s.user.ID, ExpiresAt: time.Now().Add(time.Hour)}, s.user, nil
}

func (s *activitySocketSessions) ClearCookie(http.ResponseWriter) {}

type activitySocketStore struct {
	mu           sync.Mutex
	rows         map[string]activity.Activity
	currentReads int
	recentReads  int
}

func (s *activitySocketStore) Upsert(
	_ context.Context,
	in activity.UpsertInput,
) (*activity.Activity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := activitySocketKey(in.UserID, in.DeviceID)
	volume := 1.0
	muted := false
	if previous, ok := s.rows[key]; ok {
		volume = previous.Volume
		muted = previous.Muted
	}
	if in.Volume != nil {
		volume = *in.Volume
	}
	if in.Muted != nil {
		muted = *in.Muted
	}
	row := activity.Activity{
		UserID:      in.UserID,
		DeviceID:    in.DeviceID,
		DeviceName:  in.DeviceName,
		TrackID:     in.TrackID,
		Title:       in.Title,
		Artist:      in.Artist,
		Album:       in.Album,
		AlbumID:     in.AlbumID,
		CoverURL:    in.CoverURL,
		DurationSec: in.DurationSec,
		PositionSec: in.PositionSec,
		IsPlaying:   in.IsPlaying,
		Volume:      volume,
		Muted:       muted,
		UpdatedAt:   time.Now(),
	}
	s.rows[key] = row
	return &row, nil
}

func (s *activitySocketStore) Current(
	_ context.Context,
	userID uuid.UUID,
	excludeDeviceID string,
	maxAge time.Duration,
) (*activity.Activity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.currentReads++
	cutoff := time.Now().Add(-maxAge)
	var latest *activity.Activity
	for _, row := range s.rows {
		if row.UserID != userID || row.DeviceID == excludeDeviceID || row.UpdatedAt.Before(cutoff) {
			continue
		}
		copy := row
		if latest == nil || copy.UpdatedAt.After(latest.UpdatedAt) {
			latest = &copy
		}
	}
	return latest, nil
}

func (s *activitySocketStore) ListRecent(
	_ context.Context,
	userID uuid.UUID,
	maxAge time.Duration,
) ([]activity.Activity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recentReads++
	cutoff := time.Now().Add(-maxAge)
	out := make([]activity.Activity, 0)
	for _, row := range s.rows {
		if row.UserID == userID && !row.UpdatedAt.Before(cutoff) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *activitySocketStore) Delete(
	_ context.Context,
	userID uuid.UUID,
	deviceID string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, activitySocketKey(userID, deviceID))
	return nil
}

func activitySocketKey(userID uuid.UUID, deviceID string) string {
	return userID.String() + ":" + deviceID
}
