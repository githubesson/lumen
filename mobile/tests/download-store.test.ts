/**
 * Owner-accounting tests for the offline download store. The native layers
 * (expo-file-system, background-downloader, cookies, AsyncStorage) are
 * faked in-memory; the store itself is the real module under test.
 */
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { QueryClient } from "@tanstack/react-query";
import type { PlaylistTracks, TrackListItem } from "@music-library/core";
import { completeHandler, createDownloadTask, getExistingDownloadTasks } from "@kesha-antonov/react-native-background-downloader";
import type { downloadStore as storeType } from "../lib/downloads/download-store";

// ── Shared fake state (hoisted so vi.mock factories can read it) ────────────
const h = vi.hoisted(() => {
  interface FakeTask {
    id: string;
    destination: string;
    stop: () => Promise<void>;
    metadata?: { owners?: string[]; track?: unknown };
    cbs: {
      begin?: (args: { headers: Record<string, string> }) => void;
      done?: () => void;
      error?: (args: { error?: string }) => void;
    };
  }
  return {
    files: new Map<string, Uint8Array>(),
    dirs: new Set<string>(),
    kv: new Map<string, string>(),
    tasks: [] as FakeTask[],
    writes: [] as { key: string; value: string }[],
    beforeWrite: async () => {},
    readError: null as Error | null,
    listPlaylistTracks: vi.fn(),
    conditional: vi.fn(),
    suspended: false,
    baseUrl: "https://api.test",
    cookieRead: async () => ({}),
    fetchImpl: async (..._args: unknown[]): Promise<Response> =>
      new Response(null, { status: 404 }),
    DOC: "file:///docs",
  };
});

vi.mock("@react-native-async-storage/async-storage", () => ({
  default: {
    getItem: async (key: string) => {
      if (h.readError) throw h.readError;
      return h.kv.get(key) ?? null;
    },
    setItem: async (key: string, value: string) => {
      h.writes.push({ key, value });
      await h.beforeWrite();
      h.kv.set(key, value);
    },
    removeItem: async (key: string) => {
      h.kv.delete(key);
    },
  },
}));

vi.mock("expo-file-system", () => {
  class FakeDirectory {
    readonly uri: string;
    constructor(base: FakeDirectory | string, name?: string) {
      const baseUri = typeof base === "string" ? base : base.uri;
      this.uri = name ? `${baseUri}/${name}` : baseUri;
    }
    get exists() {
      return h.dirs.has(this.uri) || [...h.files.keys()].some((path) => path.startsWith(this.uri + "/"));
    }
    create() {
      h.dirs.add(this.uri);
    }
  }
  class FakeFile {
    private readonly dirUri: string;
    private readonly name: string;
    constructor(dir: FakeDirectory, name: string) {
      this.dirUri = dir.uri;
      this.name = name;
    }
    get uri() {
      return `${this.dirUri}/${this.name}`;
    }
    get exists() {
      return h.files.has(this.uri);
    }
    get size() {
      return h.files.get(this.uri)?.length ?? 0;
    }
    create(options?: { overwrite?: boolean }) {
      if (h.files.has(this.uri) && !options?.overwrite) {
        throw new Error("File exists");
      }
      h.files.set(this.uri, new Uint8Array());
    }
    write(bytes: Uint8Array | string, options?: { append?: boolean }) {
      if (typeof bytes === "string") {
        if (this.uri.includes("index.v3")) h.writes.push({ key: this.uri, value: bytes });
        const previous = options?.append ? new TextDecoder().decode(h.files.get(this.uri)) : "";
        h.files.set(this.uri, new TextEncoder().encode(previous + bytes));
      } else h.files.set(this.uri, bytes);
    }
    async text() {
      if (h.readError) throw h.readError;
      return new TextDecoder().decode(h.files.get(this.uri));
    }
    delete() {
      h.files.delete(this.uri);
    }
    open() {
      return {
        readBytes: (n: number) =>
          (h.files.get(this.uri) ?? new Uint8Array()).slice(0, n),
        close: () => {},
      };
    }
    moveSync(destination: FakeFile) {
      const data = h.files.get(this.uri);
      if (data) {
        h.files.set(destination.uri, data);
        h.files.delete(this.uri);
      }
    }
  }
  return {
    Directory: FakeDirectory,
    File: FakeFile,
    Paths: { document: h.DOC },
  };
});

vi.mock("expo-file-system/legacy", () => ({
  readDirectoryAsync: vi.fn(async (dir: string) =>
    [...h.files.keys()].filter((path) => path.startsWith(dir + "/"))
      .map((path) => path.slice(dir.length + 1)).filter((name) => !name.includes("/"))),
  writeAsStringAsync: async (key: string, value: string) => {
    h.writes.push({ key, value });
    await h.beforeWrite();
    h.files.set(key, new TextEncoder().encode(value));
  },
}));

vi.mock("@kesha-antonov/react-native-background-downloader", () => ({
  directories: { documents: h.DOC },
  completeHandler: vi.fn(),
  getExistingDownloadTasks: vi.fn(async () => []),
  createDownloadTask: vi.fn((options: { id: string; destination: string; metadata?: unknown }) => {
    const task = {
      id: options.id,
      destination: options.destination,
      stop: vi.fn(async () => {}),
      metadata: options.metadata as { owners?: string[]; track?: unknown },
      cbs: {} as Record<string, (...args: never[]) => void>,
      begin(cb: (args: { headers: Record<string, string> }) => void) {
        this.cbs.begin = cb;
        return this;
      },
      progress(
        cb: (args: { bytesDownloaded: number; bytesTotal: number }) => void,
      ) {
        this.cbs.progress = cb;
        return this;
      },
      done(cb: () => void) {
        this.cbs.done = cb;
        return this;
      },
      error(cb: (args: { error?: string }) => void) {
        this.cbs.error = cb;
        return this;
      },
      start() {
        h.tasks.push(this);
        return this;
      },
    };
    return task;
  }),
}));

vi.mock("@preeternal/react-native-cookie-manager", () => ({
  default: { get: () => h.cookieRead() },
}));

vi.mock("../lib/offline-mode", () => ({ offlineStore: { playbackSyncSuspended: () => h.suspended } }));

vi.mock("@music-library/core", () => ({
  ApiError: class extends Error {},
  watchSession: () => () => false,
  api: {
    addPlaylistTracks: async () => {},
    listPlaylistTracks: (id: string) => h.listPlaylistTracks(id),
    playlistTracksUpdate: (id: string, _userId: string, etag?: string) => h.conditional(id, etag),
  },
  playlistEntryToTrack: (entry: { track_id: string; title: string; duration_ms: number }) => ({
    ...entry, id: entry.track_id,
  }),
  offlineStreamUrl: (id: string) => `https://api.test/stream/${id}?download=raw`,
  getBaseUrl: () => h.baseUrl,
  trackCoverUrl: () => "https://api.test/cover",
  isApiOrigin: (u: string) => u.startsWith("https://api.test"),
}));

// live-activity pulls in react-native + expo-widgets (Flow / native-only);
// stub it out — Live Activity behavior is not under test here.
vi.mock("../lib/downloads/live-activity", () => ({
  downloadLiveActivity: {
    begin: vi.fn(),
    noteProgress: vi.fn(),
    noteDone: vi.fn(),
    noteFailed: vi.fn(),
    noteDropped: vi.fn(),
    cancel: vi.fn(),
    clearOrphaned: vi.fn(),
  },
}));

// fetch is only used for cover downloads.
vi.stubGlobal("fetch", (...args: unknown[]) => h.fetchImpl(...args));

const t = (id: string, albumId = "album1"): TrackListItem => ({
  id,
  title: `Track ${id}`,
  duration_ms: 180_000,
  album_id: albumId,
});

const MP3_HEAD = new Uint8Array([
  0x49, 0x44, 0x33, 0x04, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
]); // "ID3..."
const HTML_BODY = new Uint8Array([
  0x3c, 0x68, 0x74, 0x6d, 0x6c, 0x3e, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
]); // "<html>"

async function freshStore(): Promise<typeof storeType> {
  vi.resetModules();
  const mod = await import("../lib/downloads/download-store");
  return mod.setDownloadAccount("alice");
}

function partUri(id: string) {
  return `${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice/${id}.part`;
}

/**
 * Simulate the native layer finishing a task with the given payload, then
 * await the store's audio settle signal. The optional artwork resolves independently.
 */
async function finishTask(
  store: typeof storeType,
  id: string,
  bytes: Uint8Array,
  contentType = "audio/mpeg",
) {
  const task = h.tasks.findLast((task) => task.id === `${store.accountKey}:${id}`);
  if (!task) throw new Error(`no task for ${id}`);
  h.dirs.add(`${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice`);
  h.files.set(partUri(id), bytes);
  task.cbs.begin?.({ headers: { "content-type": contentType } });
  const { promise, resolve } = deferred<void>();
  const unsubscribe = store.subscribe(() => {
    if (store.isActive(id)) return;
    unsubscribe();
    resolve();
  });
  task.cbs.done?.();
  await promise;
}

beforeEach(() => {
  h.baseUrl = "https://api.test";
  h.cookieRead = async () => ({});
  h.files.clear();
  h.dirs.clear();
  h.kv.clear();
  h.tasks.length = 0;
  h.writes.length = 0;
  h.beforeWrite = async () => {};
  h.readError = null;
  h.suspended = false;
  h.conditional.mockReset();
  h.listPlaylistTracks.mockReset().mockResolvedValue({ tracks: [] });
  h.fetchImpl = async () => new Response(null, { status: 404 });
  vi.clearAllMocks();
  vi.mocked(getExistingDownloadTasks).mockResolvedValue([]);
});

const INDEX_KEY = `offline-downloads.v2:${JSON.stringify(["https://api.test", "alice"])}`;
const index = `${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice/index.v3.jsonl`;

describe("downloadStore", () => {
  it("never overwrites an index it could not read", async () => {
    seedDownloads(["kept"], "track");
    const stored = h.kv.get(INDEX_KEY);
    h.readError = new Error("disk busy");
    const store = await freshStore();
    await store.hydrate();

    await store.downloadTrack(t("a"), "track");
    await finishTask(store, "a", MP3_HEAD);
    expect(store.isDownloaded("a")).toBe(true);
    expect(h.kv.get(INDEX_KEY)).toBe(stored);
    expect(h.files.has(index)).toBe(false);

    h.readError = null;
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.isDownloaded("kept")).toBe(true);
    expect(restored.isDownloaded("a")).toBe(false);
  });

  it("replaces an unparseable index", async () => {
    h.kv.set(INDEX_KEY, "{not json");
    const store = await freshStore();
    await store.hydrate();

    await store.downloadTrack(t("a"), "track");
    await finishTask(store, "a", MP3_HEAD);
    expect(h.kv.has(INDEX_KEY)).toBe(false);
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.isDownloaded("a")).toBe(true);
  });

  it("drops hydrated records whose audio file vanished", async () => {
    h.kv.set(
      `offline-downloads.v2:${JSON.stringify(["https://api.test", "alice"])}`,
      JSON.stringify({
        records: [
          {
            trackId: "gone",
            filename: "gone.mp3",
            size: 10,
            downloadedAt: 1,
            owners: ["track"],
          },
        ],
      }),
    );
    const store = await freshStore();
    await store.hydrate();
    expect(store.isDownloaded("gone")).toBe(false);
  });

  it("registers the owner once a download completes", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p1");
    expect(createDownloadTask).toHaveBeenCalledTimes(1);
    expect(store.isActive("a")).toBe(true);

    await finishTask(store, "a", MP3_HEAD);
    expect(store.isDownloaded("a")).toBe(true);
    expect(store.hasOwner("playlist:p1")).toBe(true);
    expect(store.uriFor("a")).toBe(`${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice/a.mp3`);
  });

  it("adds a second owner to a stored track without re-downloading", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p1");
    await finishTask(store, "a", MP3_HEAD);

    await store.downloadTrack(t("a"), "track");
    expect(createDownloadTask).toHaveBeenCalledTimes(1);
    expect(store.hasOwner("playlist:p1")).toBe(true);
    expect(store.hasOwner("track")).toBe(true);
  });

  it("keeps the file until the last owner is removed", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p1");
    await finishTask(store, "a", MP3_HEAD);
    await store.downloadTrack(t("a"), "track");

    await store.removeOwner("a", "playlist:p1");
    expect(store.isDownloaded("a")).toBe(true);
    expect(h.files.has(`${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice/a.mp3`)).toBe(true);

    await store.removeOwner("a", "track");
    expect(store.isDownloaded("a")).toBe(false);
    expect(h.files.has(`${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice/a.mp3`)).toBe(false);
  });

  it("shares an album cover between tracks and frees it with the last one", async () => {
    h.fetchImpl = async () => coverResponse();
    const store = await freshStore();
    await store.downloadTrack(t("a"), "track");
    await store.downloadTrack(t("b"), "track");
    await finishTask(store, "a", MP3_HEAD);
    await finishTask(store, "b", MP3_HEAD);

    const coverUri = `${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice/covers/cover_album1.jpg`;
    await vi.waitFor(() => expect(store.coverUriFor("b")).toBe(coverUri));
    expect(h.files.has(coverUri)).toBe(true);
    expect(store.coverUriFor("a")).toBe(coverUri);

    await store.removeOwner("a", "track");
    expect(h.files.has(coverUri)).toBe(true);
    await store.removeOwner("b", "track");
    expect(h.files.has(coverUri)).toBe(false);
  });

  it("rejects a download whose bytes are an error page", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "track");
    await finishTask(store, "a", HTML_BODY, "text/html");

    expect(store.isDownloaded("a")).toBe(false);
    expect(store.isActive("a")).toBe(false);
    expect(h.files.has(partUri("a"))).toBe(false);
  });

  it("rejects an HLS playlist, whatever type it comes with", async () => {
    const playlist = new TextEncoder().encode("#EXTM3U\n#EXT-X-VERSION:7\n");
    const store = await freshStore();
    for (const type of ["application/vnd.apple.mpegurl", "audio/mpeg", "application/octet-stream"]) {
      await store.downloadTrack(t("a"), "track");
      await finishTask(store, "a", playlist, type);
      expect(store.isDownloaded("a"), type).toBe(false);
    }
  });

  // Saving to Files keeps its tagged copy; see track-actions-menu.
  it("downloads the file as stored, without a tagged copy", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "track");
    expect(vi.mocked(createDownloadTask).mock.lastCall?.[0].url).toBe("https://api.test/stream/a?download=raw");
  });

  // iOS adds the ETag it was sent by itself, and only when it resumes.
  it("lets no server resume a download on Android", async () => {
    try {
      for (const [os, ifRange] of [["android", '"none"'], ["ios", undefined]] as const) {
        vi.stubEnv("EXPO_OS", os);
        const store = await freshStore();
        await store.downloadTrack(t(os), "track");
        expect(vi.mocked(createDownloadTask).mock.lastCall?.[0].headers?.["If-Range"], os).toBe(ifRange);
      }
    } finally {
      vi.unstubAllEnvs();
    }
  });

  it("noteTracks backfills missing offline snapshots", async () => {
    h.kv.set(
      `offline-downloads.v2:${JSON.stringify(["https://api.test", "alice"])}`,
      JSON.stringify({
        records: [
          {
            trackId: "a",
            filename: "a.mp3",
            size: 4,
            downloadedAt: 1,
            owners: ["playlist:p1"],
          },
        ],
      }),
    );
    h.dirs.add(`${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice`);
    h.files.set(`${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice/a.mp3`, new Uint8Array([1, 2, 3, 4]));
    const store = await freshStore();
    await store.hydrate();
    expect(store.tracksForOwner("playlist:p1")).toEqual([]);

    store.noteTracks([t("a")]);
    expect(store.tracksForOwner("playlist:p1").map((x) => x.id)).toEqual([
      "a",
    ]);
  });
});


describe("account isolation", () => {
  it("isolates files and shared playlist snapshots by both server and account", async () => {
    const alice = await freshStore();
    await alice.downloadTrack(t("private"), "playlist:shared");
    await finishTask(alice, "private", MP3_HEAD);
    const { setDownloadAccount } = await import("../lib/downloads/download-store");
    const bob = setDownloadAccount("bob");
    await bob.hydrate();
    expect(bob.uriFor("private")).toBeUndefined();
    expect(bob.tracksForOwner("playlist:shared")).toEqual([]);
    expect(alice.uriFor("private")).toBeUndefined();
    h.baseUrl = "https://other.test";
    const otherServer = setDownloadAccount("alice");
    await otherServer.hydrate();
    expect(otherServer.uriFor("private")).toBeUndefined();
    h.baseUrl = "https://api.test";
    const restored = setDownloadAccount("alice");
    await restored.hydrate();
    expect(restored.isDownloaded("private")).toBe(true);
  });

  it("retires a cookie lookup before it can enqueue under the new account", async () => {
    const alice = await freshStore();
    await alice.hydrate();
    let resolveCookie!: () => void;
    h.cookieRead = () => new Promise((resolve) => { resolveCookie = () => resolve({}); });
    const pending = alice.downloadTrack(t("private"), "track");
    await vi.waitFor(() => expect(resolveCookie).toBeTypeOf("function"));
    const { setDownloadAccount } = await import("../lib/downloads/download-store");
    setDownloadAccount("bob");
    resolveCookie();
    await pending;
    expect(createDownloadTask).not.toHaveBeenCalled();
  });

  it("stops active transfers and ignores their late completion after logout", async () => {
    const alice = await freshStore();
    await alice.downloadTrack(t("private"), "track");
    const task = h.tasks[0];
    const { setDownloadAccount } = await import("../lib/downloads/download-store");
    const guest = setDownloadAccount(null);
    expect(task.stop).toHaveBeenCalledOnce();
    h.files.set(task.destination, MP3_HEAD);
    task.cbs.done?.();
    await Promise.resolve();
    expect(guest.uriFor("private")).toBeUndefined();
    expect(alice.uriFor("private")).toBeUndefined();
  });

  it("leaves another account's transfers running until its own account is confirmed", async () => {
    const transfer = (accountKey?: string) =>
      ({ id: "x", metadata: { accountKey, track: t("x") }, stop: vi.fn(async () => {}) });
    const bobs = transfer(JSON.stringify([h.baseUrl, "bob"]));
    const legacy = transfer();
    vi.mocked(getExistingDownloadTasks).mockResolvedValue([bobs, legacy] as never);
    const { setDownloadAccount } = await import("../lib/downloads/download-store");
    h.suspended = true;
    const alice = setDownloadAccount("alice", () => h.suspended);
    await alice.hydrate();
    expect(bobs.stop).not.toHaveBeenCalled();
    expect(legacy.stop).not.toHaveBeenCalled();

    // The server answers with Alice after all, as DownloadsProvider hears.
    h.suspended = false;
    await alice.resumePending();
    expect(bobs.stop).toHaveBeenCalledOnce();
    expect(legacy.stop).toHaveBeenCalledOnce();
  });

  it("hands another account its own transfer when the server answers with that one", async () => {
    const { setDownloadAccount } = await import("../lib/downloads/download-store");
    const bobs = {
      id: "x", metadata: { accountKey: JSON.stringify([h.baseUrl, "bob"]), track: t("x") },
      stop: vi.fn(async () => {}), begin() { return this; }, progress() { return this; },
      done() { return this; }, error() { return this; },
    };
    vi.mocked(getExistingDownloadTasks).mockResolvedValue([bobs] as never);
    h.suspended = true;
    await setDownloadAccount("alice", () => h.suspended).hydrate();
    h.suspended = false;
    const bob = setDownloadAccount("bob", () => h.suspended);
    await bob.hydrate();
    expect(bobs.stop).not.toHaveBeenCalled();
    expect(bob.isActive("x")).toBe(true);
  });

  it("does not adopt legacy downloads without a known account owner", async () => {
    h.kv.set("offline-downloads.v1", JSON.stringify({ records: [{ trackId: "private", filename: "private.mp3", owners: ["playlist:shared"], track: t("private") }] }));
    h.files.set(`${h.DOC}/offline-audio/private.mp3`, MP3_HEAD);
    const alice = await freshStore();
    await alice.hydrate();
    expect(alice.tracksForOwner("playlist:shared")).toEqual([]);
  });
});

function seedDownloads(ids: string[], owner = "playlist:p1", cover = false) {
  const dir = `${h.DOC}/offline-audio-v2/https_3A_2F_2Fapi.test/alice`;
  const records = ids.map((id) => {
    h.files.set(`${dir}/${id}.mp3`, MP3_HEAD);
    return {
      trackId: id, filename: `${id}.mp3`, size: MP3_HEAD.length,
      downloadedAt: 1, owners: [owner], track: t(id),
      coverFilename: cover ? "cover_album1.jpg" : undefined,
    };
  });
  if (cover) h.files.set(`${dir}/covers/cover_album1.jpg`, new Uint8Array([1, 2, 3, 4]));
  h.kv.set(`offline-downloads.v2:${JSON.stringify([h.baseUrl, "alice"])}`, JSON.stringify({ records }));
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => { resolve = res; });
  return { promise, resolve };
}

function coverResponse() {
  return new Response(new Uint8Array([1, 2, 3, 4]).buffer, {
    headers: { "content-type": "image/jpeg" },
  });
}

describe("batched download mutations", () => {
  it("only checks obsolete playlist IDs for removal, including pending transfers", async () => {
    seedDownloads(["unrelated", "shared", "kept"], "track", true);
    const store = await freshStore();
    await store.downloadPlaylist("p", [t("shared"), t("kept"), t("pending")]);
    await store.downloadTrack(t("other"), "playlist:other");
    const remove = vi.fn(store["removeOwnerRecord"]);
    store["removeOwnerRecord"] = remove;
    h.writes.length = 0;

    await store.downloadPlaylist("p", [t("kept"), t("pending"), t("shared")], { reconcile: true });
    expect(remove).not.toHaveBeenCalled();
    expect(h.writes).toHaveLength(0);

    // Two entries can refer to the same song while another song disappears.
    await store.downloadPlaylist("p", [t("kept"), t("kept"), t("pending")], { reconcile: true });
    expect(remove.mock.calls).toEqual([["shared", "playlist:p"]]);
    expect(store.isDownloaded("shared")).toBe(true);
    remove.mockClear();

    await store.removePlaylist("p");
    expect(remove.mock.calls.map(([id]) => id).sort()).toEqual(["kept", "pending"]);
    expect(store.isDownloaded("kept")).toBe(true);
    expect(store.isActive("pending")).toBe(false);
    expect(store.isActive("other")).toBe(true);
    remove.mockClear();
    await store.removePlaylist("p");
    expect(remove).not.toHaveBeenCalled();
  });

  it("removes a large playlist with one write and notification while preserving shared files", async () => {
    const ids = Array.from({ length: 200 }, (_, i) => `track${i}`);
    seedDownloads(ids, "playlist:p1", true);
    const store = await freshStore();
    await store.hydrate();
    await store.downloadTrack(t(ids[0]), "playlist:p2");
    const coverUri = store.coverUriFor(ids[0])!;
    h.writes.length = 0;
    const listener = vi.fn();
    store.subscribe(listener);
    await store.removePlaylist("p1", ids);
    expect(h.writes).toHaveLength(1);
    expect(listener).toHaveBeenCalledOnce();
    expect(store.tracksForOwner("playlist:p1")).toEqual([]);
    expect(store.tracksForOwner("playlist:p2").map((track) => track.id)).toEqual([ids[0]]);
    expect(h.files.has(coverUri)).toBe(true);
    await store.removePlaylist("p2", [ids[0]]);
    expect(h.files.has(coverUri)).toBe(false);
  });

  it("removes every track a playlist owns when no ids are given", async () => {
    // "b" stands for a track removed from the playlist after it was saved.
    seedDownloads(["a", "b", "c"]);
    const store = await freshStore();
    await store.hydrate();
    await store.downloadTrack(t("c"), "playlist:p2");
    await store.removePlaylist("p1");
    expect(store.hasOwner("playlist:p1")).toBe(false);
    expect(store.isDownloaded("a")).toBe(false);
    expect(store.isDownloaded("b")).toBe(false);
    expect(store.tracksForOwner("playlist:p2").map((track) => track.id)).toEqual(["c"]);
  });

  it("attaches a playlist to stored tracks with one write and no transfers", async () => {
    const ids = ["a", "b", "c"];
    seedDownloads(ids);
    const store = await freshStore();
    await store.hydrate();
    h.writes.length = 0;
    const listener = vi.fn();
    store.subscribe(listener);
    await store.downloadPlaylist("p2", ids.map((id) => t(id)));
    expect(h.writes).toHaveLength(1);
    expect(listener).toHaveBeenCalledOnce();
    expect(createDownloadTask).not.toHaveBeenCalled();
    expect(store.tracksForOwner("playlist:p2")).toHaveLength(3);
    await store.downloadPlaylist("p2", ids.map((id) => t(id)));
    expect(h.writes).toHaveLength(1);
    expect(listener).toHaveBeenCalledOnce();
  });

  it("serializes overlapping writes and persists the latest ownership", async () => {
    seedDownloads(["a"]);
    const store = await freshStore();
    await store.hydrate();
    const gate = deferred<void>();
    h.beforeWrite = () => gate.promise;
    const first = store.downloadTrack(t("a"), "playlist:p2");
    await vi.waitFor(() => expect(h.writes).toHaveLength(1));
    const second = store.downloadTrack(t("a"), "playlist:p3");
    await Promise.resolve();
    await Promise.resolve();
    expect(h.writes).toHaveLength(1);
    gate.resolve();
    await Promise.all([first, second]);
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.listRecords()[0].owners).toEqual(["playlist:p1", "playlist:p2", "playlist:p3"]);
  });
});

describe("artwork reuse", () => {
  it("recovers interrupted cover downloads after restart and reconnect without retrying audio", async () => {
    h.fetchImpl = vi.fn().mockRejectedValueOnce(new Error("suspended"))
      .mockRejectedValueOnce(new Error("network lost")).mockImplementation(coverResponse);
    const store = await freshStore();
    await store.downloadTrack(t("a"), "track");
    await finishTask(store, "a", MP3_HEAD);
    await vi.waitFor(() => expect(h.fetchImpl).toHaveBeenCalledOnce());
    store.retire();
    h.tasks.length = 0;
    const { DownloadStore } = await import("../lib/downloads/download-store");
    const next = new DownloadStore("alice", () => h.suspended);
    await next.hydrate();
    await vi.waitFor(() => expect(h.fetchImpl).toHaveBeenCalledTimes(2));
    h.suspended = true;
    // Let the second failed request settle before bringing the app online.
    await new Promise((resolve) => setTimeout(resolve, 0));
    await next.resumePending();
    expect(h.fetchImpl).toHaveBeenCalledTimes(2);
    h.suspended = false;
    await next.resumePending();
    await vi.waitFor(() => expect(next.coverUriFor("a")).toBeDefined());
    expect(h.tasks).toHaveLength(0);
    await next.resumePending();
    expect(h.fetchImpl).toHaveBeenCalledTimes(3);
  });

  it("reuses hydrated artwork without a request", async () => {
    seedDownloads(["a"], "track", true);
    const store = await freshStore();
    h.fetchImpl = vi.fn(async () => new Response(null, { status: 500 }));
    await store.downloadTrack(t("b"), "track");
    await finishTask(store, "b", MP3_HEAD);
    expect(h.fetchImpl).not.toHaveBeenCalled();
    expect(store.coverUriFor("b")).toBe(store.coverUriFor("a"));
  });

  it("shares an in-flight request and releases artwork only after both tracks are removed", async () => {
    const gate = deferred<Response>();
    h.fetchImpl = vi.fn(() => gate.promise);
    const store = await freshStore();
    await store.downloadPlaylist("p1", [t("a"), t("b")]);
    const completed = Promise.all([finishTask(store, "a", MP3_HEAD), finishTask(store, "b", MP3_HEAD)]);
    await vi.waitFor(() => expect(h.fetchImpl).toHaveBeenCalledOnce());
    gate.resolve(coverResponse());
    await completed;
    await vi.waitFor(() => expect(store.coverUriFor("a")).toBeDefined());
    const uri = store.coverUriFor("a")!;
    expect(uri).toBe(store.coverUriFor("b"));
    expect(h.files.has(uri)).toBe(true);
    await store.removeOwner("a", "playlist:p1");
    expect(h.files.has(uri)).toBe(true);
    await store.removeOwner("b", "playlist:p1");
    expect(h.files.has(uri)).toBe(false);
  });

  it("retries failed artwork on a later track", async () => {
    h.fetchImpl = vi.fn().mockResolvedValueOnce(new Response(null, { status: 404 })).mockImplementation(coverResponse);
    const store = await freshStore();
    await store.downloadTrack(t("a"), "track");
    await finishTask(store, "a", MP3_HEAD);
    await store.downloadTrack(t("b"), "track");
    await finishTask(store, "b", MP3_HEAD);
    expect(h.fetchImpl).toHaveBeenCalledTimes(2);
    await vi.waitFor(() => expect(store.coverUriFor("b")).toBeDefined());
  });

  it("does not resurrect removed owners when concurrent downloads complete", async () => {
    const gate = deferred<Response>();
    h.fetchImpl = vi.fn(() => gate.promise);
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p1");
    await store.downloadTrack(t("b"), "playlist:p2");
    const completed = Promise.all([finishTask(store, "a", MP3_HEAD), finishTask(store, "b", MP3_HEAD)]);
    await vi.waitFor(() => expect(h.fetchImpl).toHaveBeenCalledOnce());
    await store.downloadPlaylist("p1", [], { reconcile: true });
    gate.resolve(coverResponse());
    await completed;
    expect(store.isDownloaded("a")).toBe(false);
    expect(store.hasOwner("playlist:p1")).toBe(false);
    expect(store.isDownloaded("b")).toBe(true);
    await vi.waitFor(() => expect(h.files.has(store.coverUriFor("b")!)).toBe(true));
    await store.removeOwner("b", "playlist:p2");
    expect([...h.files.keys()].filter((path) => path.includes("/covers/"))).toEqual([]);
  });
});

async function autoStore(store: typeof storeType, playlistId = "p2", client?: QueryClient) {
  h.kv.set(`auto-download.playlists.v1:v2:${store.accountKey}`, JSON.stringify([playlistId]));
  const { setAutoDownloadAccount } = await import("../lib/downloads/auto-download");
  return setAutoDownloadAccount(store, client);
}

function serverTracks(ids: string[]) {
  return { tracks: ids.map((id) => ({ ...t(id), track_id: id })) };
}

describe("automatic ownership reconciliation", () => {
  it("forgets deleted playlists without removing tracks retained elsewhere", async () => {
    seedDownloads(["a", "b"], "playlist:p2");
    const store = await freshStore();
    const auto = await autoStore(store);
    await store.downloadTrack(t("b"), "track");
    await store.downloadTrack(t("pending"), "playlist:p2");
    const gate = deferred<ReturnType<typeof serverTracks>>();
    h.listPlaylistTracks.mockReturnValue(gate.promise);
    const sync = auto.sync("p2");
    await vi.waitFor(() => expect(h.listPlaylistTracks).toHaveBeenCalledOnce());

    await auto.removePlaylist("p2");
    gate.resolve(serverTracks(["a", "new"]));
    await sync;
    expect(h.tasks[0].stop).toHaveBeenCalledOnce();
    h.tasks[0].cbs.done?.();
    expect(auto.isEnabled("p2")).toBe(false);
    expect(store.hasOwner("playlist:p2")).toBe(false);
    expect(store.isDownloaded("a")).toBe(false);
    expect(store.isDownloaded("b")).toBe(true);
    expect(store.isDownloaded("pending")).toBe(false);
    expect(createDownloadTask).toHaveBeenCalledTimes(1);

    h.listPlaylistTracks.mockClear();
    await auto.syncAll();
    expect(h.listPlaylistTracks).not.toHaveBeenCalled();
    const { setAutoDownloadAccount } = await import("../lib/downloads/auto-download");
    const restored = setAutoDownloadAccount(store);
    await restored.hydrate();
    expect(restored.isEnabled("p2")).toBe(false);
  });

  it("removes manual playlist downloads even when auto-download was never enabled", async () => {
    seedDownloads(["a"], "playlist:manual");
    const store = await freshStore();
    const auto = await autoStore(store);
    await auto.removePlaylist("manual");
    expect(store.isDownloaded("a")).toBe(false);
    expect(store.hasOwner("playlist:manual")).toBe(false);
    expect(auto.isEnabled("p2")).toBe(true);
  });

  it("retains an existing download for a second playlist", async () => {
    seedDownloads(["a"]);
    const store = await freshStore();
    const auto = await autoStore(store);
    h.listPlaylistTracks.mockResolvedValue(serverTracks(["a"]));
    await auto.sync("p2");
    await store.removePlaylist("p1", ["a"]);
    expect(store.isDownloaded("a")).toBe(true);
    expect(store.hasOwner("playlist:p2")).toBe(true);
    expect(createDownloadTask).not.toHaveBeenCalled();
  });

  it("removes obsolete owners after successful responses, including empty playlists", async () => {
    seedDownloads(["a", "b"], "playlist:p2");
    const store = await freshStore();
    const auto = await autoStore(store);
    h.listPlaylistTracks.mockResolvedValue(serverTracks(["b"]));
    await auto.sync("p2");
    expect(store.isDownloaded("a")).toBe(false);
    expect(store.isDownloaded("b")).toBe(true);
    h.listPlaylistTracks.mockResolvedValue(serverTracks([]));
    await auto.sync("p2");
    expect(store.isDownloaded("b")).toBe(false);
  });

  it("keeps downloads on failed or malformed responses and adds ownership from screen data", async () => {
    seedDownloads(["a", "b"], "playlist:p2");
    const store = await freshStore();
    const auto = await autoStore(store);
    h.listPlaylistTracks.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce({});
    await auto.sync("p2");
    await auto.sync("p2");
    await auto.syncWithTracks("p2", [t("a")]);
    expect(store.isDownloaded("a")).toBe(true);
    expect(store.isDownloaded("b")).toBe(true);
    await store.downloadTrack(t("a"), "playlist:p1");
    await store.removeOwner("a", "playlist:p2");
    await auto.syncWithTracks("p2", [t("a")]);
    await store.removeOwner("a", "playlist:p1");
    expect(store.isDownloaded("a")).toBe(true);
  });

  it("waits for reconnect before pruning and forgets failed transfers", async () => {
    seedDownloads(["saved"], "playlist:p2", true);
    const store = await freshStore();
    const auto = await autoStore(store);
    await store.downloadPlaylist("p2", [t("pending"), t("failed")]);
    h.tasks[1].cbs.error?.({ error: "connection lost" });
    const remove = vi.fn(store["removeOwnerRecord"]);
    store["removeOwnerRecord"] = remove;
    h.listPlaylistTracks.mockImplementationOnce(async () => {
      h.suspended = true;
      return serverTracks([]);
    });
    await auto.syncAll();
    expect(store.isDownloaded("saved")).toBe(true);
    expect(store.isActive("pending")).toBe(true);
    expect(store.isActive("failed")).toBe(false);
    expect(remove).not.toHaveBeenCalled();

    h.suspended = false;
    h.listPlaylistTracks.mockResolvedValueOnce(serverTracks([]));
    await auto.syncAll();
    expect(remove.mock.calls.map(([id]) => id).sort()).toEqual(["pending", "saved"]);
    expect(store.isDownloaded("saved")).toBe(false);
    expect(h.tasks[0].stop).toHaveBeenCalledOnce();
  });

  it("ignores an in-flight response after automatic downloads are disabled", async () => {
    seedDownloads(["a"], "playlist:p2");
    const store = await freshStore();
    const auto = await autoStore(store);
    const gate = deferred<ReturnType<typeof serverTracks>>();
    h.listPlaylistTracks.mockReturnValue(gate.promise);
    const sync = auto.sync("p2");
    await vi.waitFor(() => expect(h.listPlaylistTracks).toHaveBeenCalledOnce());
    await auto.setEnabled("p2", false);
    gate.resolve(serverTracks([]));
    await sync;
    await store.hydrate();
    expect(store.isDownloaded("a")).toBe(true);
  });
});


describe("pending ownership after restart", () => {
  it("reconciles journaled and reattached transfers while preserving shared work", async () => {
    const store = await freshStore();
    await store.downloadPlaylist("p", [t("native"), t("queued"), t("shared")]);
    await store.downloadTrack(t("shared"), "track");
    const native = h.tasks[0];
    vi.mocked(getExistingDownloadTasks).mockResolvedValueOnce([native] as never);
    h.suspended = true;
    const { DownloadStore } = await import("../lib/downloads/download-store");
    const restored = new DownloadStore("alice", () => h.suspended);
    await restored.hydrate();
    expect(restored.hasOwner("playlist:p")).toBe(false);
    await restored.downloadPlaylist("p", [], { reconcile: true });
    expect(native.stop).toHaveBeenCalledOnce();
    expect(restored.isActive("native")).toBe(false);
    expect(restored.isActive("queued")).toBe(false);
    expect(restored.isActive("shared")).toBe(true);
    h.suspended = false;
    h.tasks.length = 0;
    await restored.resumePending();
    expect(h.tasks.map((task) => task.metadata?.owners)).toEqual([["track"]]);
    await finishTask(restored, "shared", MP3_HEAD);
    expect(restored.hasOwner("track")).toBe(true);
    expect(restored.hasOwner("playlist:p")).toBe(false);
  });

  it.each([false, true])("restores pending owner removals (remaining owner: %s)", async (keepSecondOwner) => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p1");
    if (keepSecondOwner) await store.downloadTrack(t("a"), "playlist:p2");
    await store.removeOwner("a", "playlist:p1");
    const task = h.tasks[0];
    vi.mocked(getExistingDownloadTasks).mockResolvedValue([
      task as unknown as Awaited<ReturnType<typeof getExistingDownloadTasks>>[number],
    ]);
    const restored = await freshStore();
    await restored.hydrate();
    if (keepSecondOwner) await finishTask(restored, "a", MP3_HEAD);
    else task.cbs.done?.();
    expect(restored.hasOwner("playlist:p1")).toBe(false);
    expect(restored.hasOwner("playlist:p2")).toBe(keepSecondOwner);
    expect(restored.isDownloaded("a")).toBe(keepSecondOwner);
  });
});

describe("journal and transfer scheduling", () => {
  it("rechecks native transfers before a manual download and reuses a surviving task", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p");
    const lookup = vi.mocked(getExistingDownloadTasks).mockClear()
      .mockRejectedValueOnce(new Error("not ready"))
      .mockResolvedValueOnce([h.tasks[0]] as never);
    const restored = await freshStore();
    await restored.hydrate();
    expect(lookup).toHaveBeenCalledOnce();
    await restored.downloadTrack(t("a"), "track");
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(createDownloadTask).toHaveBeenCalledOnce();
    await finishTask(restored, "a", MP3_HEAD);
    expect(restored.hasOwner("playlist:p")).toBe(true);
    expect(restored.hasOwner("track")).toBe(true);
  });

  it("keeps the existing observer when a later lookup returns a manually started transfer", async () => {
    const lookup = vi.mocked(getExistingDownloadTasks)
      .mockRejectedValueOnce(new Error("not ready"))
      .mockRejectedValueOnce(new Error("still unavailable"));
    const store = await freshStore();
    await store.hydrate();
    await store.downloadTrack(t("a"), "track");
    const [running] = h.tasks;
    const onDone = running.cbs.done;
    lookup.mockResolvedValueOnce([running] as never);
    await store.resumePending();
    expect(lookup).toHaveBeenCalledTimes(3);
    expect(running.cbs.done).toBe(onDone);
    expect(createDownloadTask).toHaveBeenCalledOnce();
    await finishTask(store, "a", MP3_HEAD);
    expect(store.isDownloaded("a")).toBe(true);
  });

  it("retries a failed task lookup once on reconnect before submitting missing work", async () => {
    const store = await freshStore();
    await store.downloadPlaylist("p", [t("running"), t("waiting"), t("cancelled")]);
    const [running, , cancelled] = h.tasks;
    h.tasks.length = 0;
    const lookup = vi.mocked(getExistingDownloadTasks).mockClear()
      .mockRejectedValueOnce(new Error("not ready"))
      .mockRejectedValueOnce(new Error("still unavailable"))
      .mockResolvedValueOnce([running, cancelled] as never);
    const restored = await freshStore();
    await restored.hydrate();
    expect(lookup).toHaveBeenCalledOnce();
    await restored.removeOwner("cancelled", "playlist:p");
    await restored.resumePending();
    expect(h.tasks).toHaveLength(0);
    expect(restored.isActive("waiting")).toBe(false);
    await Promise.all([restored.resumePending(), restored.resumePending()]);
    expect(lookup).toHaveBeenCalledTimes(3);
    expect(h.tasks.map((task) => task.id)).toEqual([`${restored.accountKey}:waiting`]);
    expect(restored.isActive("running")).toBe(true);
    expect(cancelled.stop).toHaveBeenCalledOnce();
    expect(restored.isActive("cancelled")).toBe(false);
    await restored.resumePending();
    expect(lookup).toHaveBeenCalledTimes(3);
    expect(h.tasks).toHaveLength(1);
  });

  it("keeps a playlist removal made while a retry checks native transfers", async () => {
    const store = await freshStore();
    await store.downloadPlaylist("p", [t("a")]);
    h.tasks.length = 0;
    const gate = deferred<Awaited<ReturnType<typeof getExistingDownloadTasks>>>();
    const lookup = vi.mocked(getExistingDownloadTasks).mockClear()
      .mockRejectedValueOnce(new Error("not ready"))
      .mockReturnValueOnce(gate.promise);
    const restored = await freshStore();
    await restored.hydrate();
    const retry = restored.downloadPlaylist("p", [t("a")]);
    await vi.waitFor(() => expect(lookup).toHaveBeenCalledTimes(2));
    await restored.removePlaylist("p");
    gate.resolve([]);
    await retry;
    expect(h.tasks).toHaveLength(0);
    expect(restored.isActive("a")).toBe(false);
  });

  it("lets a user retry a queued transfer after the native task search failed", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p");
    h.tasks.length = 0;
    vi.mocked(getExistingDownloadTasks).mockRejectedValueOnce(new Error("not ready"));
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.isActive("a")).toBe(false);
    await restored.downloadTrack(t("a"), "track");
    expect(h.tasks).toHaveLength(1);
    await finishTask(restored, "a", MP3_HEAD);
    expect(restored.hasOwner("playlist:p")).toBe(true);
    expect(restored.hasOwner("track")).toBe(true);
  });

  it("repairs a corrupt committed line without losing valid changes on either side", async () => {
    seedDownloads(["a", "b"]);
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p2");
    await store.downloadTrack(t("b"), "playlist:p3");
    const original = new TextDecoder().decode(h.files.get(index));
    h.files.set(index, new TextEncoder().encode(original.replace("\n", "\nbroken\n")));
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.hasOwner("playlist:p2")).toBe(true);
    expect(restored.hasOwner("playlist:p3")).toBe(true);
    expect(JSON.parse(new TextDecoder().decode(h.files.get(index)))).toHaveLength(2);
    await restored.downloadTrack(t("a"), "track");
    const next = await freshStore();
    await next.hydrate();
    expect(next.hasOwner("track")).toBe(true);
    expect(next.listRecords()).toHaveLength(2);
  });

  it("uses the last checkpoint when the current checkpoint is corrupt", async () => {
    seedDownloads(["a"]);
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p2");
    h.files.set(index + ".previous", h.files.get(index)!);
    h.files.set(index, new TextEncoder().encode("broken\n"));
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.hasOwner("playlist:p2")).toBe(true);
    expect(JSON.parse(new TextDecoder().decode(h.files.get(index)))).toHaveLength(1);
    expect(h.files.has(index + ".previous")).toBe(false);
  });

  it("writes small deltas, restores a partial batch and only submits missing transfers", async () => {
    const store = await freshStore();
    const tracks = Array.from({ length: 1_000 }, (_, i) => ({
      ...t(`track${i}`, "album" + Math.floor(i / 10)), has_cover: false,
    }));
    await store.downloadPlaylist("p", tracks);
    for (const track of tracks) await finishTask(store, track.id, MP3_HEAD);
    const bytes = h.writes.reduce((total, write) => total + new TextEncoder().encode(write.value).length, 0);
    expect(bytes).toBeLessThan(500_000);
    expect(h.writes.slice(1).every(({ value }) => value.length < 1_000)).toBe(true);
    await store.downloadPlaylist("p", [t("done"), t("attached"), t("waiting")]);
    await finishTask(store, "done", MP3_HEAD);
    const task = h.tasks.find((item) => item.id.endsWith(":attached"))!;
    vi.mocked(getExistingDownloadTasks).mockResolvedValue([
      task as unknown as Awaited<ReturnType<typeof getExistingDownloadTasks>>[number],
    ]);
    h.tasks.length = 0;
    const restored = await freshStore();
    await restored.hydrate();
    await vi.waitFor(() => expect(h.tasks).toHaveLength(1));
    expect(h.tasks[0].id).toBe(`${restored.accountKey}:waiting`);
    expect(restored.isActive("attached")).toBe(true);
    expect(restored.listRecords()).toHaveLength(1001);
    expect(restored.hasOwner("playlist:p")).toBe(true);
    expect(restored.catalog.totalBytes).toBe(MP3_HEAD.length * 1001);
  });

  it("settles an already-completed background transfer during hydration", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "track");
    const task = { ...h.tasks[0], state: "DONE" };
    h.files.set(task.destination, MP3_HEAD);
    vi.mocked(getExistingDownloadTasks).mockResolvedValue([
      task as unknown as Awaited<ReturnType<typeof getExistingDownloadTasks>>[number],
    ]);
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.isDownloaded("a")).toBe(true);
    await vi.waitFor(() => expect(completeHandler).toHaveBeenCalledWith(task.id));
    expect(h.tasks).toHaveLength(1);
  });

  // The response's type is gone by then, so the bytes have to do.
  it("judges a transfer that finished while the app was closed by its bytes", async () => {
    // 128 kbps, 44.1 kHz: a header every 417 bytes.
    const frames = (count: number) => {
      const bytes = new Uint8Array(417 * count);
      for (let at = 0; at < bytes.length; at += 417) bytes.set([0xff, 0xfb, 0x90, 0x00], at);
      return bytes;
    };
    const join = (...parts: Uint8Array[]) => new Uint8Array(parts.flatMap((part) => [...part]));
    const text = (value: string) => new TextEncoder().encode(value);
    const box = (size: number[], name: string) => join(new Uint8Array(size), text(name), new Uint8Array(24));
    const cases: [string, Uint8Array, string | false][] = [
      ["padding, then MP3 frames", join(new Uint8Array(5_000), frames(4)), "mp3"],
      ["junk with a false start, then MP3 frames", join(new Uint8Array([1, 0xff, 0xfb, 0x90, 0]), frames(4)), "mp3"],
      ["one stray frame header", join(new Uint8Array(300), frames(1), new Uint8Array(2_000)), false],
      ["an MP4 that starts with padding", box([0, 0, 0, 32], "free"), "m4a"],
      ["an MP4 that starts with 40 MB of audio", box([2, 0x62, 0x5a, 0], "mdat"), "m4a"],
      ["an error page", text(`<html>${"Přihlášení ÿ ".repeat(5_000)}</html>`), false],
      ["an error body", text("file missing on disk\n"), false],
      ["an error body with a box name in place", text("The free plan has no downloads\n"), false],
      ["an indented error body with a box name in place", text("\n\n\n\nfree plan only\n"), false],
      ["an HLS playlist", text("#EXTM3U\n#EXT-X-VERSION:7\n"), false],
    ];
    for (const [name, bytes, extension] of cases) {
      h.files.clear();
      h.tasks.length = 0;
      vi.mocked(getExistingDownloadTasks).mockResolvedValue([]);
      const store = await freshStore();
      await store.downloadTrack(t("a"), "track");
      const task = { ...h.tasks[0], state: "DONE" };
      h.files.set(task.destination, bytes);
      vi.mocked(getExistingDownloadTasks).mockResolvedValue([
        task as unknown as Awaited<ReturnType<typeof getExistingDownloadTasks>>[number],
      ]);
      const restored = await freshStore();
      await restored.hydrate();
      await vi.waitFor(() => expect(restored.isActive("a"), name).toBe(false));
      expect(restored.isDownloaded("a"), name).toBe(!!extension);
      if (extension) expect(restored.uriFor("a")?.endsWith(`/a.${extension}`), name).toBe(true);
    }
  });

  it("enumerates shared files once and caches local URI objects", async () => {
    const ids = Array.from({ length: 1_000 }, (_, i) => `id${i}`);
    seedDownloads(ids, "track", true);
    const store = await freshStore();
    const { readDirectoryAsync } = await import("expo-file-system/legacy");
    const { File } = await import("expo-file-system");
    const exists = vi.spyOn(File.prototype, "exists", "get");
    await store.hydrate();
    expect(readDirectoryAsync).toHaveBeenCalledTimes(2);
    expect(exists.mock.calls.length).toBeLessThan(10);
    exists.mockRestore();
    const uri = vi.spyOn(File.prototype, "uri", "get");
    for (const id of ids) expect(store.coverUriFor(id)).toBe(store.albumCoverUriFor("album1"));
    expect(uri).toHaveBeenCalledOnce();
    uri.mockRestore();
  });

  it("leaves a readable v2 index in place when the migration write fails", async () => {
    seedDownloads(["a"]);
    const store = await freshStore();
    const before = h.kv.get(INDEX_KEY);
    h.beforeWrite = async () => { throw new Error("storage full"); };
    await store.downloadTrack(t("a"), "playlist:p2");
    expect(h.kv.get(INDEX_KEY)).toBe(before);
    expect(h.files.has(index)).toBe(false);
    h.beforeWrite = async () => {};
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.isDownloaded("a")).toBe(true);
    await restored.downloadTrack(t("a"), "playlist:p2");
    expect(h.kv.has(INDEX_KEY)).toBe(false);
    expect(h.files.has(index)).toBe(true);
  });

  it("keeps summary and list snapshots stable through activity and ownership checks", async () => {
    seedDownloads(["a", "b"], "playlist:p", true);
    const store = await freshStore();
    await store.hydrate();
    const { downloadSummarySnapshot } = await import("../lib/downloads/download-summary");
    const { downloadedTracksSnapshot } = await import("../lib/downloads/downloaded-tracks");
    const list = vi.spyOn(store, "listRecords");
    const before = downloadedTracksSnapshot(store);
    const summary = downloadSummarySnapshot(store);
    expect(summary).toMatchObject({ count: 2, bytes: MP3_HEAD.length * 2 });
    expect(summary.recent).toHaveLength(1);
    expect(before.tracks.map((track) => track.id)).toEqual(["a", "b"]);
    const cover = deferred<Response>();
    h.fetchImpl = () => cover.promise;
    await store.downloadTrack(t("a"), "track");
    await store.downloadTrack(t("c", "extra"), "track");
    expect(downloadedTracksSnapshot(store)).toBe(before);
    expect(downloadSummarySnapshot(store)).toBe(summary);
    await finishTask(store, "c", MP3_HEAD);
    const after = downloadedTracksSnapshot(store);
    expect(after.tracks.map((track) => track.id)).toEqual(["c", "a", "b"]);
    cover.resolve(coverResponse());
    await vi.waitFor(() => expect(store.coverUriFor("c")).toBeDefined());
    expect(downloadedTracksSnapshot(store)).toBe(after);
    expect(downloadSummarySnapshot(store).recent.map(({ trackId }) => trackId)).toEqual(["c", "a"]);
    await store.removePlaylist("p");
    expect(downloadSummarySnapshot(store)).toMatchObject({ count: 2, bytes: MP3_HEAD.length * 2 });
    expect(downloadedTracksSnapshot(store).tracks.map(({ id }) => id)).toEqual(["c", "a"]);
    expect(list).not.toHaveBeenCalled();
  });

  it("keeps the previous checkpoint and ignores only a torn last append", async () => {
    seedDownloads(["a", "b"]);
    const store = await freshStore();
    await store.downloadTrack(t("a"), "playlist:p2");
    await store.downloadTrack(t("b"), "playlist:p2");
    const bytes = h.files.get(index)!;
    h.files.set(index + ".previous", new Uint8Array([...bytes, 91, 91]));
    h.files.delete(index);
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.tracksForOwner("playlist:p2")).toHaveLength(2);
    await restored.removePlaylist("p2");
    expect(h.files.has(index)).toBe(true);
    expect(h.files.has(index + ".previous")).toBe(false);
    const second = await freshStore();
    await second.hydrate();
    expect(second.hasOwner("playlist:p2")).toBe(false);
    expect(second.hasOwner("playlist:p1")).toBe(true);
  });

  it("withholds the native acknowledgement until a failed write is recovered", async () => {
    const store = await freshStore();
    await store.downloadTrack({ ...t("a"), has_cover: false }, "track");
    const file = (await import("expo-file-system")).File;
    const fail = vi.spyOn(file.prototype, "write").mockImplementationOnce(() => { throw new Error("no space"); });
    await finishTask(store, "a", MP3_HEAD);
    expect(completeHandler).not.toHaveBeenCalled();
    fail.mockRestore();
    await store.downloadTrack(t("a"), "playlist:p");
    expect(completeHandler).toHaveBeenCalledWith(`${store.accountKey}:a`);
    const restored = await freshStore();
    await restored.hydrate();
    expect(restored.hasOwner("playlist:p")).toBe(true);
  });

  it("skips an unreadable journal without overwriting it on the next action", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "track");
    await finishTask(store, "a", MP3_HEAD);
    const bytes = h.files.get(index)!;
    h.readError = new Error("protected");
    const restored = await freshStore();
    await restored.downloadTrack(t("b"), "track");
    expect(h.files.get(index)).toBe(bytes);
  });

  it("keeps a shared task until the last owner leaves and ignores a late completion", async () => {
    const store = await freshStore();
    await store.downloadTrack(t("a"), "first");
    await store.downloadTrack(t("a"), "second");
    const task = h.tasks[0];
    await store.removeOwner("a", "first");
    expect(task.stop).not.toHaveBeenCalled();
    await store.removeOwner("a", "second");
    expect(task.stop).toHaveBeenCalledOnce();
    await store.downloadTrack(t("a"), "new");
    task.cbs.done?.();
    expect(store.isActive("a")).toBe(true);
    expect(store.isDownloaded("a")).toBe(false);
  });

  it("makes audio playable before covers, bounds parallelism and aborts unowned requests", async () => {
    const store = await freshStore();
    const signals: AbortSignal[] = [];
    const gate = deferred<Response>();
    h.fetchImpl = (_url, init) => {
      signals.push((init as { signal: AbortSignal }).signal);
      return gate.promise;
    };
    const tracks = ["a", "b", "c", "d"].map((id) => t(id, id));
    await store.downloadPlaylist("p", tracks);
    await Promise.all(tracks.map(({ id }) => finishTask(store, id, MP3_HEAD)));
    expect(store.listRecords()).toHaveLength(4);
    expect(signals).toHaveLength(3);
    await store.removeOwner("a", "playlist:p");
    expect(signals[0].aborted).toBe(true);
    store.retire();
    expect(signals.every((signal) => signal.aborted)).toBe(true);
    gate.resolve(coverResponse());
  });

  it("shares progress scans, counts duplicate positions and ignores unrelated changes", async () => {
    const store = await freshStore();
    await store.hydrate();
    const { playlistProgress } = await import("../lib/downloads/playlist-progress");
    const tracks = [t("a"), t("a"), t("b")];
    const selector = playlistProgress(store, tracks);
    expect(playlistProgress(store, tracks)).toBe(selector);
    const changed = vi.fn();
    const detach = selector.subscribe(changed);
    const initial = selector.read();
    const checks = vi.spyOn(store, "isDownloaded");
    await store.downloadTrack(t("c"), "track");
    expect(selector.read()).toBe(initial);
    expect(checks).not.toHaveBeenCalled();
    await store.downloadTrack(t("a"), "track");
    expect(selector.read().active).toBe(2);
    await finishTask(store, "a", MP3_HEAD);
    expect(selector.read()).toMatchObject({ downloaded: 2, active: 0, total: 3, status: "partial" });
    detach();
  });

  it("distinguishes complete availability from each playlist's retained tracks", async () => {
    seedDownloads(["a", "b"], "playlist:first");
    const store = await freshStore();
    await store.hydrate();
    const { playlistProgress } = await import("../lib/downloads/playlist-progress");
    const tracks = [t("a"), t("a"), t("b")];
    const first = playlistProgress(store, tracks, "first");
    const second = playlistProgress(store, tracks, "second");
    const changed = vi.fn();
    const stop = second.subscribe(changed);
    expect(first.read()).toMatchObject({ status: "downloaded", retained: 3 });
    expect(second.read()).toMatchObject({ status: "downloaded", retained: 0 });
    await store.downloadPlaylist("second", [t("a")]);
    expect(second.read()).toMatchObject({ status: "downloaded", retained: 2 });
    await store.downloadPlaylist("second", tracks);
    expect(second.read()).toMatchObject({ status: "downloaded", retained: 3 });
    await store.removePlaylist("first");
    expect(first.read()).toMatchObject({ status: "downloaded", retained: 0 });
    expect(second.read()).toMatchObject({ status: "downloaded", retained: 3 });
    expect(createDownloadTask).not.toHaveBeenCalled();
    stop();
  });
});

describe("conditional download reads", () => {
  it.each(["invalidated", "expired", "manual write", "confirmed 200", "confirmed 304"])(
    "only reconciles a shared screen read after a server answer (%s)",
    async (scenario) => {
      seedDownloads(["a", "removed"], "playlist:p");
      const store = await freshStore();
      await store.downloadPlaylist("p", [t("pending")]);
      h.kv.set(`auto-download.playlists.v1:v2:${store.accountKey}`, JSON.stringify(["p"]));
      const { setAutoDownloadAccount } = await import("../lib/downloads/auto-download");
      const { playlistTracksOptions } = await import("../lib/playlist-tracks-query");
      const { QueryClient, QueryObserver } = await import("@tanstack/react-query");
      const client = new QueryClient();
      const auto = setAutoDownloadAccount(store, client);
      const options = playlistTracksOptions("alice", "p");
      const { qk } = await import("../lib/query-keys");
      const key = qk.playlistTracks("alice", "p");
      const cached = { ...serverTracks(scenario === "confirmed 304" ? ["a"] : []), etag: "v1" };
      client.setQueryData(key, cached, { updatedAt: 1 });
      if (scenario === "invalidated") await client.invalidateQueries({ queryKey: key });
      const gate = deferred<{ etag: string; data: ReturnType<typeof serverTracks> | null }>();
      h.conditional.mockReturnValueOnce(gate.promise);
      const sweep = auto.syncAll();
      await vi.waitFor(() => expect(h.conditional).toHaveBeenCalledWith("p", "v1"));
      const close = new QueryObserver(client, options).subscribe(() => {});
      if (scenario === "manual write") client.setQueryData(key, { ...cached, etag: "local" });
      const confirmed = scenario === "confirmed 200" || scenario === "confirmed 304";
      if (!confirmed) close();
      else if (scenario === "confirmed 200") gate.resolve({ data: serverTracks(["a"]), etag: "v2" });
      else gate.resolve({ data: null, etag: "v1" });
      await sweep;
      if (confirmed) close();

      expect(h.conditional).toHaveBeenCalledOnce();
      expect(store.isDownloaded("a")).toBe(true);
      expect(store.isDownloaded("removed")).toBe(!confirmed);
      expect(store.isActive("pending")).toBe(!confirmed);
      expect(client.getQueryState(key)?.isInvalidated).toBe(scenario === "invalidated");
      client.clear();
    },
  );

  it("reconciles a confirmed count update against the original membership", async () => {
    seedDownloads(["a", "removed"], "playlist:p");
    const store = await freshStore();
    h.kv.set(`auto-download.playlists.v1:v2:${store.accountKey}`, JSON.stringify(["p"]));
    const { QueryClient } = await import("@tanstack/react-query");
    const { setAutoDownloadAccount } = await import("../lib/downloads/auto-download");
    const { tagList, listTag } = await import("../lib/list-tags");
    const { qk } = await import("../lib/query-keys");
    const client = new QueryClient();
    const key = qk.playlistTracks("alice", "p");
    const base = "a".repeat(64);
    const next = "b".repeat(64);
    const etag = `"${"c".repeat(64)}"`;
    client.setQueryData(key, tagList({ ...serverTracks(["a"]), etag: "v1" }, base));
    h.conditional.mockResolvedValueOnce({ data: { base, etag, counts: [3] }, base: next });
    await setAutoDownloadAccount(store, client).syncAll();
    expect(h.conditional).toHaveBeenCalledOnce();
    expect(client.getQueryData(key)).toMatchObject({ etag, tracks: [{ track_id: "a", play_count: 3 }] });
    expect(listTag(client.getQueryData(key))).toBe(next);
    expect(store.isDownloaded("a")).toBe(true);
    expect(store.isDownloaded("removed")).toBe(false);
    client.clear();
  });

  it("keeps a download when an add overtakes the last playlist recheck", async () => {
    seedDownloads(["a"], "playlist:p");
    const store = await freshStore();
    await store.hydrate();
    h.kv.set(`auto-download.playlists.v1:v2:${store.accountKey}`, JSON.stringify(["p"]));
    const { QueryClient } = await import("@tanstack/react-query");
    const { setAutoDownloadAccount } = await import("../lib/downloads/auto-download");
    const { addTrackToPlaylist } = await import("../lib/add-to-playlist");
    const { invalidateLibrary, qk } = await import("../lib/query-keys");
    const client = new QueryClient();
    const key = qk.playlistTracks("alice", "p");
    const auto = setAutoDownloadAccount(store, client);
    const recheck = deferred<{ data: null }>();
    h.conditional.mockImplementationOnce(async () => {
      invalidateLibrary(client);
      return { data: serverTracks([]), etag: "empty" };
    }).mockReturnValueOnce(recheck.promise);

    const sweep = auto.syncAll();
    await vi.waitFor(() => expect(h.conditional).toHaveBeenLastCalledWith("p", "empty"));
    await expect(addTrackToPlaylist({
      queryClient: client, userId: "alice", trackId: "a",
      target: { kind: "existing", playlist: {
        id: "p", name: "Mix", owner_id: "alice", visibility: "private", is_smart: false,
        effective_role: "owner", created_at: "", updated_at: "",
      } },
    })).resolves.toEqual({ ok: true });
    recheck.resolve({ data: null });
    await sweep;

    expect(h.conditional).toHaveBeenCalledTimes(2);
    expect(store.isDownloaded("a")).toBe(true);
    expect(client.getQueryData(key)).toBeUndefined();
    expect(client.getQueryState(key)?.isInvalidated).toBe(true);
    h.conditional.mockResolvedValueOnce({ data: serverTracks(["a"]), etag: "added" });
    await auto.syncAll();
    expect(h.conditional).toHaveBeenLastCalledWith("p", undefined);
    expect(client.getQueryData(key)).toMatchObject({ etag: "added" });
    expect(store.isDownloaded("a")).toBe(true);
    client.clear();
  });

  it("withholds transfers and sweep reads during account revalidation", async () => {
    const { setDownloadAccount } = await import("../lib/downloads/download-store");
    const store = setDownloadAccount("alice", () => h.suspended);
    h.suspended = true;
    const auto = await autoStore(store);
    await auto.syncAll();
    await store.downloadPlaylist("p", [t("a")]);
    expect(h.listPlaylistTracks).not.toHaveBeenCalled();
    expect(h.tasks).toHaveLength(0);
    h.suspended = false;
    await store.resumePending();
    expect(h.tasks).toHaveLength(1);
  });

  it("coalesces overlapping sweeps and follows up only for dirtied playlists", async () => {
    const store = await freshStore();
    h.kv.set(`auto-download.playlists.v1:v2:${store.accountKey}`, JSON.stringify(["a", "b", "c", "d"]));
    const { setAutoDownloadAccount } = await import("../lib/downloads/auto-download");
    const auto = setAutoDownloadAccount(store);
    const gate = deferred<ReturnType<typeof serverTracks>>();
    h.listPlaylistTracks.mockReturnValueOnce(gate.promise);
    const first = auto.syncAll();
    await vi.waitFor(() => expect(h.listPlaylistTracks).toHaveBeenCalledOnce());
    expect(auto.syncAll()).toBe(first);
    await auto.syncWithTracks("a", []);
    await auto.syncWithTracks("a", []);
    gate.resolve(serverTracks([]));
    await first;
    expect(h.listPlaylistTracks.mock.calls.map(([id]) => id)).toEqual(["a", "a", "b", "c", "d"]);
  });

  it("does not mistake the screen observing our own response for another edit", async () => {
    const store = await freshStore();
    const { QueryClient } = await import("@tanstack/react-query");
    const { qk } = await import("../lib/query-keys");
    const client = new QueryClient();
    const auto = await autoStore(store, "p2", client);
    const key = qk.playlistTracks("alice", "p2");
    client.setQueryData(key, { ...serverTracks(["a"]), etag: "v1" });
    const response = serverTracks(["a"]);
    h.conditional.mockResolvedValue({ data: response, etag: "v2" });
    const gate = deferred<Record<string, never>>();
    const cookies = vi.fn(() => gate.promise);
    h.cookieRead = cookies;
    const sync = auto.syncAll();
    await vi.waitFor(() => expect(cookies).toHaveBeenCalledOnce());
    const observed = client.getQueryData<PlaylistTracks>(key)!;
    // React Query reuses the equal rows even though the validator changed.
    expect(observed).toMatchObject({ etag: "v2" });
    expect(observed.tracks).not.toBe(response.tracks);
    await auto.syncWithTracks("p2", [t("a")], { entries: observed.tracks });
    gate.resolve({});
    await sync;
    expect(h.conditional).toHaveBeenCalledOnce();
    expect(h.tasks).toHaveLength(1);
    client.clear();
  });

  it("joins a screen read and reuses a complete 304 snapshot to repair a missing file", async () => {
    const store = await freshStore();
    h.kv.set(`auto-download.playlists.v1:v2:${store.accountKey}`, JSON.stringify(["p"]));
    const { setAutoDownloadAccount } = await import("../lib/downloads/auto-download");
    const { playlistTracksOptions } = await import("../lib/playlist-tracks-query");
    const { QueryClient } = await import("@tanstack/react-query");
    const client = new QueryClient();
    const auto = setAutoDownloadAccount(store, client);
    await auto.hydrate();
    const gate = deferred<{ etag: string; data: ReturnType<typeof serverTracks> }>();
    h.conditional.mockReturnValueOnce(gate.promise);
    const screen = client.fetchQuery(playlistTracksOptions("alice", "p"));
    const sweep = auto.syncAll();
    await Promise.resolve();
    await Promise.resolve();
    gate.resolve({ etag: "v1", data: serverTracks(["a"]) });
    await Promise.all([screen, sweep]);
    expect(h.conditional).toHaveBeenCalledOnce();
    await finishTask(store, "a", MP3_HEAD);
    await store.removePlaylist("p");
    h.conditional.mockResolvedValueOnce({ etag: "v1", data: null });
    await auto.syncAll();
    expect(h.conditional).toHaveBeenLastCalledWith("p", "v1");
    expect(store.isActive("a")).toBe(true);
    client.clear();
    h.conditional.mockResolvedValueOnce({ data: null });
    h.listPlaylistTracks.mockResolvedValueOnce(serverTracks(["b"]));
    await auto.syncAll();
    expect(h.listPlaylistTracks).toHaveBeenCalledOnce();
    expect(store.isActive("a")).toBe(false);
    expect(store.isActive("b")).toBe(true);
    client.clear();
  });
});
