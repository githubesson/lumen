import { act, cleanup, render, renderHook, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, type LyricsResult, type TrackListItem } from "@music-library/core";
import PlayerLyricsLine from "../src/components/PlayerLyricsLine";
import { useTrackLyrics } from "../src/lib/useTrackLyrics";

const mock = vi.hoisted(() => ({ getLyrics: vi.fn() }));
vi.mock("../src/api", async (original) => ({
  ...(await original<typeof import("../src/api")>()),
  api: { getLyrics: mock.getLyrics },
}));

// The lyrics cache is module state: every test uses its own track.
const track = (id: string): TrackListItem => ({
  id,
  title: "Song",
  artist: "Artist",
  album_title: "Album",
  duration_ms: 181_600,
});
const instrumental: LyricsResult = {
  id: 1,
  trackName: "Song",
  artistName: "Artist",
  instrumental: true,
  syncedLyrics: null,
  plainLyrics: null,
};

beforeEach(() => {
  mock.getLyrics.mockReset();
  vi.spyOn(console, "error").mockImplementation(() => {});
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

async function load(id: string) {
  const hook = renderHook(() => useTrackLyrics(track(id), true));
  await act(async () => {});
  return hook.result.current;
}

it("asks for the track's metadata with its duration in seconds", async () => {
  mock.getLyrics.mockResolvedValueOnce(instrumental);
  await load("request");
  expect(mock.getLyrics).toHaveBeenCalledWith({
    track_name: "Song",
    artist_name: "Artist",
    album_name: "Album",
    duration: 182,
  });
});

it("shows an instrumental result as Instrumental, not as missing lyrics", async () => {
  mock.getLyrics.mockResolvedValueOnce(instrumental);
  const { lyrics, error } = await load("instrumental");
  expect(error).toBeNull();
  render(
    <PlayerLyricsLine
      lyrics={lyrics}
      loading={false}
      error={error}
      clock={{ currentTime: 0, duration: 180, position: () => 0 }}
      durationSeconds={180}
    />,
  );
  expect(screen.getByText("Instrumental")).toBeTruthy();
  expect(screen.queryByText("No lyrics found")).toBeNull();
});

it("reports the server's 404 as no lyrics and other failures as a load error", async () => {
  mock.getLyrics.mockRejectedValueOnce(new ApiError(404, "lyrics_not_found"));
  expect((await load("missing")).error).toBe("No lyrics found");
  mock.getLyrics.mockRejectedValueOnce(new ApiError(502, "bad gateway"));
  expect((await load("broken")).error).toBe("Couldn't load lyrics");
});

it("still treats a result without any text as no lyrics", async () => {
  mock.getLyrics.mockResolvedValueOnce({ ...instrumental, instrumental: false, plainLyrics: " " });
  expect(await load("blank")).toMatchObject({ lyrics: null, error: "No lyrics found" });
});

describe("provisional lyrics", () => {
  const provisional: LyricsResult = { ...instrumental, instrumental: false, plainLyrics: "Hi", provisional: true };
  const timed: LyricsResult = { ...instrumental, instrumental: false, syncedLyrics: "[00:01]Hi" };
  const open = async (id: string) => {
    const hook = renderHook(() => useTrackLyrics(track(id), true));
    await act(() => vi.advanceTimersByTimeAsync(0));
    return hook;
  };
  beforeEach(() => void vi.useFakeTimers());
  afterEach(() => void vi.useRealTimers());

  it("are replaced once the slow provider has answered", async () => {
    mock.getLyrics.mockResolvedValueOnce(provisional).mockResolvedValueOnce(timed);
    const { result, unmount } = await open("late");
    expect(result.current).toEqual({ lyrics: provisional, loading: false, error: null });
    await act(() => vi.advanceTimersByTimeAsync(10_000));
    expect(result.current).toEqual({ lyrics: timed, loading: false, error: null });
    unmount();
    expect((await open("late")).result.current.lyrics).toEqual(timed);
    expect(mock.getLyrics).toHaveBeenCalledTimes(2);
  });

  it("stay up when asking again fails, and aren't kept for the next time", async () => {
    mock.getLyrics
      .mockResolvedValueOnce(provisional)
      .mockRejectedValueOnce(new ApiError(502, "bad gateway"))
      .mockResolvedValueOnce(timed);
    const { result, unmount } = await open("still-slow");
    await act(() => vi.advanceTimersByTimeAsync(60_000));
    expect(result.current).toEqual({ lyrics: provisional, loading: false, error: null });
    expect(mock.getLyrics).toHaveBeenCalledTimes(2);
    unmount();
    expect((await open("still-slow")).result.current.lyrics).toEqual(timed);
  });

  it("aren't asked for again after the lyrics are closed", async () => {
    mock.getLyrics.mockResolvedValueOnce(provisional);
    (await open("closed")).unmount();
    await act(() => vi.advanceTimersByTimeAsync(60_000));
    expect(mock.getLyrics).toHaveBeenCalledTimes(1);
  });
});
