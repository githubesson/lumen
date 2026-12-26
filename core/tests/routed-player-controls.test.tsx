// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  REMOTE_VOLUME_INTERVAL_MS,
  useRoutedPlayerControls,
  type RoutedPlayerControlsOptions,
} from "../src/player/use-routed-player-controls";
import type { PlayerControls } from "../src/player/player-core";
import type {
  PlaybackDevice,
  RemotePlaybackCommandResult,
} from "../src/player/activity-sync";
import type { TrackListItem } from "../src/api";

const track: TrackListItem = { id: "t1", title: "One", duration_ms: 1000 };
const second: TrackListItem = { ...track, id: "t2", title: "Two" };
const device: PlaybackDevice = {
  deviceId: "remote",
  deviceName: "Desktop",
  online: true,
  controlEnabled: true,
  capabilities: ["playback", "queue"],
  connectedAt: "",
  activity: {
    device_id: "remote",
    device_name: "Desktop",
    track_id: "t1",
    title: "One",
    position_sec: 0,
    is_playing: true,
    updated_at: "",
  },
};
const applied: RemotePlaybackCommandResult = {
  commandId: "c",
  sourceDeviceId: "local",
  targetDeviceId: "remote",
  status: "applied",
};

function setup(targetDevice: PlaybackDevice | null = null) {
  const controls: PlayerControls = {
    play: vi.fn(),
    playNext: vi.fn(() => true),
    resume: vi.fn(),
    pause: vi.fn(),
    toggle: vi.fn(),
    next: vi.fn(),
    prev: vi.fn(),
    jumpTo: vi.fn(),
    seek: vi.fn(),
    setVolume: vi.fn(),
    setMuted: vi.fn(),
    toggleMute: vi.fn(),
    setShuffle: vi.fn(),
    toggleShuffle: vi.fn(),
    setRepeat: vi.fn(),
    cycleRepeat: vi.fn(),
  };
  const options: RoutedPlayerControlsOptions = {
    controls,
    targetDevice,
    controlled: { volume: 0.4, muted: false, shuffle: false, repeat: "off" },
    sendCommand: vi.fn().mockResolvedValue(applied),
    canPlayLocally: vi.fn().mockReturnValue(true),
  };
  const hook = renderHook(
    (props: RoutedPlayerControlsOptions) => useRoutedPlayerControls(props),
    { initialProps: options },
  );
  return { ...hook, options, controls };
}

describe("routed player controls", () => {
  it("keeps play stable when unrelated local controls change", () => {
    const { result, rerender, options, controls } = setup();
    const play = result.current.play;
    rerender({ ...options, controls: { ...controls, pause: vi.fn() } });
    expect(result.current.play).toBe(play);
    act(() => result.current.play(track, [track]));
    expect(controls.play).toHaveBeenCalledWith(track, [track], undefined);
  });
  it("delegates every local control and enforces the local play gate", () => {
    const { result, options, controls } = setup();
    for (const name of [
      "resume",
      "pause",
      "toggle",
      "next",
      "prev",
      "toggleMute",
      "toggleShuffle",
      "cycleRepeat",
    ] as const) {
      result.current[name]();
      expect(controls[name]).toHaveBeenCalledOnce();
    }
    result.current.play(track, [track]);
    expect(controls.play).toHaveBeenCalledWith(track, [track], undefined);
    result.current.jumpTo(1);
    result.current.seek(12);
    result.current.setVolume(0.7);
    result.current.setMuted(true);
    result.current.setShuffle(true);
    result.current.setRepeat("one");
    expect(controls.jumpTo).toHaveBeenCalledWith(1);
    expect(controls.seek).toHaveBeenCalledWith(12);
    expect(controls.setVolume).toHaveBeenCalledWith(0.7);
    expect(controls.setMuted).toHaveBeenCalledWith(true);
    expect(controls.setShuffle).toHaveBeenCalledWith(true);
    expect(controls.setRepeat).toHaveBeenCalledWith("one");
    vi.mocked(options.canPlayLocally!).mockReturnValue(false);
    expect(result.current.play(second)).toBe(false);
    expect(controls.play).toHaveBeenCalledOnce();
    expect(options.sendCommand).not.toHaveBeenCalled();
  });

  it("routes remote commands without invoking local controls or offline feedback", async () => {
    const { result, options, controls } = setup(device);
    result.current.toggle();
    result.current.resume();
    result.current.pause();
    result.current.next();
    result.current.prev();
    result.current.seek(12);
    result.current.setVolume(5);
    result.current.setMuted(true);
    result.current.toggleMute();
    result.current.setShuffle(true);
    result.current.toggleShuffle();
    result.current.setRepeat("one");
    result.current.cycleRepeat();
    expect(vi.mocked(options.sendCommand).mock.calls).toEqual([
      ["set_playing", { playing: false }],
      ["set_playing", { playing: true }],
      ["set_playing", { playing: false }],
      ["next"],
      ["previous"],
      ["seek", { position_sec: 12 }],
      ["set_volume", { volume: 1 }],
      ["set_muted", { muted: true }],
      ["set_muted", { muted: true }],
      ["set_shuffle", { shuffle: true }],
      ["set_shuffle", { shuffle: true }],
      ["set_repeat", { repeat: "one" }],
      ["set_repeat", { repeat: "all" }],
    ]);
    await act(async () => result.current.play(track, [second]));
    expect(options.sendCommand).toHaveBeenLastCalledWith("play_track", {
      track: expect.objectContaining({ id: "t1" }),
      queue: [expect.objectContaining({ id: "t1" })],
    });
    expect(options.canPlayLocally).not.toHaveBeenCalled();
    for (const control of Object.values(controls))
      expect(control).not.toHaveBeenCalled();
  });

  it("plays next only on this device, with one callback until the target changes", () => {
    const { result, rerender, options, controls } = setup();
    const playNext = result.current.playNext;
    expect(result.current.playNext([second])).toBe(true);
    expect(controls.playNext).toHaveBeenCalledWith([second]);
    rerender({ ...options, controlled: { ...options.controlled, volume: 0.9 } });
    expect(result.current.playNext).toBe(playNext);

    // No device takes a queue insert yet: nothing is sent or queued here.
    rerender({ ...options, targetDevice: device });
    expect(result.current.playNext([second])).toBe(false);
    expect(controls.playNext).toHaveBeenCalledOnce();
    expect(options.sendCommand).not.toHaveBeenCalled();
  });

  it("ignores jumps on a device that reports no queue", () => {
    const { result, options, controls } = setup(device);
    result.current.jumpTo(1);
    expect(options.sendCommand).not.toHaveBeenCalled();
    expect(controls.jumpTo).not.toHaveBeenCalled();
  });

  it("jumps to the absolute queue position without replacing or reshuffling it", () => {
    const { result, options, controls } = setup({
      ...device,
      queue: {
        tracks: [track, second], index: 0, offset: 60, total: 100,
        revision: "queue-v2", shuffle: true, repeat: "all",
      },
    });
    result.current.jumpTo(1);
    expect(options.sendCommand).toHaveBeenCalledExactlyOnceWith("jump_to", {
      index: 61, track_id: "t2", queue_revision: "queue-v2",
    });
    expect(controls.play).not.toHaveBeenCalled();
    result.current.jumpTo(-1);
    result.current.jumpTo(2);
    expect(options.sendCommand).toHaveBeenCalledOnce();
  });

  it("uses current toggle state and returns to local controls after deselection", () => {
    const { result, rerender, options, controls } = setup(device);
    rerender({
      ...options,
      controlled: {
        ...options.controlled,
        muted: true,
        shuffle: true,
        repeat: "one",
      },
    });
    result.current.toggleMute();
    result.current.toggleShuffle();
    result.current.cycleRepeat();
    expect(options.sendCommand).toHaveBeenCalledWith("set_muted", {
      muted: false,
    });
    expect(options.sendCommand).toHaveBeenCalledWith("set_shuffle", {
      shuffle: false,
    });
    expect(options.sendCommand).toHaveBeenCalledWith("set_repeat", {
      repeat: "off",
    });
    rerender({ ...options, targetDevice: null });
    result.current.toggle();
    expect(controls.toggle).toHaveBeenCalledOnce();
  });
});

describe("routed player controls: shuffle play", () => {
  const third: TrackListItem = { ...track, id: "t3", title: "Three" };

  it("hands the shuffle mode to local play, and refuses before it when offline", () => {
    const { result, options, controls } = setup();
    result.current.play(second, [track, second], { shuffle: true });
    expect(controls.play).toHaveBeenCalledWith(second, [track, second], { shuffle: true });
    vi.mocked(options.canPlayLocally!).mockReturnValue(false);
    expect(result.current.play(track, [track, second], { shuffle: true })).toBe(false);
    expect(controls.play).toHaveBeenCalledOnce();
    expect(controls.setShuffle).not.toHaveBeenCalled();
  });

  it("sends the original radio seed even when starting a different row", async () => {
    const { result, options } = setup(device);
    await act(async () => result.current.play(second, [track, second], {
      shuffle: false, radio: { seed: "tidal:9", nextPage: 2, station: "8e92dcd7-f5d9-4ad6-a793-82706bc2470a" },
    }));
    expect(options.sendCommand).toHaveBeenNthCalledWith(1, "play_track", {
      track: expect.objectContaining({ id: second.id }),
      queue: expect.any(Array),
      radio: { seed: "tidal:9", next_page: 2, station: "8e92dcd7-f5d9-4ad6-a793-82706bc2470a" },
    });
  });

  it("sends a device a shuffled queue starting at the track, then the mode once it accepts", async () => {
    const { result, options } = setup(device);
    await act(async () => result.current.play(second, [track, second, third], { shuffle: true }));
    const calls = vi.mocked(options.sendCommand).mock.calls;
    expect(calls.map(([action]) => action)).toEqual(["play_track", "set_shuffle"]);
    const queue = (calls[0][1] as { queue: { id: string }[] }).queue.map((item) => item.id);
    expect(queue[0]).toBe("t2");
    expect([...queue].sort()).toEqual(["t1", "t2", "t3"]);
    expect(calls[1][1]).toEqual({ shuffle: true });
  });

  it("leaves a device's mode alone when it refuses the start", async () => {
    const { result, options } = setup(device);
    vi.mocked(options.sendCommand).mockResolvedValue({ ...applied, status: "rejected" });
    await act(async () => result.current.play(track, [track, second], { shuffle: true }));
    expect(vi.mocked(options.sendCommand).mock.calls.map(([action]) => action)).toEqual(["play_track"]);
  });
});

describe("routed player controls: unavailable tracks", () => {
  const gone: TrackListItem = { ...second, unavailable: true };

  it("refuses them before the local offline gate can misreport why", () => {
    const { result, options, controls } = setup();
    expect(result.current.play(gone, [track, gone])).toBe(false);
    expect(options.canPlayLocally).not.toHaveBeenCalled();
    expect(controls.play).not.toHaveBeenCalled();
  });

  it("never sends one to a remote device, as the track or in its queue", async () => {
    const { result, options } = setup(device);
    expect(result.current.play(gone, [track, gone])).toBe(false);
    expect(options.sendCommand).not.toHaveBeenCalled();
    await act(async () => result.current.play(track, [gone, track, gone]));
    expect(options.sendCommand).toHaveBeenCalledExactlyOnceWith("play_track", {
      track: expect.objectContaining({ id: "t1" }),
      queue: [expect.objectContaining({ id: "t1" })],
    });
  });
});

describe("routed player controls: remote volume", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  const volumeCalls = (send: RoutedPlayerControlsOptions["sendCommand"]) =>
    vi.mocked(send).mock.calls.filter(([action]) => action === "set_volume");

  it("sends at most one set_volume per interval and always the last value", () => {
    vi.useFakeTimers();
    const { result, options } = setup(device);
    act(() => {
      result.current.setVolume(0.1);
      result.current.setVolume(0.2);
      result.current.setVolume(0.3);
    });
    expect(volumeCalls(options.sendCommand)).toEqual([["set_volume", { volume: 0.1 }]]);
    act(() => vi.advanceTimersByTime(REMOTE_VOLUME_INTERVAL_MS));
    expect(volumeCalls(options.sendCommand)).toEqual([
      ["set_volume", { volume: 0.1 }],
      ["set_volume", { volume: 0.3 }],
    ]);
    // A drag that settles sends nothing more; the next change after a quiet
    // interval goes out at once.
    act(() => vi.advanceTimersByTime(REMOTE_VOLUME_INTERVAL_MS * 3));
    act(() => result.current.setVolume(2));
    expect(volumeCalls(options.sendCommand)).toHaveLength(3);
    expect(volumeCalls(options.sendCommand)[2]).toEqual(["set_volume", { volume: 1 }]);
  });

  it("delivers a pending value to the device it was meant for when the target changes", () => {
    vi.useFakeTimers();
    const { result, rerender, options } = setup(device);
    act(() => {
      result.current.setVolume(0.1);
      result.current.setVolume(0.6);
    });
    const otherSend = vi.fn().mockResolvedValue(applied);
    rerender({
      ...options,
      targetDevice: { ...device, deviceId: "other" },
      sendCommand: otherSend,
    });
    expect(volumeCalls(options.sendCommand)).toEqual([
      ["set_volume", { volume: 0.1 }],
      ["set_volume", { volume: 0.6 }],
    ]);
    act(() => vi.advanceTimersByTime(REMOTE_VOLUME_INTERVAL_MS * 2));
    expect(otherSend).not.toHaveBeenCalled();
    expect(volumeCalls(options.sendCommand)).toHaveLength(2);
  });

  it("sends a pending value when the player unmounts and leaves no timer behind", () => {
    vi.useFakeTimers();
    const { result, unmount, options } = setup(device);
    act(() => {
      result.current.setVolume(0.1);
      result.current.setVolume(0.4);
    });
    unmount();
    expect(volumeCalls(options.sendCommand)).toEqual([
      ["set_volume", { volume: 0.1 }],
      ["set_volume", { volume: 0.4 }],
    ]);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("leaves local volume immediate", () => {
    vi.useFakeTimers();
    const { result, options, controls } = setup();
    act(() => {
      result.current.setVolume(0.1);
      result.current.setVolume(0.2);
    });
    expect(vi.mocked(controls.setVolume).mock.calls).toEqual([[0.1], [0.2]]);
    expect(options.sendCommand).not.toHaveBeenCalled();
  });
});

it("keeps routed controls stable when only remote playback position changes", () => {
  const { result, rerender, options } = setup(device);
  const first = result.current;
  rerender({ ...options, targetDevice: { ...device, activity: { ...device.activity!, position_sec: 42 } } });
  expect(result.current).toBe(first);
});

describe("routed player controls: a list still loading", () => {
  const list = Array.from({ length: 200 }, (_, i): TrackListItem => ({ ...track, id: `n${i}` }));
  const sentIds = (options: ReturnType<typeof setup>["options"]) =>
    vi.mocked(options.sendCommand).mock.calls.map(([, args]) => (args as { queue: { id: string }[] }).queue.map((item) => item.id));

  const first = { ...track, id: "tidal:77" };
  const picked = { ...first, title: "Second occurrence" };
  const copy = { ...first, id: "local:copy", tidal_origin: "77" };
  const preview = [first, second, picked, list[3]];

  it.each([
    { change: "unchanged", full: [{ ...first }, second, { ...picked }, list[3]], id: picked.id },
    { change: "downloaded", full: [copy, second, copy, list[3]], id: copy.id },
    { change: "only this copy downloaded", full: [first, second, copy, list[3]], id: copy.id },
    { change: "prepended", full: [list[0], copy, second, copy, list[3]], id: copy.id },
    { change: "the first copy vanished", full: [second, copy, list[3]], id: copy.id },
    { change: "the first copy became unavailable", full: [{ ...first, unavailable: true }, second, copy, list[3]], id: copy.id },
    { change: "removed", full: [first, second, list[3]], id: picked.id },
    { change: "unavailable", full: [first, second, { ...picked, unavailable: true }, list[3]], id: picked.id },
  ])("keeps both neighbours of a repeated preview pick when $change", async ({ full, id }) => {
    const { result, options } = setup(device);
    await act(async () => result.current.play(picked, preview, { rest: async () => full }));
    // The device gets separate objects over JSON and starts at the first exact ID.
    const { track, queue } = JSON.parse(JSON.stringify(vi.mocked(options.sendCommand).mock.calls[0][1])) as {
      track: TrackListItem; queue: TrackListItem[];
    };
    expect(track.id).toBe(id);
    const at = queue.findIndex((row) => row.id === id);
    expect(queue[at - 1]?.id).toBe(second.id);
    expect(queue[at + 1]?.id).toBe(list[3].id);
  });

  it("uses the new playable ID when bare and prefixed library rows become the same download", async () => {
    const { result, options } = setup(device);
    const bare = { ...track, id: "577db709-ea72-4a80-86d5-fbfdf9e11b1a" };
    const local = { ...bare, id: `local:${bare.id}` };
    const downloaded = { ...local, tidal_origin: "77" };
    const rest = async () => [downloaded, second, downloaded, list[3]];
    await act(async () => result.current.play(bare, [local, second, bare], { rest }));
    expect(sentIds(options)).toEqual([[second.id, local.id, list[3].id]]);
  });

  it("keeps a library pick when an earlier download returns to its streaming ID", async () => {
    const { result, options } = setup(device);
    const local = { ...track, id: copy.id };
    const rest = async () => [first, second, { ...local }, list[3]];
    await act(async () => result.current.play(local, [copy, second, local], { rest }));
    expect(sentIds(options)).toEqual([[first.id, second.id, local.id, list[3].id]]);
  });

  it.each([false, true])("keeps the tapped row when playing the preview directly (failed read: %s)", async (failed) => {
    const { result, options } = setup(device);
    const rest = failed ? async () => { throw new Error("offline"); } : undefined;
    await act(async () => result.current.play(picked, preview, { rest }));
    expect(sentIds(options)).toEqual([[second.id, picked.id, list[3].id]]);
  });

  it("pins the picked copy before shuffling and leaves its other occurrence in the queue", async () => {
    const { result, options } = setup(device);
    const full = [copy, second, { ...copy, title: picked.title }, list[3]];
    await act(async () => result.current.play(picked, preview, { rest: async () => full, shuffle: true }));
    const { track, queue } = vi.mocked(options.sendCommand).mock.calls[0][1] as { track: TrackListItem; queue: TrackListItem[] };
    expect(track.title).toBe(picked.title);
    expect(queue[0]).toEqual(track);
    expect(queue.map((item) => item.title).sort()).toEqual(full.map((item) => item.title).sort());
  });

  it("tests the end of the actual playable window before deciding whether to wait", async () => {
    const { result, options } = setup(device);
    const rows = [...list];
    rows[0] = first;
    rows[81] = { ...first };
    rows[95] = picked;
    rows[99] = { ...rows[99], unavailable: true };
    const rest = vi.fn(async () => rows.map((row) => ({ ...row })));
    await act(async () => result.current.play(picked, rows.slice(0, 100), { rest }));
    expect(rest).toHaveBeenCalledOnce();
    expect(sentIds(options)).toEqual([rows.slice(82, 133).filter((row) => !row.unavailable).map((row) => row.id)]);
  });

  it("does not wait just because the last loaded ID also occurs near the start", async () => {
    const { result, options } = setup(device);
    const rest = vi.fn(async () => list);
    await act(async () => result.current.play(list[1], [...list.slice(0, 99), { ...list[0] }], { rest }));
    expect(rest).not.toHaveBeenCalled();
    expect(sentIds(options)).toEqual([list.slice(0, 50).map((row) => row.id)]);
  });

  it("sends a device its window at once when the loaded tracks fill it", async () => {
    const { result, options } = setup(device);
    const rest = vi.fn(async () => list);
    await act(async () => result.current.play(list[10], list.slice(0, 100), { rest }));
    expect(sentIds(options)).toEqual([list.slice(0, 50).map((item) => item.id)]);
    expect(rest).not.toHaveBeenCalled();
  });

  it.each([
    { change: "downloaded", shuffle: false },
    { change: "removed", shuffle: false },
    { change: "downloaded", shuffle: true },
    { change: "removed", shuffle: true },
  ])("keeps a remote queue when the preview pick was $change (shuffle $shuffle)", async ({ change, shuffle }) => {
    const { result, options } = setup(device);
    const picked = { ...track, id: "tidal:77" };
    const preview = [list[0], picked, ...list.slice(2, 32)];
    const copy = { ...track, id: "local:copy", tidal_origin: "77" };
    const full = [list[0], ...(change === "downloaded" ? [copy] : []), ...list.slice(2, 70)];
    const rest = vi.fn(async () => full);
    await act(async () => result.current.play(picked, preview, { rest, shuffle }));
    expect(rest).toHaveBeenCalledOnce();
    const [action, payload] = vi.mocked(options.sendCommand).mock.calls[0];
    expect(action).toBe("play_track");
    const { track: sent, queue } = payload as { track: TrackListItem; queue: TrackListItem[] };
    expect(queue).toHaveLength(50);
    const ids = queue.map((item) => item.id);
    expect(ids.filter((id) => id === picked.id || id === copy.id)).toEqual([sent.id]);
    expect(sent.id).toBe(change === "downloaded" ? copy.id : picked.id);
    if (shuffle) expect(ids[0]).toBe(sent.id);
    else expect(ids[ids.indexOf(sent.id) + 1]).toBe(list[2].id);
  });

  it("waits for the list when the window reaches its end, then sends only the latest pick", async () => {
    const { result, options } = setup(device);
    let finish!: (tracks: TrackListItem[]) => void;
    const rest = () => new Promise<TrackListItem[]>((resolve) => { finish = resolve; });
    result.current.play(list[95], list.slice(0, 100), { rest });
    const finishFirst = finish;
    result.current.play(list[96], list.slice(0, 100), { rest });
    expect(options.sendCommand).not.toHaveBeenCalled();
    await act(async () => { finishFirst(list); finish(list); });
    expect(sentIds(options)).toEqual([list.slice(72, 122).map((item) => item.id)]);
  });

  /** A device playing near the end of the loaded tracks; `finish` and `fail` settle the list. */
  function playNearEnd() {
    const queue = { tracks: [track, second], index: 0, offset: 0, total: 2, revision: "r1", shuffle: false, repeat: "off" as const };
    const view = setup({ ...device, queue });
    let finish!: () => Promise<void>;
    let fail!: () => Promise<void>;
    const rest = () => new Promise<TrackListItem[]>((resolve, reject) => {
      finish = () => act(async () => resolve(list));
      fail = () => act(async () => reject(new Error("offline")));
    });
    view.result.current.play(list[95], list.slice(0, 100), { rest });
    return { ...view, finish, fail, sent: () => vi.mocked(view.options.sendCommand).mock.calls.map(([action]) => action) };
  }

  it.each<[string, (controls: PlayerControls) => void, string]>([
    ["pause", (controls) => controls.pause(), "set_playing"],
    ["resume", (controls) => controls.resume(), "set_playing"],
    ["toggle", (controls) => controls.toggle(), "set_playing"],
    ["next", (controls) => controls.next(), "next"],
    ["prev", (controls) => controls.prev(), "previous"],
    ["jumpTo", (controls) => controls.jumpTo(1), "jump_to"],
    ["seek", (controls) => controls.seek(5), "seek"],
    ["another play", (controls) => { controls.play(second, [second]); }, "play_track"],
  ])("drops a pick still waiting for its list on %s", async (_name, command, action) => {
    const loaded = playNearEnd();
    command(loaded.result.current);
    await loaded.finish();
    expect(loaded.sent()).toEqual([action]);

    const failed = playNearEnd();
    command(failed.result.current);
    await failed.fail();
    expect(failed.sent()).toEqual([action]);
  });

  it("still sends the pick after commands that leave playback alone", async () => {
    const { result, finish, sent } = playNearEnd();
    result.current.setVolume(0.5);
    result.current.setRepeat("all");
    result.current.setShuffle(true);
    // The device has no such row, so this isn't sent and replaces nothing.
    result.current.jumpTo(9);
    await finish();
    expect(sent()).toEqual(["set_volume", "set_repeat", "set_shuffle", "play_track"]);
  });

  it.each([["another device", { ...device, deviceId: "other" }], ["this device", null]])(
    "drops a pick still waiting for its list when %s is selected",
    async (_name, targetDevice) => {
      const { rerender, options, finish, sent } = playNearEnd();
      // Commands go to the selected device, so the sender changes with it.
      const sendCommand = vi.fn().mockResolvedValue(applied);
      rerender({ ...options, targetDevice, sendCommand });
      await finish();
      expect(sent()).toEqual([]);
      expect(sendCommand).not.toHaveBeenCalled();
    },
  );

  it("sends what's there when the list can't be had", async () => {
    const { result, options } = setup(device);
    await act(async () => result.current.play(list[99], list.slice(0, 100), { rest: () => Promise.reject(new Error("offline")) }));
    expect(sentIds(options)).toEqual([list.slice(50, 100).map((item) => item.id)]);
  });
});
