// @vitest-environment jsdom
import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, setBaseUrl, type TrackListItem } from "../src/api";
import { usePlaybackActivityPublisher, usePlaybackRemoteSession } from "../src/player/activity-sync";
import { remotePlayerState, useRemotePlaybackCommands } from "../src/player/remote-control";
import type { PlayerControls, PlayerState } from "../src/player/player-core";
import type { AudioAdapter, AudioAdapterEvent } from "../src/player/audio-adapter";

class Socket {
  static OPEN = 1;
  static instances: Socket[] = [];
  readyState = 0;
  onopen = () => {};
  onclose = (_event: { code: number; reason: string }) => {};
  onmessage = (_event: { data: string }) => {};
  sent: Array<Record<string, unknown>> = [];
  constructor(readonly url: string) { Socket.instances.push(this); }
  send(data: string) { this.sent.push(JSON.parse(data)); }
  close(code = 1000, reason = "") { this.readyState = 3; this.onclose({ code, reason }); }
  open() { this.readyState = 1; this.onopen(); }
  receive(message: object) { this.onmessage({ data: JSON.stringify({ protocol: 1, ...message }) }); }
  queue() {
    const update = this.sent.findLast((message) => message.type === "activity.update");
    return update?.queue as { revision: string; tracks: TrackListItem[]; index: number; offset: number; total: number; shuffle: boolean; repeat: "all" };
  }
}
const tracks = Array.from({ length: 120 }, (_, i) => ({ id: `t${i}`, title: `Track ${i}`, duration_ms: 1000 }));
const state: PlayerState = {
  queue: tracks, current: tracks[70], index: 70, isPlaying: true,
  volume: 0.5, muted: false, shuffle: false, repeat: "off", playbackError: null,
};
const storage = { getItem: vi.fn().mockResolvedValue("local"), setItem: vi.fn(), removeItem: vi.fn() };
const time = { currentTime: 0, duration: 1 };

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  setBaseUrl("");
  Socket.instances = [];
});

async function setup(adapter?: Pick<AudioAdapter, "on" | "currentTime" | "duration">) {
  vi.stubGlobal("WebSocket", Socket);
  setBaseUrl("https://lumen.test");
  vi.spyOn(api, "upsertPlaybackActivity").mockResolvedValue(undefined as never);
  vi.spyOn(api, "clearPlaybackActivity").mockResolvedValue(undefined as never);
  const controls = Object.fromEntries([
    "play", "resume", "pause", "toggle", "next", "prev", "jumpTo", "seek",
    "setVolume", "setMuted", "toggleMute", "setShuffle", "toggleShuffle", "setRepeat", "cycleRepeat",
  ].map((key) => [key, vi.fn()])) as unknown as PlayerControls;
  const hook = renderHook((s: PlayerState) => {
    usePlaybackActivityPublisher({ state: s, time, storage, deviceName: "Test", controls, adapter });
    return usePlaybackRemoteSession();
  }, { initialProps: state });
  await act(async () => {});
  const socket = Socket.instances[0];
  act(() => socket.open());
  return { ...hook, socket, controls };
}

function liveClock() {
  const listeners = new Map<AudioAdapterEvent, () => void>();
  const clock = { currentTime: 45, duration: 300 };
  const adapter = {
    currentTime: () => clock.currentTime,
    duration: () => clock.duration,
    on(event: AudioAdapterEvent, listener: () => void) {
      listeners.set(event, listener);
      return () => { listeners.delete(event); };
    },
  };
  return { clock, adapter, emit: (event: AudioAdapterEvent) => listeners.get(event)?.() };
}

it("coalesces a volume drag while publishing track changes immediately", async () => {
  vi.useFakeTimers();
  const { rerender, socket } = await setup();
  socket.sent = [];
  for (const volume of [0.1, 0.2, 0.3]) {
    rerender({ ...state, volume });
    act(() => vi.advanceTimersByTime(50));
  }
  expect(socket.sent).toHaveLength(0);
  act(() => vi.advanceTimersByTime(150));
  expect(socket.sent).toHaveLength(1);
  expect(socket.sent[0]).toMatchObject({ activity: { volume: 0.3 } });
  rerender({ ...state, volume: 0.3, current: tracks[71], index: 71 });
  expect(socket.sent).toHaveLength(2);
});

it("does not connect until playback activity is enabled", async () => {
  vi.stubGlobal("WebSocket", Socket);
  const { rerender } = renderHook((enabled: boolean) => usePlaybackActivityPublisher({ state, time, storage, deviceName: "Test", enabled }), { initialProps: false });
  await act(async () => {});
  expect(Socket.instances).toHaveLength(0);
  rerender(true);
  await act(async () => {});
  expect(Socket.instances).toHaveLength(1);
  rerender(false);
  expect(Socket.instances[0].readyState).toBe(3);
});

it("publishes live audio time while the source UI clock is frozen, including reconnect", async () => {
  const { adapter, clock } = liveClock();
  const { socket } = await setup(adapter);
  expect(socket.sent.at(-1)).toMatchObject({ activity: { position_sec: 45, duration_sec: 300 } });
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  act(() => socket.close());
  clock.currentTime = 65;
  act(() => vi.advanceTimersByTime(1000));
  const reconnected = Socket.instances[1];
  act(() => reconnected.open());
  expect(reconnected.sent.at(-1)).toMatchObject({ activity: { position_sec: 65 }, queue: socket.queue() });
});

it("publishes a completed seek before the UI has committed its new time", async () => {
  const { adapter, clock, emit } = liveClock();
  const { socket } = await setup(adapter);
  clock.currentTime = 120;
  act(() => emit("seeked"));
  expect(socket.sent.at(-1)).toMatchObject({ activity: { position_sec: 120, duration_sec: 300 } });
  clock.currentTime = 12;
  act(() => emit("seeked"));
  expect(socket.sent.at(-1)).toMatchObject({ activity: { position_sec: 12 } });
});

it("samples each heartbeat independently of paused rendering", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  const { adapter, clock } = liveClock();
  const { socket } = await setup(adapter);
  for (const seconds of [55, 65, 75]) {
    clock.currentTime = seconds;
    act(() => vi.advanceTimersByTime(10_000));
    expect(socket.sent.at(-1)).toMatchObject({ activity: { position_sec: seconds } });
    expect(socket.sent.at(-1)).not.toHaveProperty("queue");
  }
});

it("publishes actual queue order and advances the window immediately, including while paused", async () => {
  const { socket, rerender } = await setup();
  const original = socket.queue();
  expect(original).toMatchObject({ index: 24, offset: 46, total: 120, shuffle: false, repeat: "off" });
  expect(original.tracks).toHaveLength(50);
  expect(original.tracks[24].id).toBe("t70");
  rerender({ ...state, index: 71, current: tracks[71], isPlaying: false });
  expect(socket.queue()).toMatchObject({ index: 24, offset: 47, revision: original.revision });
  const shuffled = [...tracks].reverse();
  rerender({ ...state, queue: shuffled, index: 49, current: shuffled[49], shuffle: true, repeat: "all", isPlaying: false });
  expect(socket.queue().revision).not.toBe(original.revision);
  expect(socket.queue()).toMatchObject({ shuffle: true, repeat: "all" });
  expect(socket.queue().tracks[24].id).toBe("t70");
  rerender({ ...state, queue: [], current: null, index: 0, isPlaying: false });
  expect(socket.sent.at(-1)?.type).toBe("activity.clear");
});

it("starts the received station unshuffled and rejects bad continuations before playback", async () => {
  const { socket, controls } = await setup();
  const queue = tracks.slice(0, 2);
  const command = {
    type: "playback.command", source_device_id: "phone", target_device_id: "local", action: "play_track",
    args: { track: tracks[1], queue, radio: { seed: "tidal:9", next_page: 2, station: "8e92dcd7-f5d9-4ad6-a793-82706bc2470a" } },
  };
  await act(async () => socket.receive({ ...command, command_id: "radio" }));
  expect(controls.play).toHaveBeenCalledExactlyOnceWith(tracks[1], queue, {
    shuffle: false, radio: { seed: "tidal:9", nextPage: 2, station: "8e92dcd7-f5d9-4ad6-a793-82706bc2470a" },
  });
  expect(socket.sent.at(-1)).toMatchObject({ status: "applied" });
  await act(async () => socket.receive({
    ...command, command_id: "bad-radio",
    args: { ...command.args, radio: { seed: "tidal:9", next_page: -1 } },
  }));
  expect(socket.sent.at(-1)).toMatchObject({ status: "rejected" });
  expect(controls.play).toHaveBeenCalledOnce();
});

it("reports rejected remote plays and preserves the result on duplicate delivery", async () => {
  const { socket, controls } = await setup();
  vi.mocked(controls.play).mockReturnValue(false);
  const command = {
    type: "playback.command", command_id: "offline-play", source_device_id: "phone",
    target_device_id: "local", action: "play_track",
    args: { track: tracks[0], queue: tracks.slice(0, 2) },
  };
  await act(async () => socket.receive(command));
  expect(controls.play).toHaveBeenCalledExactlyOnceWith(tracks[0], tracks.slice(0, 2));
  expect(socket.sent.at(-1)).toMatchObject({
    type: "playback.command_result", command_id: "offline-play",
    status: "rejected", error: "track is not available for local playback",
  });
  await act(async () => socket.receive(command));
  expect(controls.play).toHaveBeenCalledOnce();
  expect(socket.sent.at(-1)).toMatchObject({ status: "rejected" });

  vi.mocked(controls.play).mockReturnValue(undefined);
  await act(async () => socket.receive({ ...command, command_id: "online-play" }));
  expect(socket.sent.at(-1)).toMatchObject({ status: "applied" });
});

it("applies queue jumps by absolute index and rejects stale queue revisions", async () => {
  const { socket, controls, rerender } = await setup();
  const revision = socket.queue().revision;
  const command = {
    type: "playback.command", command_id: "jump-1", source_device_id: "phone",
    target_device_id: "local", action: "jump_to",
    args: { index: 71, track_id: "t71", queue_revision: revision },
  };
  await act(async () => socket.receive(command));
  expect(controls.jumpTo).toHaveBeenCalledExactlyOnceWith(71);
  expect(socket.sent.at(-1)).toMatchObject({ type: "playback.command_result", status: "applied" });
  await act(async () => socket.receive(command));
  expect(controls.jumpTo).toHaveBeenCalledOnce();
  rerender({ ...state, queue: [...tracks].reverse(), index: 49 });
  await act(async () => socket.receive({ ...command, command_id: "jump-2" }));
  expect(socket.sent.at(-1)).toMatchObject({ status: "rejected" });
  expect(controls.jumpTo).toHaveBeenCalledOnce();
  expect(controls.play).not.toHaveBeenCalled();
});

it("adopts queues from device snapshots and reconciles shuffle and repeat", async () => {
  const { socket, result } = await setup();
  expect(result.current.devicesReady).toBe(false);
  const queue = { ...socket.queue(), shuffle: true, repeat: "all" as const };
  const activity = {
    device_id: "desktop", device_name: "Desktop", track_id: "t70", title: "Track 70",
    position_sec: 0, is_playing: true, updated_at: new Date().toISOString(),
  };
  act(() => socket.receive({ type: "devices.snapshot", devices: [{
    device_id: "desktop", device_name: "Desktop", online: true, control_enabled: true,
    capabilities: ["queue"], connected_at: "", activity, queue,
  }] }));
  expect(result.current.devicesReady).toBe(true);
  const device = result.current.devices[0];
  expect(device.queue).toEqual(queue);
  const { result: remote } = renderHook(() => useRemotePlaybackCommands({
    targetDeviceId: device.deviceId, sourceDeviceId: "local", targetActivity: device.activity,
    targetQueue: device.queue, initialState: { volume: 0.5, muted: false, shuffle: false, repeat: "off" },
  }));
  expect(remote.current.controlled).toMatchObject({ shuffle: true, repeat: "all" });
  expect(remotePlayerState(device, remote.current.controlled)).toMatchObject({
    queue: queue.tracks, index: 24, current: tracks[70], shuffle: true, repeat: "all",
  });
  act(() => socket.close());
  expect(result.current.devices).toEqual([]);
  expect(result.current.devicesReady).toBe(false);
});

it("keeps unchanged devices identical across repeated snapshots", async () => {
  const { socket, result } = await setup();
  const device = (id: string, position: number) => ({
    device_id: id, device_name: id, online: true, control_enabled: true, capabilities: ["queue"],
    connected_at: "", activity: { device_id: id, device_name: id, position_sec: position, is_playing: true, updated_at: "" },
  });
  act(() => socket.receive({ type: "devices.snapshot", devices: [device("phone", 1), device("desktop", 1)] }));
  const first = result.current;
  act(() => socket.receive({ type: "devices.snapshot", devices: [device("phone", 1), device("desktop", 1)] }));
  expect(result.current).toBe(first);
  act(() => socket.receive({ type: "devices.snapshot", devices: [device("phone", 1), device("desktop", 2)] }));
  expect(result.current.devices).not.toBe(first.devices);
  expect(result.current.devices[0]).toBe(first.devices[0]);
  expect(result.current.devices[1].activity?.position_sec).toBe(2);
});

it("takes its activity down over the socket when publishing is disabled", async () => {
  vi.stubGlobal("WebSocket", Socket);
  setBaseUrl("https://lumen.test");
  vi.spyOn(api, "upsertPlaybackActivity").mockResolvedValue(undefined as never);
  const clearRest = vi.spyOn(api, "clearPlaybackActivity").mockResolvedValue(undefined as never);
  const controls = Object.fromEntries([
    "play", "resume", "pause", "toggle", "next", "prev", "jumpTo", "seek",
    "setVolume", "setMuted", "toggleMute", "setShuffle", "toggleShuffle", "setRepeat", "cycleRepeat",
  ].map((key) => [key, vi.fn()])) as unknown as PlayerControls;
  const { rerender } = renderHook((enabled: boolean) => {
    usePlaybackActivityPublisher({ state, time, storage, deviceName: "Test", controls, enabled });
  }, { initialProps: true });
  await act(async () => {});
  const socket = Socket.instances[0];
  act(() => socket.open());
  act(() => rerender(true));
  expect(socket.sent.some((message) => message.type === "activity.update")).toBe(true);
  act(() => rerender(false));
  expect(socket.sent.at(-1)).toMatchObject({ type: "activity.clear" });
  expect(clearRest).not.toHaveBeenCalled();
});

it("republishes its queue after a socket reconnect", async () => {
  const { socket } = await setup();
  const queue = socket.queue();
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  act(() => socket.close());
  act(() => vi.advanceTimersByTime(1000));
  const reconnected = Socket.instances[1];
  act(() => reconnected.open());
  expect(reconnected.queue()).toEqual(queue);
});

it.each([0, 60, 119])("bounds UTF-8 activity frames while retaining queue position %i, including reconnect", async (index) => {
  const { socket, rerender } = await setup();
  // Each title is valid at the server's 1,000-byte limit. The multilingual
  // metadata and escaped characters push the original 50-track frame past 64 KiB.
  const largeTracks = tracks.map((track) => ({
    ...track, title: "音".repeat(300), artist: "🎵".repeat(200),
    album_title: '"\\\n'.repeat(120), aka: "a".repeat(1000),
  }));
  rerender({ ...state, queue: largeTracks, current: largeTracks[index], index });
  const queue = socket.queue();
  const update = socket.sent.at(-1)!;
  const bytes = (value: unknown) => new Blob([JSON.stringify(value)]).size;
  expect(bytes({ ...update, queue: { ...queue, tracks: largeTracks.slice(0, 50) } })).toBeGreaterThan(65_536);
  expect(bytes(update)).toBeLessThanOrEqual(65_536);
  expect(queue.tracks.length).toBeLessThan(50);
  expect(queue.tracks[queue.index]).toEqual(largeTracks[index]);
  expect(queue.offset + queue.index).toBe(index);
  expect(queue.tracks.map((track) => track.id)).toEqual(
    largeTracks.slice(queue.offset, queue.offset + queue.tracks.length).map((track) => track.id),
  );
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  act(() => socket.close());
  act(() => vi.advanceTimersByTime(1000));
  const reconnected = Socket.instances[1];
  act(() => reconnected.open());
  expect(reconnected.queue()).toEqual(queue);
  for (const frame of reconnected.sent) expect(bytes(frame)).toBeLessThanOrEqual(65_536);
});

it("keeps a minimal current track when its optional metadata alone exceeds the byte limit", async () => {
  const { socket, rerender } = await setup();
  const largeTracks = tracks.map((track) => ({ ...track, aka: "x".repeat(70_000) }));
  rerender({ ...state, queue: largeTracks, current: largeTracks[70] });
  expect(socket.queue()).toMatchObject({ tracks: [tracks[70]], index: 0, offset: 70, total: 120 });
  expect(new Blob([JSON.stringify(socket.sent.at(-1))]).size).toBeLessThanOrEqual(65_536);
});

it("does not send an oversized frame even when the activity envelope itself is too large", async () => {
  const { socket, rerender } = await setup();
  socket.sent = [];
  const largeTracks = tracks.map((track) => ({ ...track, artist: "x".repeat(70_000) }));
  rerender({ ...state, queue: largeTracks, current: largeTracks[70] });
  expect(socket.sent).toEqual([]);
  expect(api.upsertPlaybackActivity).toHaveBeenLastCalledWith(expect.objectContaining({ track_id: "t70" }));
});

it("sends a queue for mode changes but omits it on pause, seek and paused heartbeat", async () => {
  vi.useFakeTimers();
  const { adapter, emit } = liveClock();
  const { socket, rerender } = await setup(adapter);
  const original = socket.queue();
  rerender({ ...state, isPlaying: false });
  expect(socket.sent.at(-1)).not.toHaveProperty("queue");
  act(() => emit("seeked"));
  expect(socket.sent.at(-1)).not.toHaveProperty("queue");
  act(() => vi.advanceTimersByTime(30_000));
  expect(socket.sent.at(-1)).not.toHaveProperty("queue");
  rerender({ ...state, isPlaying: false, repeat: "all" });
  expect(socket.queue()).toMatchObject({ revision: original.revision, repeat: "all" });
});

it("uses the live offline flag for queued work and avoids REST or socket teardown writes", async () => {
  vi.stubGlobal("WebSocket", Socket);
  setBaseUrl("https://lumen.test");
  const save = vi.spyOn(api, "upsertPlaybackActivity").mockResolvedValue(undefined as never);
  const clear = vi.spyOn(api, "clearPlaybackActivity").mockResolvedValue(undefined as never);
  const { adapter, emit } = liveClock();
  let offline = false;
  const isOffline = () => offline;
  const { rerender } = renderHook(() => usePlaybackActivityPublisher({
    state, time, storage, deviceName: "Test", adapter, enabled: !offline, isOffline,
  }));
  await act(async () => {});
  const socket = Socket.instances[0];
  act(() => socket.open());
  save.mockClear();
  socket.sent = [];
  offline = true;
  act(() => emit("seeked"));
  rerender();
  expect(socket.readyState).toBe(3);
  expect(socket.sent).toEqual([]);
  expect(save).not.toHaveBeenCalled();
  expect(clear).not.toHaveBeenCalled();
});

it("retains remote queue and track references across position updates and replaces changed metadata", async () => {
  const { result, socket } = await setup();
  const queue = socket.queue();
  const send = (position: number, snapshot = queue) => act(() => socket.receive({
    type: "devices.snapshot",
    devices: [{
      device_id: "desktop", device_name: "Desktop", online: true, control_enabled: true,
      capabilities: ["queue"], queue: snapshot, activity: { position_sec: position, is_playing: true },
    }],
  }));
  send(1);
  const first = result.current.devices[0].queue!;
  send(11);
  expect(result.current.devices[0].queue).toBe(first);
  send(12, { ...queue, index: 25 });
  expect(result.current.devices[0].queue?.tracks).toBe(first.tracks);
  send(13, { ...queue, tracks: queue.tracks.map((t, i) => i === 3 ? { ...t, title: "Edited" } : t) });
  expect(result.current.devices[0].queue?.tracks[3].title).toBe("Edited");
  expect(result.current.devices[0].queue?.tracks[24]).toBe(first.tracks[24]);
  send(14, { ...queue, offset: queue.offset + 1, tracks: queue.tracks.slice(1) });
  expect(result.current.devices[0].queue?.tracks[23]).toBe(first.tracks[24]);
});

it("keeps a device's queue while the server marks it unchanged", async () => {
  const { result, socket } = await setup();
  expect(new URL(socket.url).searchParams.get("queue_delta")).toBe("1");
  const queue = socket.queue();
  const send = (position: number, fields: object) => act(() => socket.receive({
    type: "devices.snapshot",
    devices: [{
      device_id: "desktop", device_name: "Desktop", online: true, control_enabled: true,
      capabilities: ["queue"], activity: { position_sec: position, is_playing: true }, ...fields,
    }],
  }));
  send(1, { queue });
  const first = result.current.devices[0].queue;
  expect(first).toEqual(queue);
  send(11, { queue_unchanged: true });
  expect(result.current.devices[0].queue).toBe(first);
  expect(result.current.devices[0].activity?.position_sec).toBe(11);
  // Neither field: the device stopped, or the server predates queue_unchanged.
  send(21, {});
  expect(result.current.devices[0].queue).toBeNull();
});

it("goes on under the device ID the server offers when another tab has this one", async () => {
  vi.stubGlobal("WebSocket", Socket);
  setBaseUrl("https://lumen.test");
  vi.spyOn(api, "upsertPlaybackActivity").mockResolvedValue(undefined as never);
  const clear = vi.spyOn(api, "clearPlaybackActivity").mockResolvedValue(undefined as never);
  const { result } = renderHook(() => {
    usePlaybackActivityPublisher({ state, time, storage, deviceName: "Web", sharedStorage: true });
    return usePlaybackRemoteSession();
  });
  await act(async () => {});
  const params = (socket: Socket) => new URL(socket.url).searchParams;
  const [refused] = Socket.instances;
  expect(params(refused).get("device_id")).toBe("local");
  act(() => refused.open());
  act(() => refused.close(4001, "local~2"));
  // At once, as the same page, and without touching the other tab's activity.
  expect(Socket.instances).toHaveLength(2);
  const socket = Socket.instances[1];
  expect(params(socket).get("device_id")).toBe("local~2");
  expect(params(socket).get("page_id")).toBe(params(refused).get("page_id"));
  expect(clear).not.toHaveBeenCalled();
  act(() => socket.open());
  expect(socket.sent.at(-1)).toMatchObject({ activity: { device_id: "local~2" } });
  expect(socket.queue().tracks).toHaveLength(50);
  expect(result.current.deviceId).toBe("local~2");
  expect(storage.setItem).not.toHaveBeenCalled();
  // An ordinary drop keeps the new ID.
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  act(() => socket.close());
  act(() => vi.advanceTimersByTime(1000));
  expect(params(Socket.instances[2]).get("device_id")).toBe("local~2");
});

it("names no page where the stored device ID is this app's alone", async () => {
  const { socket } = await setup();
  expect(new URL(socket.url).searchParams.has("page_id")).toBe(false);
});
