/** The root layout's launch, with the real auth, query cache and offline store. */
import type { Me, TrackListItem } from "@music-library/core";
import { useQuery } from "@tanstack/react-query";
import { act, useEffect, type ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { qk } from "../lib/query-keys";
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
}));
vi.mock("expo-router/react-navigation", () => ({ ThemeProvider: Pass, DarkTheme: {}, DefaultTheme: {} }));
vi.mock("expo-constants", () => ({ default: { expoConfig: { version: "1" } } }));
vi.mock("expo-status-bar", () => ({ StatusBar: () => null }));
vi.mock("react-native-gesture-handler", () => ({ GestureHandlerRootView: Pass }));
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
}));
vi.mock("../context/favorites", () => ({ flushPendingFavoriteRemovals: async () => {} }));
vi.mock("../lib/downloads", () => ({ DownloadsProvider: Pass }));
vi.mock("../lib/downloads/download-store", () => ({ downloadStore: { isDownloaded: () => false } }));
vi.mock("../lib/media-files", () => ({ expireMediaFiles: async () => {} }));
vi.mock("../lib/form-fetch", () => ({ formFetch: undefined }));
vi.mock("../lib/crash-reporting", () => ({
  recordCrashBreadcrumb() {}, reportError() {}, setCrashRoute() {},
}));
vi.mock("../theme/theme", () => ({ ThemeProvider: Pass, useTheme: () => ({ scheme: "dark", color: {} }) }));
vi.mock("../components/remote-control-indicator", () => ({ RemoteControlIndicator: () => null }));
vi.mock("../components/add-confirmation/add-confirmation-overlay", () => ({ AddConfirmationOverlay: () => null }));
vi.mock("../components/carplay-bridge", () => ({ CarPlayBridge: () => null }));
vi.mock("../components/siri-media-bridge", () => ({ SiriMediaBridge: () => null }));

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
  h.files.set("doc/query-cache/react-query.json", JSON.stringify({
    timestamp: Date.now(), buster: "v3:1", accountId: owner,
    clientState: { mutations: [], queries: [{
      queryKey: qk.recent(owner), queryHash: JSON.stringify(qk.recent(owner)),
      state: { data: [cachedTrack], dataUpdatedAt: 1, status: "success", fetchStatus: "idle" },
    }] },
  }));
}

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
  home = [];
  synced = [];
  requests = [];
  vi.stubGlobal("fetch", async (path: string) => {
    requests.push(path);
    if (path === "/api/auth/me") return new Promise<Response>((resolve) => { answerMe = resolve; });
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
