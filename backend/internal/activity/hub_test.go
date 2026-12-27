package activity

import (
	"encoding/json"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

func TestHubScopesAndCoalescesActivityNotifications(t *testing.T) {
	t.Parallel()

	hub := NewHub()
	userA := uuid.New()
	userB := uuid.New()
	a1, cancelA1 := hub.Register(userA, "a1")
	defer cancelA1()
	a2, cancelA2 := hub.Register(userA, "a2")
	defer cancelA2()
	b, cancelB := hub.Register(userB, "b")
	defer cancelB()

	hub.NotifyActivity(userA)
	hub.NotifyActivity(userA)

	assertSignaled(t, a1.ActivityChanges)
	assertSignaled(t, a2.ActivityChanges)
	assertNotSignaled(t, b.ActivityChanges)
	assertNotSignaled(t, a1.ActivityChanges)
}

func TestHubCancelIsIdempotent(t *testing.T) {
	t.Parallel()

	hub := NewHub()
	userID := uuid.New()
	sub, cancel := hub.Register(userID, "phone")
	cancel()
	cancel()
	hub.NotifyActivity(userID)
	assertNotSignaled(t, sub.ActivityChanges)
	assertClosed(t, sub.Done)
}

func TestHubListsOnlyAnnouncedDevices(t *testing.T) {
	t.Parallel()

	hub := NewHub()
	userID := uuid.New()
	legacy, cancelLegacy := hub.Register(userID, "legacy")
	defer cancelLegacy()
	phone, cancelPhone := hub.Register(userID, "phone")
	defer cancelPhone()

	if !hub.Announce(phone, "iPhone", []string{"volume", "playback"}, true, "") {
		t.Fatal("announce phone failed")
	}
	if hub.IsAnnounced(legacy) {
		t.Fatal("legacy connection unexpectedly announced")
	}
	devices := hub.Devices(userID)
	if len(devices) != 1 {
		t.Fatalf("devices = %+v, want one announced device", devices)
	}
	if devices[0].DeviceID != "phone" || devices[0].DeviceName != "iPhone" ||
		!devices[0].ControlEnabled {
		t.Fatalf("unexpected device: %+v", devices[0])
	}
	if got := devices[0].Capabilities; len(got) != 2 || got[0] != "playback" || got[1] != "volume" {
		t.Fatalf("capabilities = %v", got)
	}
}

func TestHubRoutesAndResolvesCommand(t *testing.T) {
	t.Parallel()

	hub := NewHub()
	userID := uuid.New()
	controller, cancelController := hub.Register(userID, "controller")
	defer cancelController()
	target, cancelTarget := hub.Register(userID, "desktop")
	defer cancelTarget()
	hub.Announce(controller, "Phone", []string{"playback"}, true, "")
	hub.Announce(target, "Desktop", []string{"playback"}, true, "")

	command := Command{
		CommandID:          uuid.NewString(),
		TargetDeviceID:     "desktop",
		Action:             "set_playing",
		RequiredCapability: "playback",
		Args:               json.RawMessage(`{"playing":false}`),
	}
	if immediate := hub.RouteCommand(controller, command); immediate != nil {
		t.Fatalf("route returned immediate result: %+v", immediate)
	}
	routed := receiveCommand(t, target.Commands)
	if routed.SourceDeviceID != "controller" || routed.TargetDeviceID != "desktop" ||
		routed.CommandID != command.CommandID {
		t.Fatalf("unexpected routed command: %+v", routed)
	}
	if !hub.ResolveCommand(target, "applied", command.CommandID, "") {
		t.Fatal("resolve command failed")
	}
	result := receiveResult(t, controller.Results)
	if result.Status != "applied" || result.TargetDeviceID != "desktop" {
		t.Fatalf("unexpected result: %+v", result)
	}

	// Retrying a completed command is idempotent and returns the cached result
	// without delivering the command to the target twice.
	cached := hub.RouteCommand(controller, command)
	if cached == nil || cached.Status != "applied" {
		t.Fatalf("cached result = %+v", cached)
	}
	assertNoCommand(t, target.Commands)
}

func TestHubRejectsOfflineUnsupportedAndCrossUserTargets(t *testing.T) {
	t.Parallel()

	hub := NewHub()
	userA := uuid.New()
	userB := uuid.New()
	controller, cancelController := hub.Register(userA, "controller")
	defer cancelController()
	target, cancelTarget := hub.Register(userA, "desktop")
	defer cancelTarget()
	otherUserTarget, cancelOther := hub.Register(userB, "other")
	defer cancelOther()
	hub.Announce(controller, "Phone", []string{"playback"}, true, "")
	hub.Announce(target, "Desktop", []string{"playback"}, true, "")
	hub.Announce(otherUserTarget, "Other", []string{"volume"}, true, "")

	offline := hub.RouteCommand(controller, Command{
		CommandID:      uuid.NewString(),
		TargetDeviceID: "missing",
		Action:         "next",
	})
	if offline == nil || offline.Status != "offline" {
		t.Fatalf("offline result = %+v", offline)
	}

	unsupported := hub.RouteCommand(controller, Command{
		CommandID:          uuid.NewString(),
		TargetDeviceID:     "desktop",
		Action:             "set_volume",
		RequiredCapability: "volume",
	})
	if unsupported == nil || unsupported.Status != "unsupported" {
		t.Fatalf("unsupported result = %+v", unsupported)
	}

	crossUser := hub.RouteCommand(controller, Command{
		CommandID:      uuid.NewString(),
		TargetDeviceID: "other",
		Action:         "next",
	})
	if crossUser == nil || crossUser.Status != "offline" {
		t.Fatalf("cross-user result = %+v", crossUser)
	}
}

func TestHubTimesOutUnacknowledgedCommand(t *testing.T) {
	t.Parallel()

	hub := NewHubWithCommandTimeout(20 * time.Millisecond)
	userID := uuid.New()
	controller, cancelController := hub.Register(userID, "controller")
	defer cancelController()
	target, cancelTarget := hub.Register(userID, "desktop")
	defer cancelTarget()
	hub.Announce(controller, "Phone", []string{"playback"}, true, "")
	hub.Announce(target, "Desktop", []string{"playback"}, true, "")

	commandID := uuid.NewString()
	if immediate := hub.RouteCommand(controller, Command{
		CommandID:          commandID,
		TargetDeviceID:     "desktop",
		Action:             "next",
		RequiredCapability: "playback",
	}); immediate != nil {
		t.Fatalf("route returned immediate result: %+v", immediate)
	}
	receiveCommand(t, target.Commands)
	result := receiveResult(t, controller.Results)
	if result.CommandID != commandID || result.Status != "timeout" {
		t.Fatalf("timeout result = %+v", result)
	}
}

func assertSignaled(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	default:
		t.Fatal("expected notification")
	}
}

func assertNotSignaled(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
		t.Fatal("unexpected notification")
	default:
	}
}

func assertClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	default:
		t.Fatal("expected closed channel")
	}
}

func receiveCommand(t *testing.T, ch <-chan Command) Command {
	t.Helper()
	select {
	case command := <-ch:
		return command
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for command")
		return Command{}
	}
}

func assertNoCommand(t *testing.T, ch <-chan Command) {
	t.Helper()
	select {
	case command := <-ch:
		t.Fatalf("unexpected command: %+v", command)
	default:
	}
}

func receiveResult(t *testing.T, ch <-chan CommandResult) CommandResult {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for result")
		return CommandResult{}
	}
}

func TestQueueSnapshotsBelongToUserAndConnection(t *testing.T) {
	h := NewHub()
	user := uuid.New()
	old, cancelOld := h.Register(user, "desktop")
	h.Announce(old, "Desktop", []string{"queue"}, true, "")
	queue := json.RawMessage(`{"revision":"v1"}`)
	if !h.UpdateQueue(old, queue) {
		t.Fatal("queue update failed")
	}
	queue[0] = 'x'
	devices := h.Devices(user)
	if string(devices[0].Queue) != `{"revision":"v1"}` {
		t.Fatal("queue was not copied")
	}
	devices[0].Queue[0] = 'x'
	if string(h.Devices(user)[0].Queue) != `{"revision":"v1"}` {
		t.Fatal("snapshot mutated hub queue")
	}
	if len(h.Devices(uuid.New())) != 0 {
		t.Fatal("queue leaked to another user")
	}
	replacement, cancelReplacement := h.Register(user, "desktop")
	defer cancelReplacement()
	assertClosed(t, old.Done)
	cancelOld()
	if !h.Announce(replacement, "Desktop", []string{"queue"}, true, "") {
		t.Fatal("cancelling the old subscription removed its replacement")
	}
	if h.UpdateQueue(old, json.RawMessage(`{}`)) {
		t.Fatal("stale connection updated queue")
	}
	if len(h.Devices(user)[0].Queue) != 0 {
		t.Fatal("reconnect retained stale queue")
	}
	cancelReplacement()
	if len(h.Devices(user)) != 0 {
		t.Fatal("disconnected device retained")
	}
}

func TestHubDevicesForOmitsOnlyKnownQueues(t *testing.T) {
	h, user := NewHub(), uuid.New()
	phone, cancel := h.Register(user, "phone")
	defer cancel()
	desktop, disconnect := h.Register(user, "desktop")
	defer disconnect()
	queue := json.RawMessage(`{"revision":"one"}`)
	for _, sub := range []*Subscription{phone, desktop} {
		h.Announce(sub, sub.DeviceID, []string{"queue"}, true, "")
		h.UpdateQueue(sub, queue)
	}

	legacy := h.DevicesFor(phone, nil)
	if len(legacy) != 2 || !slices.Equal(legacy[0].Queue, queue) || legacy[0].QueueOmitted ||
		legacy[1].Queue != nil || !legacy[1].HasQueue() {
		t.Fatalf("legacy snapshot: %+v", legacy)
	}
	legacy[0].Queue[0] = 'x'
	legacy[0].Capabilities[0] = "changed"
	if d := h.DevicesFor(phone, nil)[0]; !slices.Equal(d.Queue, queue) || d.Capabilities[0] != "queue" {
		t.Fatalf("snapshot mutated hub state: %+v", d)
	}

	seen := map[string]uint64{"desktop": legacy[0].QueueVersion}
	if d := h.DevicesFor(phone, seen)[0]; d.Queue != nil || !d.HasQueue() {
		t.Fatalf("unchanged queue: %+v", d)
	}
	h.UpdateQueue(desktop, nil)
	if d := h.DevicesFor(phone, seen)[0]; d.HasQueue() {
		t.Fatalf("cleared queue: %+v", d)
	}
	disconnect()
	if devices := h.DevicesFor(phone, seen); len(devices) != 1 || devices[0].DeviceID != "phone" {
		t.Fatalf("disconnected desktop: %+v", devices)
	}
	replacement, stop := h.Register(user, "desktop")
	defer stop()
	h.Announce(replacement, "desktop", nil, true, "")
	h.UpdateQueue(replacement, queue)
	if d := h.DevicesFor(phone, seen)[0]; d.QueueOmitted || !slices.Equal(d.Queue, queue) {
		t.Fatalf("republished queue after reconnect: %+v", d)
	}
}

func TestCompletedCommandsExpireInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHub()
		user := uuid.New()
		controller, cancel := h.Register(user, "controller")
		defer cancel()
		target, disconnect := h.Register(user, "target")
		defer disconnect()
		h.Announce(controller, "Controller", nil, true, "")
		h.Announce(target, "Target", nil, true, "")
		first := Command{CommandID: "one", TargetDeviceID: "target", Action: "next"}
		second := Command{CommandID: "two", TargetDeviceID: "target", Action: "next"}
		complete := func(cmd Command) {
			t.Helper()
			if result := h.RouteCommand(controller, cmd); result != nil {
				t.Fatalf("route: %+v", result)
			}
			receiveCommand(t, target.Commands)
			if !h.ResolveCommand(target, "applied", cmd.CommandID, "") {
				t.Fatal("resolve")
			}
			receiveResult(t, controller.Results)
		}
		complete(first)
		time.Sleep(completedCommandTTL / 2)
		complete(second)
		time.Sleep(completedCommandTTL / 2)
		complete(first)
		if got := h.RouteCommand(controller, second); got == nil || got.Status != "applied" {
			t.Fatalf("lost unexpired result: %+v", got)
		}
		time.Sleep(completedCommandTTL / 2)
		complete(second)
		if got := h.RouteCommand(controller, first); got == nil || got.Status != "applied" {
			t.Fatalf("lost reused ID: %+v", got)
		}
	})
}

func BenchmarkHubRetry(b *testing.B) {
	h := NewHub()
	user := uuid.New()
	source, cancel := h.Register(user, "source")
	defer cancel()
	target, disconnect := h.Register(user, "target")
	defer disconnect()
	h.Announce(source, "source", nil, true, "")
	h.Announce(target, "target", nil, true, "")
	var cmd Command
	for range 2000 {
		cmd = Command{CommandID: uuid.NewString(), TargetDeviceID: "target", Action: "next"}
		h.RouteCommand(source, cmd)
		<-target.Commands
		h.ResolveCommand(target, "applied", cmd.CommandID, "")
		<-source.Results
	}
	b.ReportAllocs()
	for b.Loop() {
		if h.RouteCommand(source, cmd) == nil {
			b.Fatal("retry wasn't cached")
		}
	}
}

func TestHubDeviceSnapshotIsolationAndOrdering(t *testing.T) {
	h := NewHub()
	user := uuid.New()
	caps := []string{" volume ", "playback", "", "playback"}
	for _, id := range []string{"b", "c", "a"} {
		sub, disconnect := h.Register(user, id)
		defer disconnect()
		name := "Phone"
		if id == "c" {
			name = "Desktop"
		}
		h.Announce(sub, name, caps, true, "")
	}
	caps[0] = "changed"
	devices := h.Devices(user)
	for i, want := range []string{"c", "a", "b"} {
		if devices[i].DeviceID != want || !slices.Equal(devices[i].Capabilities, []string{"playback", "volume"}) {
			t.Fatalf("device %d: %+v", i, devices[i])
		}
	}
	devices[0].Capabilities[0] = "changed"
	if h.Devices(user)[0].Capabilities[0] != "playback" {
		t.Fatal("device capabilities leaked across snapshots")
	}
}

func TestHubDevicesDuringUpdates(t *testing.T) {
	h := NewHub()
	user := uuid.New()
	sub, cancel := h.Register(user, "desktop")
	defer cancel()
	observer, disconnect := h.Register(user, "observer")
	defer disconnect()
	publish := func(name string) {
		h.Announce(sub, name, []string{"queue", name}, true, "")
		h.UpdateQueue(sub, json.RawMessage(`["`+name+`"]`))
	}
	publish("a")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 250 {
			publish("b")
			publish("a")
		}
	}()
	defer func() { <-done }()
	for range 500 {
		d := h.Devices(user)[0]
		if !slices.Equal(d.Capabilities, []string{d.DeviceName, "queue"}) {
			t.Fatalf("inconsistent announcement: %+v", d)
		}
		// Queue updates are independent of announcements.
		if q := string(d.Queue); q != `["a"]` && q != `["b"]` {
			t.Fatalf("partial queue: %s", q)
		}
		delta := h.DevicesFor(observer, map[string]uint64{d.DeviceID: d.QueueVersion})[0]
		if !delta.HasQueue() || delta.QueueOmitted != (delta.QueueVersion == d.QueueVersion) {
			t.Fatalf("queue and version disagree: %+v after %+v", delta, d)
		}
	}
}

func TestHubDisconnectFailsOnlyThisUsersPendingCommands(t *testing.T) {
	h := NewHub()
	setup := func() (*Subscription, *Subscription, func()) {
		user := uuid.New()
		src, cancel := h.Register(user, "source")
		t.Cleanup(cancel)
		target, disconnect := h.Register(user, "target")
		t.Cleanup(disconnect)
		h.Announce(src, "source", nil, true, "")
		h.Announce(target, "target", nil, true, "")
		if got := h.RouteCommand(src, Command{CommandID: "cmd", TargetDeviceID: "target", Action: "next"}); got != nil {
			t.Fatalf("route: %+v", got)
		}
		receiveCommand(t, target.Commands)
		return src, target, disconnect
	}
	a, _, disconnect := setup()
	b, target, _ := setup()
	disconnect()
	if got := receiveResult(t, a.Results); got.Status != "offline" {
		t.Fatalf("disconnected command: %+v", got)
	}
	if !h.ResolveCommand(target, "applied", "cmd", "") {
		t.Fatal("other user's command lost")
	}
	if got := receiveResult(t, b.Results); got.Status != "applied" {
		t.Fatalf("other user's command: %+v", got)
	}
}
