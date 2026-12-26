import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "../src/api-transport";
import { api, type LyricsResult } from "../src/api";
import {
  activeLineIndex,
  activeLyric,
  fetchLyrics,
  lyricsContent,
  lyricsErrorMessage,
  lyricsRequest,
  lyricsTimingDuration,
  parsePlainLyrics,
  parseSyncedLyrics,
  type SyncedLine,
} from "../src/lyrics";

/** The word highlighted at `at`, with `line` followed by `next`. */
function wordAt(line: SyncedLine, next: SyncedLine | undefined, at: number, duration: number) {
  return activeLyric(next ? [line, next] : [line], at, duration).word;
}

describe("lyrics", () => {
  it("parses repeated timestamps, fractions, and section labels in time order", () => {
    expect(
      parseSyncedLyrics(
        "[ar:Artist]\n[01:02.34][00:01.5] Hello \n[00:02.003][Chorus]\n[00:03.0]   ",
      ),
    ).toEqual([
      { time: 1.5, text: "Hello", section: false },
      { time: 2.003, text: "[Chorus]", section: true },
      { time: 62.34, text: "Hello", section: false },
    ]);
    expect(parseSyncedLyrics(null)).toEqual([]);
    expect(parsePlainLyrics("\n [Verse] \n Hello \n\n")).toEqual([
      { text: "[Verse]", section: true },
      { text: "Hello", section: false },
    ]);
  });

  it("selects the last timestamp reached, including ties and backwards seeks", () => {
    const lines = parseSyncedLyrics("[00:01]A\n[00:02]B\n[00:02]C");
    expect(activeLineIndex(lines, 0)).toBe(-1);
    expect(activeLineIndex(lines, 2)).toBe(2);
    expect(activeLineIndex(lines, 100)).toBe(2);
    expect(activeLineIndex(lines, 1)).toBe(0);
    expect(activeLineIndex([], 10)).toBe(-1);
  });

  it("weights word timing by length and has no word before the line", () => {
    const line = { time: 10, text: "a longer", section: false };
    const next = { ...line, time: 14 };
    expect(wordAt(line, next, 0, 30)).toBeNull();
    expect(wordAt(line, next, 10, 30)).toBe(0);
    expect(wordAt(line, next, 10.5, 30)).toBe(0);
    expect(wordAt(line, next, 11, 30)).toBe(1);
    expect(wordAt(line, undefined, 100, 30)).toBe(1);
    expect(wordAt({ ...line, text: " " }, next, 11, 30)).toBeNull();
    expect(wordAt({ ...line, section: true }, next, 11, 30)).toBeNull();
  });

  it("says when the line or word changes next", () => {
    const lines = [
      { time: 10, text: "all sung early", section: false, wordTimes: [10, null, 10.6] },
      { time: 12, text: "[Chorus]", section: true },
      { time: 14, text: "a longer", section: false },
    ];
    const until = (at: number) => activeLyric(lines, at, 30).until;
    expect([0, 10, 10.6, 12].map(until)).toEqual([10, 10.6, 12, 14]);
    // Estimated words change too, and nothing does after the last.
    const estimated = until(14);
    expect(estimated).toBeGreaterThan(14);
    expect(activeLyric(lines, estimated, 30)).toEqual({ line: 2, word: 1, until: Infinity });
    expect(activeLyric([], 5, 30)).toEqual({ line: -1, word: null, until: Infinity });
  });

  it("handles final lines, punctuation, Unicode, and overlapping timestamps", () => {
    const line = { time: 10, text: "你好 !!!", section: false };
    expect(wordAt(line, undefined, 100, 11)).toBe(1);
    expect(wordAt(line, { ...line, time: 10.3 }, 10.2, 10)).toBe(1);
    // The later of two lines at the same time.
    expect(activeLyric([line, { ...line }], 10.2, 10)).toMatchObject({ line: 1 });
  });

  it("follows real word times instead of the gap to the next line", () => {
    // Sung in the first second, then a long break before the next line.
    const line = { time: 10, text: "all sung early", section: false, wordTimes: [10, 10.3, 10.6] };
    const next = { ...line, time: 30 };
    expect([10, 10.29, 10.3, 10.6, 25].map((at) => wordAt(line, next, at, 60))).toEqual([
      0, 0, 1, 2, 2,
    ]);
    // A backing vocal under the lead is passed over.
    const backed = { ...line, wordTimes: [10, null, 10.6] };
    expect([10, 10.5, 10.6].map((at) => wordAt(backed, next, at, 60))).toEqual([0, 0, 2]);
    expect(wordAt({ ...line, wordTimes: [10, 10.3, null] }, next, 25, 60)).toBe(1);
    const opening = { ...line, wordTimes: [null, 10.3, 10.6] };
    expect([10, 10.3, 10.6].map((at) => wordAt(opening, next, at, 60))).toEqual([1, 1, 2]);
    // Times that don't fit the words are no better than none.
    const { wordTimes: _, ...untimed } = line;
    expect(wordAt({ ...line, wordTimes: [10, 10.3] }, next, 11, 60)).toBe(
      wordAt(untimed, next, 11, 60),
    );
  });
});

describe("lyricsRequest", () => {
  it("sends the track's metadata and its duration in whole seconds", () => {
    expect(
      lyricsRequest({ title: "Song", artist: "Artist", album_title: "Album", duration_ms: 181_600 }),
    ).toEqual({ track_name: "Song", artist_name: "Artist", album_name: "Album", duration: 182 });
  });

  it("leaves out a missing or zero duration", () => {
    expect(lyricsRequest({ title: "Song", duration_ms: 0 }).duration).toBeUndefined();
    expect(lyricsRequest({ title: "Song" }).duration).toBeUndefined();
  });
});

describe("fetchLyrics", () => {
  afterEach(() => void vi.restoreAllMocks());
  const lyrics = (fields: Partial<LyricsResult>): LyricsResult => ({ id: 1, trackName: "Song", artistName: "Artist", ...fields });
  const provisional = lyrics({ plainLyrics: "Hi", provisional: true });
  const request = { track_name: "Song" };

  it("asks once when the answer is final", async () => {
    const getLyrics = vi.spyOn(api, "getLyrics").mockResolvedValue(lyrics({ plainLyrics: "Hi" }));
    expect(await fetchLyrics(request)).toEqual({ lyrics: lyrics({ plainLyrics: "Hi" }) });
    expect(getLyrics.mock.calls).toEqual([[{ track_name: "Song", provisional: true }]]);
  });

  it.each<[string, LyricsResult | Error, LyricsResult]>([
    ["timed lyrics", lyrics({ syncedLyrics: "[00:01]Hi" }), lyrics({ syncedLyrics: "[00:01]Hi" })],
    ["the same lyrics, now final", lyrics({ plainLyrics: "Hi" }), lyrics({ plainLyrics: "Hi" })],
    ["nothing to read", lyrics({ instrumental: true }), provisional],
    ["an error", new ApiError(404, "lyrics_not_found"), provisional],
  ])("waits for the slow provider after provisional lyrics: %s", async (_, answer, want) => {
    const getLyrics = vi.spyOn(api, "getLyrics").mockResolvedValueOnce(provisional);
    if (answer instanceof Error) getLyrics.mockRejectedValueOnce(answer);
    else getLyrics.mockResolvedValueOnce(answer);
    const { lyrics: first, later } = await fetchLyrics(request);
    expect(first).toEqual(provisional);
    expect(await later).toEqual(want);
    expect(getLyrics.mock.calls[1]).toEqual([request]);
  });
});

describe("lyricsContent", () => {
  const result = (fields: Partial<LyricsResult>): LyricsResult => ({
    id: 1,
    trackName: "Song",
    artistName: "Artist",
    ...fields,
  });

  it("recognises an instrumental result that carries no text", () => {
    // The web cached this shape as a miss and showed "No lyrics found".
    expect(lyricsContent(result({ instrumental: true }))).toEqual({ kind: "instrumental" });
    expect(
      lyricsContent(result({ instrumental: true, plainLyrics: "la la" })).kind,
    ).toBe("instrumental");
  });

  it("prefers synced lines and falls back to plain ones", () => {
    const synced = lyricsContent(result({ syncedLyrics: "[00:01]Hi", plainLyrics: "Hi" }));
    expect(synced).toEqual({ kind: "synced", lines: [{ time: 1, text: "Hi", section: false }] });
    // Synced text without a usable timestamp is not synced lyrics.
    const plain = lyricsContent(result({ syncedLyrics: "no stamps", plainLyrics: "Hi" }));
    expect(plain).toEqual({ kind: "plain", lines: [{ text: "Hi", section: false }] });
  });

  it("prefers word-timed lines", () => {
    const content = lyricsContent(
      result({
        syncedLyrics: "[00:01]Hi there",
        wordLyrics: [
          { time: 1, text: "Hi there", words: [1, 1.4] },
          { time: 2, text: "[Chorus]" },
        ],
      }),
    );
    expect(content).toEqual({
      kind: "synced",
      lines: [
        { time: 1, text: "Hi there", section: false, wordTimes: [1, 1.4] },
        { time: 2, text: "[Chorus]", section: true },
      ],
    });
    expect(lyricsContent(result({ syncedLyrics: "[00:01]Hi", wordLyrics: [] })).kind).toBe("synced");
  });

  it("ignores a wordLyrics field that isn't ours", () => {
    const lines = [{ time: 1, text: "Hi", section: false }];
    for (const wordLyrics of ["unavailable", {}, [null], [{ time: "1", text: "Hi" }], [{ time: 1 }]]) {
      expect(
        lyricsContent(result({ syncedLyrics: "[00:01]Hi", wordLyrics: wordLyrics as never })),
      ).toEqual({ kind: "synced", lines });
    }
    // Bad word times cost a line its word highlight, and are no reason to
    // prefer the field when no other line has any.
    const good = { time: 2, text: "Bye", words: [2] };
    for (const words of [["1"], [], [null], [1, 2]]) {
      const bad = { time: 1, text: "Hi", words };
      expect(lyricsContent(result({ wordLyrics: [bad, good] as never }))).toEqual({
        kind: "synced",
        lines: [...lines, { time: 2, text: "Bye", section: false, wordTimes: [2] }],
      });
      expect(
        lyricsContent(result({ plainLyrics: "Hi", wordLyrics: [bad] as never })).kind,
      ).toBe("plain");
    }
  });

  it("treats a missing result or blank text as no lyrics", () => {
    expect(lyricsContent(null)).toEqual({ kind: "none" });
    expect(lyricsContent(result({ syncedLyrics: "", plainLyrics: "  \n " }))).toEqual({ kind: "none" });
  });
});

describe("lyricsErrorMessage", () => {
  it("reports the server's 404 as no lyrics and anything else as a load failure", () => {
    expect(lyricsErrorMessage(new ApiError(404, "lyrics_not_found"))).toBe("No lyrics found");
    expect(lyricsErrorMessage(new ApiError(502, "bad gateway"))).toBe("Couldn't load lyrics");
    expect(lyricsErrorMessage(new TypeError("Network request failed"))).toBe("Couldn't load lyrics");
  });
});

describe("lyricsTimingDuration", () => {
  it("uses the track's duration before the player's", () => {
    expect(lyricsTimingDuration({ duration_ms: 200_000 }, 150)).toBe(200);
    expect(lyricsTimingDuration({ duration_ms: 0 }, 150)).toBe(150);
    expect(lyricsTimingDuration(null, 150)).toBe(150);
  });

  it("never returns less than a second", () => {
    expect(lyricsTimingDuration({ duration_ms: 400 }, 150)).toBe(1);
    expect(lyricsTimingDuration(null, 0)).toBe(1);
    expect(lyricsTimingDuration(null, Number.NaN)).toBe(1);
  });
});
