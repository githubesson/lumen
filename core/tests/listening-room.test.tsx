// @vitest-environment jsdom
import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, setBaseUrl, type TrackDetail } from "../src/api";
import { createAudioAdapterEmitter, type AudioAdapter } from "../src/player/audio-adapter";
import { useListeningRoom } from "../src/player/listening-room";
import { usePlayerCore } from "../src/player/use-player-core";
import { asyncifySyncStorage } from "../src/storage";

class Socket {
  static OPEN = 1;
  static instances: Socket[] = [];
  readyState = 0;
  onopen = () => {};
  onclose = () => {};
  onmessage = (_event: { data: string }) => {};
  sent: Record<string, unknown>[] = [];
  constructor(readonly url: string) { Socket.instances.push(this); }
  send(data: string) { this.sent.push(JSON.parse(data)); }
  close() { this.readyState = 3; this.onclose(); }
  open() { this.readyState = 1; this.onopen(); }
  receive(update: object) {
    this.onmessage({ data: JSON.stringify({
      type: "state", hostOnline: true, code: "MUSIC234", count: 2,
      trackId: "a", position: 15, playing: true, ...update,
    }) });
  }
}

function detail(id: string): TrackDetail {
  return {
    id, title: id, source: "local", duration_ms: 180_000, has_cover: false,
    artists: [{ role: "main", name: "Artist", id: "artist" }], favorited: false,
    format: "mp3", file_size: 100,
  };
}

async function setup(isTrackPlayable?: (id: string) => boolean, isOffline?: () => boolean) {
  vi.useFakeTimers();
  vi.stubGlobal("WebSocket", Socket);
  setBaseUrl("https://lumen.test");
  vi.spyOn(api, "updateNowPlaying").mockResolvedValue(undefined as never);
  const getTrack = vi.spyOn(api, "getTrack").mockImplementation(async (id) => detail(id));
  const events = createAudioAdapterEmitter();
  let time = 0;
  const adapter: AudioAdapter = {
    load: vi.fn(() => { time = 0; }),
    play: vi.fn(async () => {}),
    pause: vi.fn(),
    seek: vi.fn((position: number) => { time = position; }),
    setVolume: vi.fn(), setMuted: vi.fn(),
    currentTime: () => time, duration: () => 180,
    on: events.on, dispose: vi.fn(),
  };
  const storage = asyncifySyncStorage(localStorage);
  const { result, rerender } = renderHook(({ enabled }) => {
    const { state, controls } = usePlayerCore({
      adapter, storage, interpolateProgress: false, isTrackPlayable, isOffline,
      resolveTrackUri: (id) => `file:///offline/${id}`,
    });
    const room = useListeningRoom({ adapter, state, controls, enabled, isOffline });
    return { room, state, controls };
  }, { initialProps: { enabled: true } });
  await act(async () => {});
  return { result, rerender, adapter, getTrack, events };
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  setBaseUrl("");
  Socket.instances = [];
});

it("defers host reconnection without heartbeats until the network and session are ready", async () => {
  let offline = true;
  const { result, events, rerender } = await setup(undefined, () => offline);
  act(() => result.current.room.create());
  expect(Socket.instances).toHaveLength(0);
  expect(result.current.room.error).toContain("online");
  offline = false;
  rerender({ enabled: true });
  act(() => result.current.room.create());
  const ws = Socket.instances[0];
  act(() => ws.open());
  act(() => ws.receive({ secret: "private" }));
  const before = ws.sent.length;
  // A queued seek and the next heartbeat may fire before React commits.
  act(() => events.emit("seeked"));
  offline = true;
  act(() => vi.advanceTimersByTime(3100));
  rerender({ enabled: true });
  expect(ws.readyState).toBe(3);
  expect(ws.sent).toHaveLength(before);
  expect(result.current.room.status).toBe("reconnecting");
  act(() => vi.advanceTimersByTime(30_000));
  expect(Socket.instances).toHaveLength(1);
  offline = false;
  rerender({ enabled: true });
  const restored = Socket.instances[1];
  act(() => restored.open());
  expect(restored.sent).toEqual([{ type: "restore", code: "MUSIC234", secret: "private" }]);
});

it("drops a queued guest lookup and leaves silently when the user explicitly goes offline", async () => {
  let offline = false;
  const { result, rerender, getTrack } = await setup(undefined, () => offline);
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  await act(async () => {
    ws.receive({ trackId: "a" });
    offline = true;
    ws.receive({ trackId: "b" });
  });
  expect(getTrack).toHaveBeenCalledOnce();
  expect(result.current.state.current).toBeNull();
  rerender({ enabled: false });
  expect(result.current.room.status).toBe("idle");
  expect(ws.sent).toEqual([{ type: "join", code: "MUSIC234" }]);
  offline = false;
  rerender({ enabled: true });
  act(() => vi.advanceTimersByTime(10_000));
  expect(Socket.instances).toHaveLength(1);
});

it("publishes host transport changes, withholds personal tracks and restores the host session", async () => {
  const { result, events, rerender } = await setup();
  act(() => result.current.controls.play(detail("a")));
  act(() => result.current.room.create());
  const ws = Socket.instances[0];
  expect(ws.url).toBe("wss://lumen.test/api/rooms/ws");
  act(() => ws.open());
  expect(ws.sent[0]).toEqual({ type: "create", code: "" });
  act(() => ws.receive({ secret: "private" }));
  expect(ws.sent.at(-1)).toMatchObject({ type: "update", playing: true, trackId: "a" });
  act(() => {
    result.current.controls.seek(43.5);
    events.emit("seeked");
    vi.advanceTimersByTime(100);
  });
  expect(ws.sent.at(-1)?.position).toBe(43.5);
  act(() => result.current.controls.pause());
  expect(ws.sent.at(-1)?.playing).toBe(false);
  act(() => result.current.controls.play({ ...detail("secret-song"), owned: true }));
  expect(ws.sent.at(-1)).toEqual({ type: "update", trackId: "", playing: false, position: 0 });
  act(() => ws.close());
  expect(result.current.room.status).toBe("reconnecting");
  act(() => vi.advanceTimersByTime(500));
  const next = Socket.instances[1];
  act(() => next.open());
  expect(next.sent[0]).toEqual({ type: "restore", code: "MUSIC234", secret: "private" });
  act(() => next.receive({ secret: "private" }));
  rerender({ enabled: false });
  expect(next.sent.at(-1)).toEqual({ type: "leave" });
  expect(result.current.room.status).toBe("idle");
  expect(result.current.state.isPlaying).toBe(true);
});

it("gives hosts and guests different ways to recover from an unavailable room", async () => {
  const { result } = await setup();
  act(() => result.current.room.create());
  const first = Socket.instances[0];
  act(() => first.open());
  act(() => first.receive({ secret: "private" }));
  act(() => first.close());
  act(() => vi.advanceTimersByTime(500));
  const fail = () => {
    const socket = Socket.instances.at(-1)!;
    act(() => socket.open());
    act(() => socket.receive({ type: "unavailable" }));
    expect(result.current.room.status).toBe("idle");
    return result.current.room.error;
  };
  expect(fail()).toContain("Start a new room");
  act(() => result.current.room.create());
  expect(fail()).toContain("try again later");
  act(() => result.current.room.join("MUSIC234"));
  expect(fail()).toContain("Check the code");
});

it("joins paused, follows host seeks and skips, and respects a local interruption until catch-up", async () => {
  const { result, events, adapter, getTrack } = await setup();
  act(() => result.current.room.join("music-234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  expect(ws.sent[0]).toEqual({ type: "join", code: "MUSIC234" });
  await act(async () => ws.receive({ playing: false }));
  act(() => events.emit("loadedmetadata"));
  expect(result.current.state.current?.artist).toBe("Artist");
  expect(adapter.play).not.toHaveBeenCalled();
  expect(adapter.currentTime()).toBe(15);
  act(() => ws.receive({ position: 30 }));
  act(() => events.emit("play"));
  expect(result.current.state.isPlaying).toBe(true);
  expect(adapter.currentTime()).toBe(30);
  act(() => ws.receive({ playing: false, position: 53.75 }));
  act(() => events.emit("pause"));
  expect(adapter.currentTime()).toBe(53.75);
  expect(result.current.room.pausedLocally).toBe(false);
  act(() => ws.receive({ position: 54 }));
  act(() => events.emit("play"));
  act(() => events.emit("pause"));
  expect(result.current.room.pausedLocally).toBe(true);
  act(() => ws.receive({ position: 70 }));
  expect(result.current.state.isPlaying).toBe(false);
  act(() => vi.advanceTimersByTime(1200));
  act(() => result.current.room.resync());
  expect(adapter.currentTime()).toBeCloseTo(71.2);
  expect(result.current.state.isPlaying).toBe(true);
  await act(async () => ws.receive({ trackId: "b", position: 4 }));
  act(() => events.emit("loadedmetadata"));
  expect(getTrack).toHaveBeenCalledTimes(2);
  expect(result.current.state.current?.id).toBe("b");
  expect(adapter.currentTime()).toBe(4);
  expect(ws.sent).toHaveLength(1);
  act(() => ws.receive({ type: "ended" }));
  expect(result.current.state.isPlaying).toBe(false);
  expect(result.current.room.status).toBe("idle");
});

it.each([true, false])("aligns a song already loaded in a longer queue without a new metadata event (playing=%s)", async (playing) => {
  const { result, adapter } = await setup();
  const song = detail("a");
  act(() => result.current.controls.play(song, [song, detail("b")]));
  act(() => result.current.controls.seek(90));
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  await act(async () => ws.receive({ trackId: "a", position: 37.5, playing }));
  expect(adapter.load).toHaveBeenCalledOnce();
  expect(result.current.state.queue.map((track) => track.id)).toEqual(["a"]);
  expect(adapter.currentTime()).toBe(37.5);
  expect(result.current.state.isPlaying).toBe(playing);
});

it("discards slow lookups, handles inaccessible tracks and rejoins as a guest after an outage", async () => {
  const { result, getTrack } = await setup();
  act(() => result.current.room.join("invalid"));
  expect(Socket.instances).toHaveLength(0);
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  let finish!: (value: TrackDetail) => void;
  getTrack.mockReturnValueOnce(new Promise((resolve) => { finish = resolve; }));
  act(() => ws.receive({}));
  getTrack.mockRejectedValueOnce(new Error("not found"));
  await act(async () => ws.receive({ trackId: "b" }));
  expect(result.current.room.error).toContain("unavailable");
  await act(async () => finish(detail("a")));
  expect(result.current.state.current).toBeNull();
  await act(async () => result.current.room.resync());
  expect(result.current.state.current?.id).toBe("b");
  act(() => ws.close());
  expect(result.current.state.isPlaying).toBe(false);
  act(() => vi.advanceTimersByTime(500));
  const next = Socket.instances[1];
  act(() => next.open());
  expect(next.sent[0]).toEqual({ type: "join", code: "MUSIC234" });
  await act(async () => next.receive({ trackId: "c" }));
  expect(result.current.state.current?.id).toBe("c");
  act(() => result.current.room.leave());
  expect(result.current.state.isPlaying).toBe(false);
  expect(next.sent.at(-1)).toEqual({ type: "leave" });
});

it("keeps the configured API prefix and explains grace expiry when a host stops reconnecting", async () => {
  const { result } = await setup();
  setBaseUrl("https://lumen.test/music/library/");
  act(() => result.current.room.create());
  const ws = Socket.instances[0];
  expect(ws.url).toBe("wss://lumen.test/music/library/api/rooms/ws");
  act(() => ws.open());
  act(() => ws.receive({ secret: "private" }));
  act(() => ws.close());
  act(() => result.current.room.leave());
  expect(result.current.room.status).toBe("idle");
  expect(result.current.room.error).toContain("45 seconds");
  act(() => vi.advanceTimersByTime(60_000));
  expect(Socket.instances).toHaveLength(1);
});

it("loads silently and seeks to the latest host position before the first play", async () => {
  const { result, events, adapter } = await setup();
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  await act(async () => ws.receive({ position: 11 }));
  expect(adapter.load).toHaveBeenCalledOnce();
  act(() => ws.receive({ position: 48 }));
  act(() => vi.advanceTimersByTime(750));
  expect(adapter.seek).not.toHaveBeenCalled();
  expect(adapter.play).not.toHaveBeenCalled();
  act(() => events.emit("loadedmetadata"));
  expect(adapter.currentTime()).toBe(48.75);
  expect(adapter.play).toHaveBeenCalledOnce();
  expect(adapter.seek).toHaveBeenCalledBefore(vi.mocked(adapter.play));
  await act(async () => ws.receive({ trackId: "b" }));
  act(() => ws.receive({ trackId: "b", playing: false, position: 25 }));
  act(() => events.emit("loadedmetadata"));
  expect(adapter.currentTime()).toBe(25);
  expect(adapter.play).toHaveBeenCalledOnce();
});

it("clears a local playback refusal after the track becomes playable", async () => {
  let playable = false;
  const { result, adapter, events } = await setup(() => playable);
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  await act(async () => ws.receive({}));
  expect(result.current.room.error).toContain("cannot be played");
  expect(adapter.load).not.toHaveBeenCalled();
  playable = true;
  act(() => ws.receive({ position: 24 }));
  act(() => events.emit("loadedmetadata"));
  expect(result.current.room.error).toBeNull();
  expect(adapter.currentTime()).toBe(24);
  expect(result.current.state.isPlaying).toBe(true);
});

it("uses ordinary Play to catch up after the host changed tracks during a local pause", async () => {
  const { result, events, adapter } = await setup();
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  await act(async () => ws.receive({}));
  act(() => events.emit("loadedmetadata"));
  act(() => events.emit("play"));
  act(() => events.emit("pause"));
  await act(async () => ws.receive({ trackId: "b", position: 27 }));
  expect(result.current.room.pausedLocally).toBe(true);
  expect(result.current.state.isPlaying).toBe(false);
  act(() => result.current.controls.toggle());
  act(() => events.emit("play"));
  expect(result.current.room.pausedLocally).toBe(false);
  expect(result.current.state.current?.id).toBe("b");
  act(() => events.emit("loadedmetadata"));
  expect(adapter.currentTime()).toBe(27);
  expect(result.current.state.isPlaying).toBe(true);
});

it("keeps following the next song after a room pause just before the local end", async () => {
  const { result, events, adapter } = await setup();
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  await act(async () => ws.receive({ position: 179.7 }));
  act(() => events.emit("loadedmetadata"));
  act(() => events.emit("play"));
  expect(adapter.currentTime()).toBe(179.7);
  act(() => ws.receive({ position: 180 }));
  expect(result.current.state.isPlaying).toBe(false);
  act(() => events.emit("pause"));
  expect(result.current.room.pausedLocally).toBe(false);
  await act(async () => ws.receive({ trackId: "b", position: 0 }));
  act(() => events.emit("loadedmetadata"));
  expect(result.current.state.current?.id).toBe("b");
  expect(result.current.state.isPlaying).toBe(true);
});

it.each(["one", "all"] as const)("suspends repeat %s only while following the host", async (repeat) => {
  const { result, events, adapter } = await setup();
  act(() => result.current.controls.setRepeat(repeat));
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  await act(async () => ws.receive({}));
  act(() => events.emit("loadedmetadata"));
  act(() => events.emit("play"));
  vi.mocked(adapter.play).mockClear();
  act(() => events.emit("ended"));
  act(() => ws.receive({ position: 180 }));
  expect(adapter.play).not.toHaveBeenCalled();
  expect(result.current.state.isPlaying).toBe(false);
  act(() => result.current.room.leave());
  expect(result.current.state.repeat).toBe(repeat);
  act(() => result.current.controls.resume());
  vi.mocked(adapter.play).mockClear();
  act(() => events.emit("ended"));
  expect(adapter.play).toHaveBeenCalled();
});

it("retries a failed guest load silently and seeks again before starting", async () => {
  const { result, events, adapter } = await setup();
  act(() => result.current.room.join("MUSIC234"));
  const ws = Socket.instances[0];
  act(() => ws.open());
  await act(async () => ws.receive({}));
  act(() => events.emit("error"));
  act(() => ws.receive({ position: 38 }));
  expect(result.current.room.error).toContain("Playback failed");
  act(() => result.current.room.resync());
  expect(adapter.load).toHaveBeenCalledTimes(2);
  expect(adapter.play).not.toHaveBeenCalled();
  act(() => events.emit("loadedmetadata"));
  expect(result.current.room.error).toBeNull();
  expect(adapter.currentTime()).toBe(38);
  expect(adapter.play).toHaveBeenCalledOnce();
});
