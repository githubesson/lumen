import { api, type LyricsResult, type TrackListItem } from "./api";
import { ApiError } from "./api-transport";

export interface SyncedLine {
  time: number;
  text: string;
  section: boolean;
  /**
   * Start of each word, in seconds, or null for a backing vocal that never
   * takes the highlight from the lead. Missing when only the line is timed.
   */
  wordTimes?: (number | null)[];
}

export interface PlainLine {
  text: string;
  section: boolean;
}

/** A line such as "[Chorus]", which names a part of the song. */
function isSectionLabel(text: string): boolean {
  return /^\[[^\]]+\]$/.test(text);
}

function lyricWords(text: string): string[] {
  return text.trim().split(/\s+/).filter(Boolean);
}

export function parseSyncedLyrics(text?: string | null): SyncedLine[] {
  if (!text) return [];
  const lines: SyncedLine[] = [];
  for (const rawLine of text.split("\n")) {
    const lyricText = rawLine
      .replace(/\[\d{1,3}:\d{2}(?:\.\d{1,3})?\]/g, "")
      .trim();
    for (const stamp of rawLine.matchAll(
      /\[(\d{1,3}):(\d{2})(?:\.(\d{1,3}))?\]/g,
    )) {
      const time =
        Number(stamp[1]) * 60 +
        Number(stamp[2]) +
        Number(`0.${(stamp[3] ?? "0").padEnd(3, "0")}`);
      if (Number.isFinite(time) && lyricText) {
        lines.push({
          time,
          text: lyricText,
          section: isSectionLabel(lyricText),
        });
      }
    }
  }
  return lines.sort((a, b) => a.time - b.time);
}

export function parsePlainLyrics(text?: string | null): PlainLine[] {
  if (!text) return [];
  return text
    .split("\n")
    .map((line) => line.trim())
    .filter(Boolean)
    .map((line) => ({ text: line, section: isSectionLabel(line) }));
}

export function activeLineIndex(
  lines: SyncedLine[],
  currentTime: number,
): number {
  // parseSyncedLyrics sorts timestamps. Find the last one at or before
  // the playhead, including duplicate timestamps and backward seeks.
  let low = 0;
  let high = lines.length;
  while (low < high) {
    const mid = Math.floor((low + high) / 2);
    if (lines[mid]!.time > currentTime) high = mid;
    else low = mid + 1;
  }
  return low - 1;
}

/**
 * When each word of a line starts, in seconds: its real word times when it has
 * them, else a guess that spreads the words over the time to the next line.
 */
function wordStarts(
  line: SyncedLine,
  next: SyncedLine | undefined,
  duration: number,
): (number | null)[] {
  const words = lyricWords(line.text);
  if (line.wordTimes?.length === words.length) return line.wordTimes;
  const estimatedTail = Math.min(
    8,
    Math.max(1.2, line.text.replace(/\s+/g, "").length * 0.085),
  );
  const end = next
    ? Math.max(next.time, line.time + 0.2)
    : Math.max(Math.min(duration, line.time + estimatedTail), line.time + 0.2);
  const lineDuration = Math.max(0.2, end - line.time);
  const weights = words.map((word) =>
    Math.max(1, word.replace(/[^\p{L}\p{N}]/gu, "").length || word.length),
  );
  const totalWeight = Math.max(
    1,
    weights.reduce((sum, value) => sum + value, 0),
  );
  const minSlice = Math.min(0.14, lineDuration / words.length);
  const distributableDuration = Math.max(
    0,
    lineDuration - minSlice * words.length,
  );
  let start = line.time;
  return weights.map((weight) => {
    const current = start;
    start += minSlice + (weight / totalWeight) * distributableDuration;
    return current;
  });
}

/** The last word to have started. Until the first is due, it is the one to follow. */
function activeWord(starts: (number | null)[], currentTime: number): number | null {
  if (!starts.length) return null;
  let active = Math.max(0, starts.findIndex((time) => time !== null));
  starts.forEach((time, index) => {
    if (time !== null && time <= currentTime) active = index;
  });
  return active;
}

/** Where playback is in synced lyrics. */
export interface ActiveLyric {
  /** Index of the current line, or -1 before the first one. */
  line: number;
  /** Index of the word being sung in it, or null in a section label. */
  word: number | null;
  /** When the line or word changes next, in seconds; Infinity if it doesn't. */
  until: number;
}

export function activeLyric(
  lines: SyncedLine[],
  currentTime: number,
  duration: number,
): ActiveLyric {
  const index = activeLineIndex(lines, currentTime);
  const line = lines[index];
  const next = lines[index + 1];
  const starts = line && !line.section ? wordStarts(line, next, duration) : [];
  let until = next?.time ?? Infinity;
  for (const time of starts) {
    if (time !== null && time > currentTime) until = Math.min(until, time);
  }
  return { line: index, word: activeWord(starts, currentTime), until };
}

/** Query for `api.getLyrics`. The duration lets the server pick the matching recording. */
export function lyricsRequest(
  track: Pick<TrackListItem, "title" | "artist" | "album_title"> & { duration_ms?: number },
): { track_name: string; artist_name?: string; album_name?: string; duration?: number } {
  return {
    track_name: track.title,
    artist_name: track.artist,
    album_name: track.album_title,
    duration:
      track.duration_ms && track.duration_ms > 0
        ? Math.round(track.duration_ms / 1000)
        : undefined,
  };
}

/** How much a result has to show: word timings beat line timings, which beat plain text. */
export function lyricsDetail(result: LyricsResult): number {
  const content = lyricsContent(result);
  if (content.kind === "synced") return content.lines.some((line) => line.wordTimes) ? 3 : 2;
  return content.kind === "plain" ? 1 : 0;
}

/** `found`, unless `shown` has more to show. */
export function betterLyrics(shown: LyricsResult | undefined, found: LyricsResult): LyricsResult {
  return shown && lyricsDetail(found) < lyricsDetail(shown) ? shown : found;
}

/**
 * Lyrics for a song. When a provider is slow they are provisional, and `later`
 * gives what the server has once it has waited for it. If that is worse or
 * nothing, it gives the same lyrics, still provisional.
 */
export async function fetchLyrics(
  request: ReturnType<typeof lyricsRequest>,
): Promise<{ lyrics: LyricsResult; later?: Promise<LyricsResult> }> {
  const lyrics = await api.getLyrics({ ...request, provisional: true });
  if (!lyrics.provisional) return { lyrics };
  const later = api.getLyrics(request).then(
    (found) => betterLyrics(lyrics, found),
    () => lyrics,
  );
  return { lyrics, later };
}

/**
 * The lines of `wordLyrics`, if any has usable word times. The server passes
 * some providers' replies on as they are, so a field of that name that isn't
 * ours counts as missing.
 */
function wordTimedLines(value: unknown): SyncedLine[] {
  if (!Array.isArray(value)) return [];
  const lines: SyncedLine[] = [];
  for (const line of value) {
    if (typeof line?.time !== "number" || typeof line.text !== "string") return [];
    const { time, text, words } = line;
    const usable =
      Array.isArray(words) &&
      words.length === lyricWords(text).length &&
      words.every((word) => word === null || typeof word === "number") &&
      words.some((word) => word !== null);
    lines.push({ time, text, section: isSectionLabel(text), ...(usable ? { wordTimes: words } : {}) });
  }
  return lines.some((line) => line.wordTimes) ? lines : [];
}

/** What a lyrics result has to show, with its parsed lines. */
export type LyricsContent =
  | { kind: "synced"; lines: SyncedLine[] }
  | { kind: "plain"; lines: PlainLine[] }
  | { kind: "instrumental" }
  | { kind: "none" };

/**
 * Classify a lyrics result. An instrumental flag wins over any text (it
 * usually arrives without any); word-timed lines are preferred over synced
 * ones, and those over plain ones. Text that parses to no lines counts as
 * missing.
 */
export function lyricsContent(result: LyricsResult | null | undefined): LyricsContent {
  if (!result) return { kind: "none" };
  if (result.instrumental) return { kind: "instrumental" };
  const timed = wordTimedLines(result.wordLyrics);
  if (timed.length) return { kind: "synced", lines: timed };
  const synced = parseSyncedLyrics(result.syncedLyrics);
  if (synced.length) return { kind: "synced", lines: synced };
  const plain = parsePlainLyrics(result.plainLyrics);
  if (plain.length) return { kind: "plain", lines: plain };
  return { kind: "none" };
}

export const LYRICS_NOT_FOUND_MESSAGE = "No lyrics found";
const LYRICS_LOAD_ERROR_MESSAGE = "Couldn't load lyrics";

/**
 * Message for a failed lyrics request. The server answers 404 when no
 * provider has lyrics for the track, which is "none" rather than a failure.
 */
export function lyricsErrorMessage(error: unknown): string {
  return error instanceof ApiError && error.status === 404
    ? LYRICS_NOT_FOUND_MESSAGE
    : LYRICS_LOAD_ERROR_MESSAGE;
}

/**
 * Track length, in seconds, that word highlighting is timed against: the
 * track's own duration, else the player's, and never under a second.
 */
export function lyricsTimingDuration(
  track: { duration_ms?: number } | null | undefined,
  playerDuration: number,
): number {
  const trackSeconds = (track?.duration_ms ?? 0) / 1000;
  if (trackSeconds > 0) return Math.max(1, trackSeconds);
  return playerDuration > 1 ? playerDuration : 1;
}
