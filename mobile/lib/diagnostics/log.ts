import { Directory, File, Paths } from "expo-file-system";

/**
 * On-disk diagnostics log — the thing you read when a download keeps failing
 * and the app is not in front of you.
 *
 * JSONL, append-only. `File.write(..., { append: true })` is a *synchronous*
 * native append, which is the whole reason this lives on disk rather than in
 * AsyncStorage: failures are reported from native background-download
 * callbacks, and iOS can suspend the process the moment one returns. A sync
 * append has always landed by then; an awaited AsyncStorage write (which also
 * rewrites the entire blob) can be cut off mid-flight.
 *
 * Entries are structured objects, not formatted strings, so the viewer can
 * filter and group them and new fields can be added without invalidating old
 * lines — hence the `v` stamp on every entry.
 *
 * Nothing here may throw: a log write failing must never fail a download.
 *
 * Ambient context (connectivity, app lifecycle, build identity) is injected by
 * `DownloadsProvider` rather than imported. That keeps this module's only
 * dependency `expo-file-system`, so the stores that log can still be unit
 * tested against an in-memory filesystem.
 */

const DIR_NAME = "diagnostics";
const CURRENT = "log.jsonl";
const ARCHIVE = "log.1.jsonl";
/** Rotate past this; with one archive the log is bounded at roughly twice it. */
const MAX_BYTES = 512 * 1024;
/**
 * A repeating failure is one line plus a count, not one line per attempt.
 * Auto-download re-enqueues every missing track on each foreground, reconnect
 * and playlist render, so without this a single broken track would push
 * everything else out of the file within a day.
 */
const DUPLICATE_WINDOW_MS = 5 * 60_000;
/** Keeps the suppression map from growing with a large library. */
const MAX_SUPPRESSED_KEYS = 400;
/**
 * Scopes whose entries are one-off records rather than retried failures.
 * Every playback line carries a fresh state snapshot, so it would never match
 * a duplicate and would only fill the suppression map.
 */
const UNSUPPRESSED_SCOPES: ReadonlySet<LogScope> = new Set(["playback", "session"]);
/** Server error bodies are captured to diagnose, not to archive. */
export const BODY_PROBE_BYTES = 512;
const ENTRY_VERSION = 1;

export type LogScope =
  | "download"
  | "auto-sync"
  | "cover"
  | "store"
  | "session"
  | "playback"
  | "siri";
export type LogLevel = "info" | "warn" | "error";

export interface LogEntry {
  /** Entry schema version; old lines stay parseable as fields are added. */
  v: number;
  at: number;
  scope: LogScope;
  level: LogLevel;
  /** Stable machine-readable key (`task-error`, `not-audio`, …) — the viewer
   *  groups on this, so it must not embed variable detail. */
  event: string;
  message: string;
  trackId?: string;
  /** "Artist — Title" at the time of the attempt. */
  title?: string;
  source?: string;
  playlistId?: string;
  owner?: string;
  url?: string;
  /** Only present on `fetch`-based paths — the native downloader never
   *  surfaces the HTTP status, which is why bodies are quoted instead. */
  status?: number;
  contentType?: string;
  bytes?: number;
  /** Native downloader error code (NSURLError / DownloadManager reason). */
  errorCode?: number;
  /** Quoted head of a response that wasn't audio — usually the server's own
   *  error text, which is the fastest route to the matching server log line. */
  body?: string;
  /** Attempts collapsed into this line, when duplicates were suppressed. */
  attempt?: number;
  net?: "online" | "offline";
  /** App lifecycle at the time of the entry — `background` is how you tell a
   *  failure happened during an unattended sync. */
  appState?: string;
}

export type LogInput = Omit<
  LogEntry,
  "v" | "at" | "attempt" | "net" | "appState"
>;

/** Ambient state stamped onto every entry, supplied by the host app. */
export interface LogContext {
  net?: "online" | "offline";
  appState?: string;
}

/** A null entry means the current view must be reloaded after rotation/clear. */
type Listener = (entry: LogEntry | null) => void;

class DiagnosticsLog {
  private listeners = new Set<Listener>();
  private version = 0;
  private problems: { current: number; archive: number } | null = null;
  /** key -> when the window closes, and how many hits it swallowed. */
  private suppressed = new Map<string, { until: number; count: number }>();
  private sessionLogged = false;
  /**
   * The open log file and its size, kept in memory so an append is one native
   * call rather than four (directory check, file check, size, append).
   * Playback logs from the JS thread on every state change, so this matters.
   * Null until the first write, and after rotation, clearing or a failure.
   */
  private current: { file: File; bytes: number } | null = null;
  private context: (() => LogContext) | null = null;
  private describeBuild: (() => string) | null = null;

  subscribe = (listener: Listener): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  getVersion = (): number => this.version;

  /**
   * Supply the ambient state stamped onto each entry — read at write time, so
   * an entry recorded from a background callback reports the state it actually
   * happened in.
   *
   * `describeBuild` produces the one-per-process session line. Both are
   * injected because they come from `react-native` / `expo-updates`, which the
   * stores that call into here must stay unit-testable without.
   */
  configure(options: {
    context?: () => LogContext;
    describeBuild?: () => string;
  }): void {
    if (options.context) this.context = options.context;
    if (options.describeBuild) this.describeBuild = options.describeBuild;
  }

  /** Record one event. Safe to call from any thread/callback; never throws. */
  append(input: LogInput): void {
    try {
      const now = Date.now();
      let attempt: number | undefined;
      if (!UNSUPPRESSED_SCOPES.has(input.scope) && input.event !== "downloaded") {
        const key = `${input.event}|${input.trackId ?? ""}|${input.message}`;
        const seen = this.suppressed.get(key);
        if (seen && now < seen.until) {
          seen.count += 1;
          return;
        }
        attempt = seen && seen.count > 0 ? seen.count + 1 : undefined;
        // Evict the least recently inserted key in constant time, including
        // bursts where all 400 keys are still inside the duplicate window.
        if (seen) this.suppressed.delete(key);
        else if (this.suppressed.size >= MAX_SUPPRESSED_KEYS) {
          this.suppressed.delete(this.suppressed.keys().next().value!);
        }
        this.suppressed.set(key, { until: now + DUPLICATE_WINDOW_MS, count: 0 });
      }

      this.writeSessionHeader();
      this.write({
        ...input,
        ...this.context?.(),
        v: ENTRY_VERSION,
        at: now,
        attempt,
      });
    } catch {
      // Diagnostics must never take a download down with them.
    }
  }

  private async text(name: string): Promise<string> {
    try {
      return await new File(this.dir, name).text();
    } catch {
      return "";
    }
  }

  /** Read asynchronously, yielding while parsing older entries. An interrupted
   * final line must never hide the preceding intact entries. */
  async read(): Promise<LogEntry[]> {
    const entries: LogEntry[] = [];
    const texts = await Promise.all([this.text(ARCHIVE), this.text(CURRENT)]);
    for (const text of texts) {
      for (const line of text.split("\n")) {
        if (!line) continue;
        try {
          entries.push(JSON.parse(line) as LogEntry);
        } catch {
          continue;
        }
        if (entries.length % 256 === 0) await new Promise((resolve) => setTimeout(resolve, 0));
      }
    }
    return entries.reverse();
  }

  /** Keep parsed entries only for a mounted viewer. After the initial read
   * normal updates consist exclusively of new lines, batched for rendering. */
  watch(onEntries: (entries: LogEntry[]) => void): () => void {
    let rows: LogEntry[] | null = null;
    let pending: LogEntry[] = [];
    let timer: ReturnType<typeof setTimeout> | undefined;
    let disposed = false;
    let loading = false;
    const flush = async () => {
      timer = undefined;
      if (disposed || loading) return;
      if (rows === null) {
        const version = this.version;
        loading = true;
        const initial = await this.read();
        loading = false;
        if (disposed) return;
        // A rotation or append may have raced the read. Never double-count it.
        if (version !== this.version) {
          schedule();
          return;
        }
        rows = initial;
      } else {
        rows = [...pending.reverse(), ...rows];
      }
      pending = [];
      onEntries(rows);
    };
    const schedule = () => { timer ??= setTimeout(() => void flush(), 250); };
    const unsubscribe = this.subscribe((entry) => {
      if (!entry) rows = null;
      else if (rows) pending.push(entry);
      schedule();
    });
    void flush();
    return () => {
      disposed = true;
      unsubscribe();
      clearTimeout(timer);
    };
  }

  /** Read once per process, then maintain counts as files change. */
  async problemCount(): Promise<number> {
    while (!this.problems) {
      const version = this.version;
      const [current, archive] = await Promise.all([this.text(CURRENT), this.text(ARCHIVE)]);
      if (this.version !== version) continue;
      const problems = (text: string) =>
        occurrences(text, '"level":"error"') + occurrences(text, '"level":"warn"');
      this.problems = { current: problems(current), archive: problems(archive) };
    }
    return this.problems.current + this.problems.archive;
  }

  /** Bytes on disk across both files. Cheap enough for a settings row. */
  sizeBytes(): number {
    let total = 0;
    for (const name of [CURRENT, ARCHIVE]) {
      try {
        total += new File(this.dir, name).size || 0;
      } catch {
        // Missing file contributes nothing.
      }
    }
    return total;
  }

  /** Drop everything. The next entry re-writes the session header, so a
   *  cleared log still identifies the build it came from. */
  clear(): void {
    this.current = null;
    for (const name of [CURRENT, ARCHIVE]) {
      try {
        const file = new File(this.dir, name);
        if (file.exists) file.delete();
      } catch {
        // Best effort; a file we can't delete is still capped by rotation.
      }
    }
    this.suppressed.clear();
    this.sessionLogged = false;
    this.problems = { current: 0, archive: 0 };
    this.emit(null);
  }

  // ── internals ─────────────────────────────────────────────────────────────
  private get dir(): Directory {
    return new Directory(Paths.document, DIR_NAME);
  }

  private currentFile(): File {
    const dir = this.dir;
    if (!dir.exists) dir.create({ intermediates: true, idempotent: true });
    const file = new File(dir, CURRENT);
    if (!file.exists) file.create({ intermediates: true });
    return file;
  }

  private write(entry: LogEntry): void {
    const line = `${JSON.stringify(entry)}\n`;
    try {
      this.appendLine(line);
    } catch {
      // The cached handle may be stale (file removed underneath us); retry
      // once from scratch, and let a second failure reach append()'s catch.
      this.current = null;
      this.appendLine(line);
    }
    if (this.problems && entry.level !== "info") this.problems.current++;
    this.emit(entry);
  }

  private appendLine(line: string): void {
    if (!this.current) {
      const file = this.currentFile();
      this.current = { file, bytes: file.size };
    }
    if (this.current.bytes > MAX_BYTES) {
      this.current = null;
      this.rotate();
      this.current = { file: this.currentFile(), bytes: 0 };
    }
    this.current.file.write(line, { append: true });
    this.current.bytes += utf8Length(line);
  }

  private rotate(): void {
    const dir = this.dir;
    try {
      const archive = new File(dir, ARCHIVE);
      if (archive.exists) archive.delete();
      new File(dir, CURRENT).moveSync(archive);
      if (this.problems) this.problems = { current: 0, archive: this.problems.current };
    } catch {
      this.problems = null;
      // If the archive swap fails, drop the current file rather than letting
      // it grow without bound.
      try {
        const file = new File(dir, CURRENT);
        if (file.exists) file.delete();
      } catch {
        // Nothing further to try.
      }
    }
    this.emit(null);
  }

  /** One line per process describing the build, so a copied-out log is
   *  self-identifying without repeating this on every entry. */
  private writeSessionHeader(): void {
    if (this.sessionLogged) return;
    this.sessionLogged = true;
    this.write({
      ...this.context?.(),
      v: ENTRY_VERSION,
      at: Date.now(),
      scope: "session",
      level: "info",
      event: "session-start",
      message: this.describeBuild?.() ?? "unidentified build",
    });
  }

  private emit(entry: LogEntry | null): void {
    this.version += 1;
    for (const listener of this.listeners) listener(entry);
  }
}

export const diagnosticsLog = new DiagnosticsLog();

/** UTF-8 encoded length, so the rotation cap tracks bytes on disk. */
function utf8Length(text: string): number {
  let bytes = 0;
  for (let i = 0; i < text.length; i += 1) {
    const code = text.charCodeAt(i);
    if (code < 0x80) bytes += 1;
    else if (code < 0x800) bytes += 2;
    else if (code >= 0xd800 && code <= 0xdbff) {
      // Surrogate pair: one 4-byte code point.
      bytes += 4;
      i += 1;
    } else bytes += 3;
  }
  return bytes;
}

function occurrences(haystack: string, needle: string): number {
  let count = 0;
  let index = haystack.indexOf(needle);
  while (index !== -1) {
    count += 1;
    index = haystack.indexOf(needle, index + needle.length);
  }
  return count;
}

/**
 * Printable-ASCII rendering of a response head. Server errors here are plain
 * text ("not found", "file missing on disk"), and decoding them this way avoids
 * depending on `TextDecoder`, which isn't guaranteed across Hermes versions.
 */
export function asciiSnippet(
  bytes: Uint8Array,
  max = BODY_PROBE_BYTES,
): string {
  const limit = Math.min(bytes.length, max);
  let out = "";
  for (let i = 0; i < limit; i += 1) {
    const byte = bytes[i]!;
    out += byte >= 0x20 && byte < 0x7f ? String.fromCharCode(byte) : ".";
  }
  return out.trim();
}

/** One-line description of a thrown value, for log messages. */
export function describeError(error: unknown, fallback = "unknown error"): string {
  if (error instanceof Error) return error.message || error.name;
  if (typeof error === "string" && error) return error;
  return fallback;
}

/** Short human label for a track, for log lines and the viewer. */
export function trackLabel(track?: {
  title?: string;
  artist?: string;
}): string | undefined {
  if (!track?.title) return undefined;
  return track.artist ? `${track.artist} — ${track.title}` : track.title;
}
