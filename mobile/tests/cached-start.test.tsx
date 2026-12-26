/** The root layout's launch, with the real auth, query cache and offline store. */
import type { Me, Playlist, TrackListItem } from "@music-library/core";
import { useQuery } from "@tanstack/react-query";
import { act, useEffect, type ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { qk } from "../lib/query-keys";
import type { SiriPlayMediaRequest } from "../modules/siri-media";
import { mountHeadless, until } from "./fixtures/headless-root";

const h = vi.hoisted(() => {
  class Path {
    uri: string;
    constructor(parent: Path, name: string) { this.uri = parent.uri + "/" + name; }
  }
  return {
    Path,
    files: new Map<string, string>(),
    saved: new Map<string, string>(),
    Home: () => null as ReactNode,
    Player: (_: { children: ReactNode }) => null as ReactNode,
    replace: vi.fn(),
    navigation: { isReady: () => false, getRootState: () => undefined, addListener: () => () => {} },
    play: vi.fn(),
    current: null as TrackListItem | null,
    /** What Siri has asked for and the app hasn't completed, as native keeps it. */
    asked: new Map<string, SiriPlayMediaRequest>(),
    answered: [] as string[],
    ask: (_: SiriPlayMediaRequest) => {},
    network: (_: { isConnected: boolean; type: string }) => {},
  };
});
const Pass = vi.hoisted(() => ({ children }: { children?: ReactNode }) => children);

vi.mock("react-native", () => ({
  ActivityIndicator: () => null,
  View: () => null,
  AppState: { currentState: "active", addEventListener: () => ({ remove() {} }) },
}));
vi.mock("expo-router", () => ({
  Stack: Object.assign(() => <h.Home />, { Screen: () => null }),
  useRouter: () => ({ replace: h.replace }),
  useSegments: () => ["(tabs)"],
  useNavigationContainerRef: () => h.navigation,
}));
vi.mock("expo-router/react-navigation", () => ({ ThemeProvider: Pass, DarkTheme: {}, DefaultTheme: {} }));
vi.mock("expo-constants", () => ({ default: { expoConfig: { version: "1" } } }));
vi.mock("expo-status-bar", () => ({ StatusBar: () => null }));
vi.mock("react-native-gesture-handler", () => ({ GestureHandlerRootView: Pass }));
vi.mock("react-native-worklets", () => ({ scheduleOnUI: () => {} }));
vi.mock("@preeternal/react-native-cookie-manager", () => ({ default: { clearAll: async () => {} } }));
vi.mock("@react-native-community/netinfo", () => ({
  default: { addEventListener: (listener: typeof h.network) => { h.network = listener; } },
}));
vi.mock("@react-native-async-storage/async-storage", () => ({
  default: {
    getItem: async (key: string) => h.saved.get(key) ?? null,
    setItem: async (key: string, value: string) => { h.saved.set(key, value); },
    removeItem: async (key: string) => { h.saved.delete(key); },
  },
}));
vi.mock("expo-file-system", () => ({
  Directory: h.Path, File: h.Path, Paths: { document: { uri: "doc" } },
}));
vi.mock("expo-file-system/legacy", () => ({
  // Slower than the saved user's read, as a large library's cache is.
  readAsStringAsync: async (uri: string) => {
    await new Promise((resolve) => setTimeout(resolve, 5));
    return h.files.get(uri);
  },
  deleteAsync: async () => h.files.clear(),
}));
vi.mock("../context/player", () => ({
  PlayerProvider: (props: { children: ReactNode }) => <h.Player {...props} />,
  isPlayingRemotely: () => false,
  useCurrentTrack: () => h.current,
  usePlayerControls: () => ({ play: h.play, resume: h.play }),
  usePlayerPlayback: () => ({ isPlaying: false, shuffle: false }),
  usePlayTrack: () => h.play,
}));
vi.mock("../modules/siri-media", () => ({
  addSiriPlayMediaRequestListener: (listener: typeof h.ask) => {
    h.ask = listener;
    return { remove() {} };
  },
  completeSiriMediaPlayback: async (id: string, result: string) => {
    if (h.asked.delete(id)) h.answered.push(result);
  },
  donateSiriPlayback: async () => true,
  getPendingSiriMediaRequests: async () => [...h.asked.values()],
  isSiriMediaAvailable: () => true,
  setSiriPlaylistVocabulary: async () => {},
  siriAuthorizationStatus: () => "denied",
}));
vi.mock("../context/favorites", () => ({ flushPendingFavoriteRemovals: async () => {} }));
vi.mock("../lib/downloads", () => ({ DownloadsProvider: Pass }));
vi.mock("../lib/downloads/download-store", () => ({ downloadStore: { isDownloaded: () => true } }));
vi.mock("../lib/media-files", () => ({ expireMediaFiles: async () => {} }));
vi.mock("../lib/form-fetch", () => ({ formFetch: undefined }));
vi.mock("../lib/crash-reporting", () => ({
  recordCrashBreadcrumb() {}, reportError() {}, setCrashRoute() {},
}));
vi.mock("../theme/theme", () => ({ ThemeProvider: Pass, useTheme: () => ({ scheme: "dark", color: {} }) }));
vi.mock("../components/remote-control-indicator", () => ({ RemoteControlIndicator: () => null }));
vi.mock("../components/add-confirmation/add-confirmation-overlay", () => ({ AddConfirmationOverlay: () => null }));
vi.mock("../components/carplay-bridge", () => ({ CarPlayBridge: () => null }));

const user: Me = { id: "u", username: "user", role: "user", must_reset_password: false };
const cachedTrack: TrackListItem = { id: "cached", title: "Cached", duration_ms: 1 };
const freshTrack: TrackListItem = { id: "fresh", title: "Fresh", duration_ms: 1 };

let unmount: () => Promise<void>;
let answerMe: (response: Response) => void;
/** Every state Home and the player committed, in order. */
let home: string[];
let synced: string[];
let requests: string[];

/** What an earlier launch by `owner` left on disk. */
function saveCache(owner: string) {
  const query = (queryKey: readonly unknown[], data: unknown) => ({
    queryKey, queryHash: JSON.stringify(queryKey),
    state: { data, dataUpdatedAt: 1, status: "success", fetchStatus: "idle" },
  });
  h.files.set("doc/query-cache/react-query.json", JSON.stringify({
    timestamp: Date.now(), buster: "v3:1", accountId: owner,
    clientState: { mutations: [], queries: [
      query(qk.recent(owner), [cachedTrack]),
      query(qk.playlists(owner), [{ id: "mix", name: "Road Trip" } as Playlist]),
      query(qk.playlistTracks(owner, "mix"), { tracks: [{ track_id: "cached", title: "Cached", duration_ms: 1 }] }),
    ] },
  }));
}

/** "Hey Siri, play my playlist Road Trip". */
const roadTrip: SiriPlayMediaRequest = {
  requestId: "siri", mediaType: "playlist", mediaName: "Road Trip", mediaItems: [],
};
/** The same from a suggestion, which names the playlist by id. */
const suggested: SiriPlayMediaRequest = { ...roadTrip, mediaIdentifier: "lumen:playlist:mix" };

async function launch() {
  const { api, useAuth } = await import("@music-library/core");
  const { usePlaybackSyncSuspended } = await import("../lib/offline-mode");
  h.Home = function Home() {
    const { me, status } = useAuth();
    const recent = useQuery({
      queryKey: qk.recent(me?.id),
      queryFn: ({ signal }) => api.listRecent(100, { signal }),
      enabled: status === "authed",
    });
    const shown = `${me?.id ?? status}: ${recent.data?.map((track) => track.id) ?? (recent.isLoading ? "loading" : "empty")}`;
    useEffect(() => { home.push(shown); }, [shown]);
    return null;
  };
  // The player opens its sockets on the same condition.
  h.Player = function Player({ children }) {
    const { me } = useAuth();
    const suspended = usePlaybackSyncSuspended();
    const id = suspended ? undefined : me?.id;
    useEffect(() => { if (id) synced.push(id); }, [id]);
    return children;
  };
  const { default: RootLayout } = await import("../app/_layout");
  unmount = await mountHeadless(<RootLayout />);
  await until(() => expect(home).not.toEqual([]));
}

beforeEach(() => {
  vi.resetModules();
  h.files.clear();
  h.saved.clear();
  h.saved.set("auth.me.v1", JSON.stringify(user));
  h.replace.mockClear();
  h.play.mockClear();
  h.current = null;
  h.asked.clear();
  h.answered = [];
  home = [];
  synced = [];
  requests = [];
  vi.stubGlobal("fetch", async (path: string, init?: RequestInit) => {
    requests.push(path);
    if (path === "/api/auth/me") return new Promise<Response>((resolve) => { answerMe = resolve; });
    if (path === "/api/playlists") return Response.json([{ id: "theirs", name: "Their Mix" }]);
    if (path === "/api/playlists/theirs/tracks?play_counts=1" &&
        new Headers(init?.headers).get("X-Lumen-Playlist-User") === "other") {
      return Response.json({ tracks: [{ track_id: "theirs", title: "Theirs", duration_ms: 1 }] });
    }
    if (path.startsWith("/api/playlists/")) return new Response("not found", { status: 404 });
    return Response.json([freshTrack]);
  });
  saveCache("u");
});
afterEach(async () => {
  await unmount();
  vi.unstubAllGlobals();
});

it("shows the cached Home while the server is silent, and nothing but /me goes out", async () => {
  await launch();
  // Its first render already has the list: never an empty or loading Home.
  expect(home).toEqual(["u: cached"]);
  expect(requests).toEqual(["/api/auth/me"]);
  expect(synced).toEqual([]);

  await act(async () => answerMe(Response.json(user)));
  await until(() => expect(home).toEqual(["u: cached", "u: fresh"]));
  expect(synced).toEqual(["u"]);
  expect(h.replace).not.toHaveBeenCalled();
});

it("reads as loading, not empty, when the user is cached but their Home isn't", async () => {
  h.files.clear();
  await launch();
  expect(home).toEqual(["u: loading"]);
  await act(async () => answerMe(Response.json(user)));
  await until(() => expect(home.at(-1)).toBe("u: fresh"));
});

it("signs out and clears the account's cache when the session is dead", async () => {
  await launch();
  await act(async () => answerMe(new Response("unauthorized", { status: 401 })));
  expect(home).toEqual(["u: cached", "guest: empty"]);
  expect(h.replace).toHaveBeenLastCalledWith("/(auth)/welcome");
  expect(h.files.size).toBe(0);
  expect(h.saved.has("auth.me.v1")).toBe(false);
  expect(requests).toEqual(["/api/auth/me"]);
  expect(synced).toEqual([]);
});

it("starts over for a different account, which never sees or syncs the cached one's", async () => {
  await launch();
  await act(async () => answerMe(Response.json({ ...user, id: "other" })));
  await until(() => expect(home).toEqual(["u: cached", "other: loading", "other: fresh"]));
  expect(h.files.size).toBe(0);
  expect(synced).toEqual(["other"]);
  expect(requests).toEqual(["/api/auth/me", "/api/recent?limit=100"]);
});

it("doesn't show the cached user another account's saved Home", async () => {
  saveCache("other");
  await launch();
  expect(home).toEqual(["u: loading"]);
  expect(h.files.size).toBe(0);
});

it("sends the user to the password reset the server now requires", async () => {
  await launch();
  await act(async () => answerMe(Response.json({ ...user, must_reset_password: true })));
  expect(h.replace).toHaveBeenLastCalledWith("/(auth)/reset-password");
});

it("starts syncing when the server fails before the cached user has even rendered", async () => {
  vi.stubGlobal("fetch", async () => { throw new TypeError("Network request failed"); });
  await launch();
  await until(() => {
    expect(synced).toEqual(["u"]);
    expect(home.at(-1)).toBe("u: cached");
  });
});

it("keeps sync waiting through a dropped connection until the session is checked", async () => {
  await launch();
  await act(async () => h.network({ isConnected: false, type: "none" }));
  await act(async () => h.network({ isConnected: true, type: "wifi" }));
  expect(requests).toEqual(["/api/auth/me"]);
  expect(synced).toEqual([]);
  await act(async () => answerMe(Response.json(user)));
  await until(() => expect(synced).toEqual(["u"]));
});

// Siri works from the cached user's library, so all of it must end with them.
it.each([
  ["they have none by that name", roadTrip, "unsupported"],
  ["the server refuses them", suggested, "failure"],
  ["only they have", { ...roadTrip, mediaName: "Their Mix" }, "success"],
])("starts Siri over for a different account: a playlist %s", async (_whose, asked, result) => {
  h.asked.set("siri", asked);
  await launch();
  await act(async () => answerMe(Response.json({ ...user, id: "other" })));
  await until(() => expect(h.answered).toEqual([result]));
  // Nothing cached for the first user is played, or asked for as the second.
  expect(h.play.mock.calls.map(([track]) => track.id)).toEqual(result === "success" ? ["theirs"] : []);
  expect(requests.filter((path) => path.includes("mix"))).toHaveLength(asked === suggested ? 1 : 0);
});

it.each([roadTrip, suggested])("tells Siri to open the app when the session turns out dead", async (asked) => {
  h.asked.set("siri", asked);
  await launch();
  await act(async () => answerMe(new Response("unauthorized", { status: 401 })));
  await until(() => expect(h.answered).toEqual(["requiresAppLaunch"]));
  expect(h.play).not.toHaveBeenCalled();
  expect(requests).toEqual(["/api/auth/me"]);
});

it.each([
  ["started", roadTrip], ["resumed", { ...roadTrip, mediaName: undefined }],
])("doesn't call playback it %s a success once a different account has replaced it", async (_what, asked) => {
  h.current = cachedTrack;
  await launch();
  // Offline, the cached playlist plays at once; the check is still out.
  await act(async () => h.network({ isConnected: false, type: "none" }));
  h.asked.set("siri", asked);
  await act(async () => h.ask(asked));
  await until(() => expect(h.play).toHaveBeenCalledOnce());
  h.current = null;
  vi.stubGlobal("fetch", () => new Promise(() => {}));
  await act(async () => h.network({ isConnected: true, type: "wifi" }));
  await act(async () => answerMe(Response.json({ ...user, id: "other" })));
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 400)); });
  // Theirs is still loading, and only that may answer Siri.
  expect(h.answered).toEqual([]);
});

it.each([
  ["list of playlists", roadTrip, [{ id: "mix", name: "Road Trip" }]],
  ["queue", suggested, { tracks: [{ track_id: "cached", title: "Cached", duration_ms: 1 }] }],
])("drops a %s that lands after the session has ended", async (_what, asked, late) => {
  await launch();
  await act(async () => answerMe(Response.json(user)));
  let land!: () => void;
  requests = [];
  vi.stubGlobal("fetch", async (path: string) => {
    requests.push(path);
    if (path === "/api/tracks/any") return new Response("unauthorized", { status: 401 });
    return new Promise<Response>((resolve) => { land = () => resolve(Response.json(late)); });
  });
  h.asked.set("siri", asked);
  await act(async () => h.ask(asked));
  const { api } = await import("@music-library/core");
  await act(async () => { await api.getTrack("any").catch(() => {}); });
  await act(async () => land());
  await until(() => expect(h.answered).toEqual(["requiresAppLaunch"]));
  expect(h.play).not.toHaveBeenCalled();
  expect(requests).toHaveLength(2);
});
