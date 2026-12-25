package activity

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	defaultCommandTimeout = 10 * time.Second
	completedCommandTTL   = 2 * time.Minute
	eventBufferSize       = 32
)

var (
	ErrSourceNotRegistered = errors.New("source device is not registered")
	ErrTargetOffline       = errors.New("target device is offline")
	ErrTargetBusy          = errors.New("target device is busy")
	ErrTargetUnsupported   = errors.New("target does not support this command")
	ErrDuplicateCommand    = errors.New("command is already pending")
)

type Device struct {
	Queue json.RawMessage
	// QueueVersion changes with Queue and is never reused by another queue.
	QueueVersion   uint64
	DeviceID       string
	DeviceName     string
	Capabilities   []string
	ControlEnabled bool
	ConnectedAt    time.Time
}

type Command struct {
	CommandID          string
	SourceDeviceID     string
	TargetDeviceID     string
	Action             string
	RequiredCapability string
	Args               json.RawMessage
}

type CommandResult struct {
	CommandID      string
	SourceDeviceID string
	TargetDeviceID string
	Status         string
	Error          string
}

type Subscription struct {
	UserID     uuid.UUID
	DeviceID   string
	Connection uint64

	ActivityChanges chan struct{}
	DeviceChanges   chan struct{}
	Commands        chan Command
	Results         chan CommandResult
	Done            chan struct{}

	once         sync.Once
	freeDeviceID string
}

// FreeDeviceID is an unused device ID to reconnect with when this connection
// ended because another page of the same browser is the device. Empty otherwise.
func (s *Subscription) FreeDeviceID() string {
	select {
	case <-s.Done:
		return s.freeDeviceID
	default:
		return ""
	}
}

type pendingCommand struct {
	command Command
	timer   *time.Timer
}

type commandKey struct {
	userID    uuid.UUID
	commandID string
}

type commandExpiry struct {
	key       commandKey
	expiresAt time.Time
}

type deviceConnection struct {
	queue        json.RawMessage
	queueVersion uint64
	pageID       string
	subscription *Subscription
	announced    bool
	deviceName   string
	capabilities []string
	control      bool
	connectedAt  time.Time
}

// Hub owns online device presence and routes ephemeral playback commands.
// Playback state remains authoritative in PostgreSQL; commands are deliberately
// not queued for offline devices because replaying stale transport controls is
// more surprising than returning an immediate offline result.
type Hub struct {
	mu             sync.Mutex
	nextConnection uint64
	queueVersion   uint64
	connections    map[uuid.UUID]map[string]*deviceConnection
	snapshots      map[uuid.UUID]*playbackSnapshot
	pending        map[commandKey]*pendingCommand
	completed      map[commandKey]CommandResult
	expirations    []commandExpiry
	commandTimeout time.Duration
}

func NewHub() *Hub {
	return NewHubWithCommandTimeout(defaultCommandTimeout)
}

func NewHubWithCommandTimeout(timeout time.Duration) *Hub {
	if timeout <= 0 {
		timeout = defaultCommandTimeout
	}
	return &Hub{
		connections:    make(map[uuid.UUID]map[string]*deviceConnection),
		snapshots:      make(map[uuid.UUID]*playbackSnapshot),
		pending:        make(map[commandKey]*pendingCommand),
		completed:      make(map[commandKey]CommandResult),
		commandTimeout: timeout,
	}
}

// Register connects a device, replacing the connection it had before.
func (h *Hub) Register(userID uuid.UUID, deviceID string) (*Subscription, func()) {
	return h.RegisterPage(userID, deviceID, "")
}

// RegisterPage is Register for browser tabs, which share one stored device ID.
// pageID names the page: the same page reconnecting replaces its connection,
// but a second page does not displace the first. It gets a subscription that is
// already done, with a FreeDeviceID to use instead.
func (h *Hub) RegisterPage(userID uuid.UUID, deviceID, pageID string) (*Subscription, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()

	deviceID = strings.TrimSpace(deviceID)
	h.nextConnection++
	sub := &Subscription{
		UserID:          userID,
		DeviceID:        deviceID,
		Connection:      h.nextConnection,
		ActivityChanges: make(chan struct{}, 1),
		DeviceChanges:   make(chan struct{}, 1),
		Commands:        make(chan Command, eventBufferSize),
		Results:         make(chan CommandResult, eventBufferSize),
		Done:            make(chan struct{}),
	}

	if h.connections[userID] == nil {
		h.connections[userID] = make(map[string]*deviceConnection)
		h.snapshots[userID] = &playbackSnapshot{}
	}
	if previous := h.connections[userID][deviceID]; previous != nil {
		if previous.pageID != "" && previous.pageID != pageID {
			if pageID != "" {
				sub.freeDeviceID = h.freeDeviceIDLocked(userID, deviceID)
				sub.once.Do(func() { close(sub.Done) })
				return sub, func() {}
			}
			// The newcomer predates page IDs and would come straight back if it
			// were turned away, so the page that can take another ID moves.
			previous.subscription.freeDeviceID = h.freeDeviceIDLocked(userID, deviceID)
		}
		previous.subscription.once.Do(func() { close(previous.subscription.Done) })
		h.failPendingForTargetLocked(userID, deviceID, "offline", "target connection replaced")
	}
	h.connections[userID][deviceID] = &deviceConnection{
		pageID:       pageID,
		subscription: sub,
		connectedAt:  time.Now(),
	}
	h.signalDevicesLocked(userID)

	var once sync.Once
	cancel := func() {
		once.Do(func() { h.unregister(sub) })
	}
	return sub, cancel
}

// freeDeviceIDLocked numbers a browser's further tabs, so the IDs in use (and
// their playback_activity rows) stay as few as the tabs open at once.
func (h *Hub) freeDeviceIDLocked(userID uuid.UUID, deviceID string) string {
	base, _, _ := strings.Cut(deviceID, "~")
	for n := 2; ; n++ {
		if id := fmt.Sprintf("%s~%d", base, n); h.connections[userID][id] == nil {
			return id
		}
	}
}

func (h *Hub) unregister(sub *Subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()

	devices := h.connections[sub.UserID]
	current := devices[sub.DeviceID]
	if current == nil || current.subscription.Connection != sub.Connection {
		sub.once.Do(func() { close(sub.Done) })
		return
	}
	delete(devices, sub.DeviceID)
	if len(devices) == 0 {
		delete(h.connections, sub.UserID)
		delete(h.snapshots, sub.UserID)
	}
	sub.once.Do(func() { close(sub.Done) })
	h.failPendingForTargetLocked(sub.UserID, sub.DeviceID, "offline", "target device disconnected")
	h.signalDevicesLocked(sub.UserID)
}

func (h *Hub) Announce(
	sub *Subscription,
	deviceName string,
	capabilities []string,
	controlEnabled bool,
) bool {
	// Publish a new immutable slice so readers can copy it after unlocking.
	caps := make([]string, 0, len(capabilities))
	for _, capability := range capabilities {
		if c := strings.TrimSpace(capability); c != "" {
			caps = append(caps, c)
		}
	}
	slices.Sort(caps)
	caps = slices.Compact(caps)

	h.mu.Lock()
	defer h.mu.Unlock()

	connection := h.currentConnectionLocked(sub)
	if connection == nil {
		return false
	}
	connection.announced = true
	connection.deviceName = strings.TrimSpace(deviceName)
	connection.capabilities = caps
	connection.control = controlEnabled
	h.signalDevicesLocked(sub.UserID)
	return true
}

// UpdateQueue stores only the current connection's ephemeral queue snapshot.
// Reconnecting devices must republish it; queues are never restored from an old session.
func (h *Hub) UpdateQueue(sub *Subscription, queue json.RawMessage) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	connection := h.currentConnectionLocked(sub)
	if connection == nil {
		return false
	}
	if !bytes.Equal(connection.queue, queue) {
		connection.queue = append(json.RawMessage(nil), queue...)
		h.queueVersion++
		connection.queueVersion = h.queueVersion
	}
	h.signalDevicesLocked(sub.UserID)
	return true
}

func (h *Hub) IsAnnounced(sub *Subscription) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	connection := h.currentConnectionLocked(sub)
	return connection != nil && connection.announced
}

func (h *Hub) Devices(userID uuid.UUID) []Device {
	h.mu.Lock()
	connections := h.connections[userID]
	out := make([]Device, 0, len(connections))
	for deviceID, connection := range connections {
		if !connection.announced {
			continue
		}
		out = append(out, Device{
			DeviceID:       deviceID,
			DeviceName:     connection.deviceName,
			Capabilities:   connection.capabilities,
			ControlEnabled: connection.control,
			ConnectedAt:    connection.connectedAt,
			Queue:          connection.queue,
			QueueVersion:   connection.queueVersion,
		})
	}
	h.mu.Unlock()

	// Queue and capabilities are replaced, never modified in place.
	// Keep copying large queues and sorting outside the shared lock.
	for i := range out {
		out[i].Queue = slices.Clone(out[i].Queue)
		out[i].Capabilities = slices.Clone(out[i].Capabilities)
	}
	slices.SortFunc(out, func(a, b Device) int {
		if n := cmp.Compare(a.DeviceName, b.DeviceName); n != 0 {
			return n
		}
		return cmp.Compare(a.DeviceID, b.DeviceID)
	})
	return out
}

func (h *Hub) NotifyActivity(userID uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if snapshot := h.snapshots[userID]; snapshot != nil {
		snapshot.invalidate()
	}
	for _, connection := range h.connections[userID] {
		signal(connection.subscription.ActivityChanges)
		if connection.announced {
			signal(connection.subscription.DeviceChanges)
		}
	}
}

// RecentActivity shares one durable snapshot between a user's socket writers.
// Its lifetime is bounded by their connections; mutations invalidate it before
// notifications, and its short TTL also allows changes from other processes.
// The returned rows are shared and must be treated as read-only.
func (h *Hub) RecentActivity(ctx context.Context, userID uuid.UUID, load func() ([]Activity, error)) ([]Activity, error) {
	h.mu.Lock()
	snapshot := h.snapshots[userID]
	h.mu.Unlock()
	if snapshot == nil {
		return load()
	}
	return snapshot.get(ctx, load)
}

// RouteCommand either queues a command for its online target or returns an
// immediate result that the caller should send back to the source device.
// A nil result means the command is pending target acknowledgement.
func (h *Hub) RouteCommand(sub *Subscription, command Command) *CommandResult {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := time.Now()
	h.pruneCompletedLocked(now)
	command.SourceDeviceID = sub.DeviceID
	key := commandKey{sub.UserID, command.CommandID}

	if completed, ok := h.completed[key]; ok {
		if completed.SourceDeviceID != sub.DeviceID ||
			completed.TargetDeviceID != command.TargetDeviceID {
			return immediateResult(command, "rejected", "command_id already used")
		}
		return &completed
	}
	if pending, ok := h.pending[key]; ok {
		if pending.command.SourceDeviceID != sub.DeviceID ||
			pending.command.TargetDeviceID != command.TargetDeviceID ||
			pending.command.Action != command.Action {
			return immediateResult(command, "rejected", "command_id already used")
		}
		return immediateResult(command, "pending", ErrDuplicateCommand.Error())
	}
	source := h.currentConnectionLocked(sub)
	if source == nil || !source.announced {
		return immediateResult(command, "rejected", ErrSourceNotRegistered.Error())
	}
	target := h.connections[sub.UserID][command.TargetDeviceID]
	if target == nil || !target.announced {
		return immediateResult(command, "offline", ErrTargetOffline.Error())
	}
	if !target.control {
		return immediateResult(command, "rejected", "target device has remote control disabled")
	}
	if command.RequiredCapability != "" {
		if !slices.Contains(target.capabilities, command.RequiredCapability) {
			return immediateResult(command, "unsupported", ErrTargetUnsupported.Error())
		}
	}

	select {
	case target.subscription.Commands <- command:
		pending := &pendingCommand{command: command}
		pending.timer = time.AfterFunc(h.commandTimeout, func() {
			h.timeoutCommand(sub.UserID, command.CommandID, pending)
		})
		h.pending[key] = pending
		return nil
	default:
		return immediateResult(command, "busy", ErrTargetBusy.Error())
	}
}

func (h *Hub) SendResult(sub *Subscription, result CommandResult) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	connection := h.currentConnectionLocked(sub)
	if connection == nil {
		return false
	}
	return sendResult(connection.subscription, result)
}

func (h *Hub) ResolveCommand(sub *Subscription, status, commandID, errorMessage string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	key := commandKey{sub.UserID, commandID}
	pending := h.pending[key]
	if pending == nil || pending.command.TargetDeviceID != sub.DeviceID {
		return false
	}
	if current := h.currentConnectionLocked(sub); current == nil {
		return false
	}
	pending.timer.Stop()
	delete(h.pending, key)
	result := CommandResult{
		CommandID:      pending.command.CommandID,
		SourceDeviceID: pending.command.SourceDeviceID,
		TargetDeviceID: pending.command.TargetDeviceID,
		Status:         status,
		Error:          strings.TrimSpace(errorMessage),
	}
	h.recordCompletedLocked(key, result)
	return h.sendResultToSourceLocked(sub.UserID, result)
}

func (h *Hub) currentConnectionLocked(sub *Subscription) *deviceConnection {
	connection := h.connections[sub.UserID][sub.DeviceID]
	if connection == nil || connection.subscription.Connection != sub.Connection {
		return nil
	}
	return connection
}

func (h *Hub) timeoutCommand(userID uuid.UUID, commandID string, expected *pendingCommand) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := commandKey{userID, commandID}
	pending := h.pending[key]
	if pending == nil || pending != expected {
		return
	}
	delete(h.pending, key)
	result := *immediateResult(pending.command, "timeout", "target did not acknowledge command")
	h.recordCompletedLocked(key, result)
	h.sendResultToSourceLocked(userID, result)
}

func (h *Hub) failPendingForTargetLocked(userID uuid.UUID, deviceID, status, message string) {
	for key, pending := range h.pending {
		if pending.command.TargetDeviceID != deviceID || key.userID != userID {
			continue
		}
		pending.timer.Stop()
		delete(h.pending, key)
		result := *immediateResult(pending.command, status, message)
		h.recordCompletedLocked(key, result)
		h.sendResultToSourceLocked(userID, result)
	}
}

func (h *Hub) sendResultToSourceLocked(userID uuid.UUID, result CommandResult) bool {
	source := h.connections[userID][result.SourceDeviceID]
	if source == nil {
		return false
	}
	return sendResult(source.subscription, result)
}

func (h *Hub) signalDevicesLocked(userID uuid.UUID) {
	for _, connection := range h.connections[userID] {
		if connection.announced {
			signal(connection.subscription.DeviceChanges)
		}
	}
}

// All completions share a TTL and are recorded under mu, so they expire
// in insertion order. A key cannot be reused until its old result expires.
func (h *Hub) recordCompletedLocked(key commandKey, result CommandResult) {
	now := time.Now()
	h.pruneCompletedLocked(now)
	h.completed[key] = result
	h.expirations = append(h.expirations, commandExpiry{key: key, expiresAt: now.Add(completedCommandTTL)})
}

func (h *Hub) pruneCompletedLocked(now time.Time) {
	for len(h.expirations) > 0 && !h.expirations[0].expiresAt.After(now) {
		delete(h.completed, h.expirations[0].key)
		h.expirations[0] = commandExpiry{}
		h.expirations = h.expirations[1:]
	}
}

func immediateResult(command Command, status, message string) *CommandResult {
	return &CommandResult{
		CommandID:      command.CommandID,
		SourceDeviceID: command.SourceDeviceID,
		TargetDeviceID: command.TargetDeviceID,
		Status:         status,
		Error:          message,
	}
}

func sendResult(sub *Subscription, result CommandResult) bool {
	select {
	case sub.Results <- result:
		return true
	default:
		return false
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
