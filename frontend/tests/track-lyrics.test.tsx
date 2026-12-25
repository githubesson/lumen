import { act, cleanup, render, renderHook, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi, type MockInstance } from "vitest";
import { ApiError, api, type LyricsResult, type TrackListItem } from "@music-library/core";
import PlayerLyricsLine from "../src/components/PlayerLyricsLine";
import { lyricsCacheKey, peekLyricsCache } from "../src/lib/lyricsCache";
import { useTrackLyrics } from "../src/lib/useTrackLyrics";

let getLyrics: MockInstance<typeof api.getLyrics>;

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
  getLyrics = vi.spyOn(api, "getLyrics");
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
  getLyrics.mockResolvedValueOnce(instrumental);
  await load("request");
  expect(getLyrics).toHaveBeenCalledWith({
    track_name: "Song",
    artist_name: "Artist",
    album_name: "Album",
    duration: 182,
    provisional: true,
  });
});

it("shows an instrumental result as Instrumental, not as missing lyrics", async () => {
  getLyrics.mockResolvedValueOnce(instrumental);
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
  getLyrics.mockRejectedValueOnce(new ApiError(404, "lyrics_not_found"));
  expect((await load("missing")).error).toBe("No lyrics found");
  getLyrics.mockRejectedValueOnce(new ApiError(502, "bad gateway"));
  expect((await load("broken")).error).toBe("Couldn't load lyrics");
});

it("still treats a result without any text as no lyrics", async () => {
  getLyrics.mockResolvedValueOnce({ ...instrumental, instrumental: false, plainLyrics: " " });
  expect(await load("blank")).toMatchObject({ lyrics: null, error: "No lyrics found" });
});

describe("provisional lyrics", () => {
  const provisional: LyricsResult = { ...instrumental, instrumental: false, plainLyrics: "Hi", provisional: true };
  const timed: LyricsResult = { ...instrumental, instrumental: false, syncedLyrics: "[00:01]Hi" };
  const open = async (id: string) => {
    const hook = renderHook(() => useTrackLyrics(track(id), true));
    await act(async () => {});
    return hook;
  };
  /** Answers with provisional lyrics and then, when told to, with something else. */
  const slowProvider = () => {
    let answer!: (result: LyricsResult | Promise<never>) => void;
    getLyrics
      .mockResolvedValueOnce(provisional)
      .mockReturnValueOnce(new Promise((resolve) => (answer = resolve)));
    return (result: LyricsResult | Promise<never>) => act(async () => answer(result));
  };

  it("are replaced in every open view once the slow provider has answered", async () => {
    const answer = slowProvider();
    const first = await open("late");
    expect(first.result.current).toEqual({ lyrics: provisional, loading: false, error: null });
    const second = await open("late");
    expect(second.result.current).toEqual({ lyrics: provisional, loading: false, error: null });
    await answer(timed);
    expect(first.result.current).toEqual({ lyrics: timed, loading: false, error: null });
    expect(second.result.current).toEqual(first.result.current);
    expect(peekLyricsCache(lyricsCacheKey(track("late")))).toEqual({ status: "hit", lyrics: timed });
    expect(getLyrics).toHaveBeenCalledTimes(2);
  });

  it.each([
    ["fails", () => Promise.reject(new ApiError(502, "bad gateway"))],
    ["has nothing to read", () => instrumental],
  ])("stay up when the slow provider %s, and aren't kept for the next time", async (name, result) => {
    const answer = slowProvider();
    const { result: view } = await open(name);
    await answer(result());
    expect(view.current).toEqual({ lyrics: provisional, loading: false, error: null });
    getLyrics.mockResolvedValueOnce(timed);
    expect((await open(name)).result.current.lyrics).toEqual(timed);
  });

  it("don't replace another song's lyrics", async () => {
    const answer = slowProvider();
    const view = renderHook(({ id }) => useTrackLyrics(track(id), true), { initialProps: { id: "left" } });
    await act(async () => {});
    getLyrics.mockResolvedValueOnce(instrumental);
    await act(async () => view.rerender({ id: "current" }));
    await answer(timed);
    expect(view.result.current.lyrics).toEqual(instrumental);
  });
});
