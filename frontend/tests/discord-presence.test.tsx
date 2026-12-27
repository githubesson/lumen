import { deferred } from "./deferred";
import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { PlaybackActivity, PlaybackDevice, TrackListItem } from "@music-library/core";
import { QUEUE_END_GRACE_MS, useDiscordPresence } from "../src/lib/discordPresence";

const mock = vi.hoisted(() => ({
  player: { current: null as TrackListItem | null, isPlaying: false },
  target: null as PlaybackDevice | null,
  latest: null as PlaybackActivity | null,
  listener: null as ((activity: PlaybackActivity | null) => void) | null,
  events: new Map<string, () => void>(),
  elapsed: vi.fn(() => 7),
  duration: vi.fn(() => 500),
  push: vi.fn(),
  clear: vi.fn(),
  sign: vi.fn(),
}));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...await importOriginal<typeof import("@music-library/core")>(),
  getLatestPlaybackActivity: () => mock.latest,
  subscribePlaybackActivity: (listener: typeof mock.listener) => {
    mock.listener = listener;
    return () => { mock.listener = null; };
  },
}));
vi.mock("../src/api", () => ({ signAlbumCoverUrl: mock.sign }));
vi.mock("../src/lib/platform", () => ({
  isElectron: () => true, pushDiscordActivity: mock.push, clearDiscordActivity: mock.clear,
}));
vi.mock("../src/context/Player", () => ({
  usePlayer: () => mock.player,
  useRemotePlayback: () => ({ targetDevice: mock.target }),
  usePlayerAdapter: () => adapter,
}));
const adapter = {
  currentTime: mock.elapsed,
  duration: mock.duration,
  on: (event: string, listener: () => void) => {
    mock.events.set(event, listener);
    return () => { mock.events.delete(event); };
  },
};
const now = new Date("2026-09-05T20:00:00Z");
const remote: PlaybackDevice = {
  deviceId: "phone", deviceName: "Phone", online: true, controlEnabled: true,
  connectedAt: "", capabilities: ["playback", "queue"],
  activity: {
    device_id: "phone", device_name: "Phone", track_id: "remote-track", title: "Remote",
    duration_sec: 300, position_sec: 120, is_playing: true,
    updated_at: new Date(now.getTime() - 5000).toISOString(),
  },
};
const local: TrackListItem = { id: "local-track", title: "Local", duration_ms: 500000 };

function select(device: PlaybackDevice | null) {
  mock.target = device;
  mock.player = device ? {
    current: device.activity ? { id: device.activity.track_id, title: device.activity.title, duration_ms: 300000 } : null,
    isPlaying: !!device.activity?.is_playing,
  } : { current: local, isPlaying: false };
}
beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"], now });
  vi.clearAllMocks();
  mock.push.mockResolvedValue({ ok: true });
  mock.elapsed.mockReturnValue(7);
  mock.duration.mockReturnValue(500);
  mock.sign.mockResolvedValue({ url: "https://covers.test/signed", expires_at: now.getTime() / 1000 + 3600 });
  mock.latest = null;
  select(null);
});
afterEach(() => { cleanup(); vi.useRealTimers(); });

it("uses the selected remote clock through fresh snapshots and pause/resume, without reading local audio", async () => {
  select(remote);
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({
    trackId: "remote-track", elapsedSec: 125, durationSec: 300, isPlaying: true,
  }));
  select({ ...remote, activity: { ...remote.activity!, position_sec: 140 } });
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ elapsedSec: 145 }));
  select({ ...remote, activity: { ...remote.activity!, position_sec: 145, is_playing: false } });
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ elapsedSec: 145, isPlaying: false }));
  select({ ...remote, activity: { ...remote.activity!, position_sec: 145, updated_at: now.toISOString() } });
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ elapsedSec: 145, isPlaying: true }));
  expect(mock.elapsed).not.toHaveBeenCalled();
  expect(mock.duration).not.toHaveBeenCalled();
});

it("ignores local adapter events and other devices while a remote target is selected", async () => {
  select(remote);
  renderHook(() => useDiscordPresence());
  await act(async () => {});
  mock.push.mockClear();
  await act(async () => {
    for (const listener of mock.events.values()) listener();
    mock.listener?.({ ...remote.activity!, track_id: "other-device-track", device_id: "other-device" });
    mock.listener?.(null);
  });
  expect(mock.push).not.toHaveBeenCalled();
  expect(mock.elapsed).not.toHaveBeenCalled();
  expect(mock.clear).not.toHaveBeenCalled();
});

it("clears an empty selected device and returns to local adapter timing after deselection", async () => {
  select(remote);
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  mock.latest = remote.activity;
  select({ ...remote, activity: null });
  rerender();
  await act(async () => {});
  expect(mock.clear).toHaveBeenCalledOnce();
  mock.latest = null;
  select(null);
  rerender();
  await act(async () => {});
  mock.elapsed.mockReturnValue(42);
  await act(async () => mock.events.get("seeked")?.());
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({
    trackId: "local-track", durationSec: 500, elapsedSec: 42, isPlaying: false,
  }));
});

it("keeps playing local audio authoritative and still mirrors remote playback when local audio is paused", async () => {
  mock.player = { current: local, isPlaying: true };
  renderHook(() => useDiscordPresence());
  await act(async () => {});
  mock.push.mockClear();
  await act(async () => mock.listener?.(remote.activity));
  expect(mock.push).not.toHaveBeenCalled();
  mock.latest = remote.activity;
  await act(async () => mock.events.get("pause")?.());
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "remote-track", elapsedSec: 125 }));
});

it("discards remote artwork results from a previously selected device", async () => {
  let resolveCover!: (value: { url: string; expires_at: number }) => void;
  mock.sign.mockReturnValueOnce(new Promise((resolve) => { resolveCover = resolve; }));
  select({ ...remote, activity: { ...remote.activity!, album_id: "album" } });
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  select({ ...remote, deviceId: "second", activity: { ...remote.activity!, device_id: "second", track_id: "second-track" } });
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "second-track" }));
  mock.push.mockClear();
  await act(async () => resolveCover({ url: "https://covers.test/old", expires_at: now.getTime() / 1000 + 3600 }));
  expect(mock.push).not.toHaveBeenCalled();
});

it("sends a track change once, not again for the metadata and play events that follow", async () => {
  mock.player = { current: local, isPlaying: true };
  mock.elapsed.mockReturnValue(0);
  renderHook(() => useDiscordPresence());
  await act(async () => {});
  expect(mock.push).toHaveBeenCalledOnce();
  await act(async () => mock.events.get("loadedmetadata")!());
  await act(async () => mock.events.get("play")!());
  expect(mock.push).toHaveBeenCalledOnce();
  mock.duration.mockReturnValue(503);
  await act(async () => mock.events.get("loadedmetadata")!());
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ durationSec: 503 }));
  mock.elapsed.mockReturnValue(42);
  await act(async () => mock.events.get("seeked")!());
  expect(mock.push).toHaveBeenCalledTimes(3);
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ elapsedSec: 42 }));
});

it("corrects the local clock once when audio moves after a wait", async () => {
  mock.player = { current: local, isPlaying: true };
  renderHook(() => useDiscordPresence());
  await act(async () => {});
  mock.push.mockClear();
  mock.elapsed.mockReturnValue(36);
  vi.setSystemTime(now.getTime() + 36_000);
  await act(async () => mock.events.get("waiting")?.());
  vi.setSystemTime(now.getTime() + 59_000);
  await act(async () => mock.events.get("timeupdate")?.());
  expect(mock.push).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
    trackId: local.id, elapsedSec: 36, isPlaying: true,
  }));
  mock.elapsed.mockClear();
  await act(async () => mock.events.get("timeupdate")?.());
  expect(mock.elapsed).not.toHaveBeenCalled();
});

it("doesn't resume presence on a late update after a pause during buffering", async () => {
  mock.player = { current: local, isPlaying: true };
  renderHook(() => useDiscordPresence());
  await act(async () => mock.events.get("waiting")?.());
  await act(async () => mock.events.get("pause")?.());
  mock.push.mockClear();
  await act(async () => mock.events.get("timeupdate")?.());
  expect(mock.push).not.toHaveBeenCalled();
});

it("sends an update again when Discord didn't take the previous one", async () => {
  mock.player = { current: local, isPlaying: true };
  mock.elapsed.mockReturnValue(0);
  mock.push.mockResolvedValueOnce({ ok: false, error: "discord client unavailable" });
  renderHook(() => useDiscordPresence());
  await act(async () => {});
  expect(mock.push).toHaveBeenCalledOnce();
  await act(async () => mock.events.get("play")?.());
  expect(mock.push).toHaveBeenCalledTimes(2);
  await act(async () => mock.events.get("play")?.());
  expect(mock.push).toHaveBeenCalledTimes(2);
});

it("shows the track's text cleaned up for display, local or remote", async () => {
  mock.player = {
    current: { ...local, title: " Local ", artist: "Band Â· Friend", album_title: "" },
    isPlaying: true,
  };
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({
    trackId: "local-track", title: "Local", artist: "Band · Friend", album: undefined,
  }));

  select({ ...remote, activity: { ...remote.activity!, artist: "Duo Â· Trio", album: "LP " } });
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({
    trackId: "remote-track", artist: "Duo · Trio", album: "LP",
  }));
});

it("clears the card when the queue runs out instead of showing the last track paused", async () => {
  vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"], now });
  mock.player = { current: local, isPlaying: true };
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "local-track", isPlaying: true }));
  mock.push.mockClear();
  // The last track ends: the element fires pause, then ended; the core stops
  // playback but keeps the track loaded.
  act(() => mock.events.get("pause")!());
  mock.player = { current: local, isPlaying: false };
  rerender();
  await act(async () => {});
  act(() => mock.events.get("ended")!());
  await act(async () => {});
  // Nothing follows it: once the next track would have started, the card goes.
  expect(mock.clear).not.toHaveBeenCalled();
  await act(async () => vi.advanceTimersByTime(QUEUE_END_GRACE_MS));
  expect(mock.clear).toHaveBeenCalled();
  // The last thing Discord heard was the clear, not the paused card.
  expect(mock.clear.mock.invocationCallOrder.at(-1)!).toBeGreaterThan(mock.push.mock.invocationCallOrder.at(-1) ?? 0);
  // Playing it again brings the card back.
  mock.player = { current: local, isPlaying: true };
  act(() => mock.events.get("play")!());
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "local-track", isPlaying: true }));
});

it("keeps the card up from one track to the next", async () => {
  vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"], now });
  mock.player = { current: local, isPlaying: true };
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  // The track ends (pause, then ended) and the queue moves on to the next.
  act(() => mock.events.get("pause")!());
  act(() => mock.events.get("ended")!());
  const next: TrackListItem = { id: "next-track", title: "Next", duration_ms: 200000 };
  mock.player = { current: next, isPlaying: true };
  rerender();
  act(() => mock.events.get("play")!());
  await act(async () => vi.advanceTimersByTime(QUEUE_END_GRACE_MS * 2));
  expect(mock.clear).not.toHaveBeenCalled();
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "next-track", isPlaying: true }));
});

it("leaves a playing remote device's card up when the local queue runs out", async () => {
  vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"], now });
  mock.player = { current: local, isPlaying: true };
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  mock.latest = remote.activity;
  act(() => mock.events.get("pause")!());
  mock.player = { current: local, isPlaying: false };
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "remote-track" }));
  act(() => mock.events.get("ended")!());
  await act(async () => vi.advanceTimersByTime(QUEUE_END_GRACE_MS));
  // The phone's card stays: nothing clears it or replaces it with the local track.
  expect(mock.clear).not.toHaveBeenCalled();
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "remote-track" }));
});

it("still shows an ordinary pause", async () => {
  mock.player = { current: local, isPlaying: true };
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  mock.player = { current: local, isPlaying: false };
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "local-track", isPlaying: false }));
  expect(mock.clear).not.toHaveBeenCalled();
});

it("keeps the adapter clock when React commits a local pause and resume", async () => {
  mock.player = { current: local, isPlaying: true };
  const { rerender } = renderHook(() => useDiscordPresence());
  await act(async () => {});
  mock.push.mockClear();
  mock.elapsed.mockReturnValue(91);
  for (const isPlaying of [false, true]) {
    await act(async () => mock.events.get(isPlaying ? "play" : "pause")!());
    mock.player = { current: { ...local }, isPlaying };
    rerender();
    await act(async () => {});
    expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ elapsedSec: 91, isPlaying }));
  }
  mock.player = { current: { ...local, id: "next" }, isPlaying: true };
  rerender();
  await act(async () => {});
  expect(mock.push).toHaveBeenLastCalledWith(expect.objectContaining({ trackId: "next", elapsedSec: 0 }));
});

it.each(["local", "remote"])("clears presence on logout and discards late %s artwork", async (source) => {
  const cover = deferred<{ url: string; expires_at: number }>();
  mock.sign.mockReturnValueOnce(cover.promise);
  if (source === "remote") select({ ...remote, activity: { ...remote.activity!, album_id: "album" } });
  else mock.player = { current: { ...local, album_id: "album" }, isPlaying: true };
  const { unmount } = renderHook(() => useDiscordPresence());
  expect(mock.sign).toHaveBeenCalledOnce();
  unmount();
  await act(async () => cover.resolve({ url: "https://covers.test/old", expires_at: 123 }));
  expect(mock.push).not.toHaveBeenCalled();
  expect(mock.clear).toHaveBeenCalledOnce();
});
