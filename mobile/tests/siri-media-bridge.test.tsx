import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { SiriMediaBridge } from "../components/siri-media-bridge";
import { trackSiriMediaItem } from "../lib/siri-media";
import { qk } from "../lib/query-keys";
import { mountHeadless, until } from "./fixtures/headless-root";

const h = vi.hoisted(() => ({
  vocabulary: vi.fn(),
  complete: vi.fn(),
  pending: vi.fn(),
  play: vi.fn(),
  getTrack: vi.fn(),
}));
vi.mock("../modules/siri-media", () => ({
  addSiriPlayMediaRequestListener: () => ({ remove() {} }),
  getPendingSiriMediaRequests: h.pending,
  completeSiriMediaPlayback: h.complete,
  setSiriPlaylistVocabulary: h.vocabulary,
  isSiriMediaAvailable: () => true,
  siriAuthorizationStatus: () => "authorized",
}));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  api: { listPlaylists: () => new Promise(() => {}), getTrack: h.getTrack },
  useAuth: () => ({ status: "authed", me: { id: "u" } }),
}));
vi.mock("../context/player", () => ({
  useCurrentTrack: () => null,
  usePlayerControls: () => ({ play: h.play }),
  usePlayerPlayback: () => ({}),
  isPlayingRemotely: () => true,
}));
vi.mock("../lib/offline-mode", () => ({ offlineStore: { isOffline: () => false } }));
vi.mock("../lib/diagnostics/log", () => ({ diagnosticsLog: { append: vi.fn() } }));

const client = new QueryClient();
const mount = () => mountHeadless(
  <QueryClientProvider client={client}><SiriMediaBridge /></QueryClientProvider>,
);
let unmount: () => Promise<void>;
afterEach(async () => {
  await unmount();
  client.clear();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

it("clears native vocabulary when the last playlist disappears, never while loading", async () => {
  h.pending.mockResolvedValue([]);
  unmount = await mount();
  expect(h.vocabulary).not.toHaveBeenCalled();
  const key = qk.playlists("u");
  await act(async () => { client.setQueryData(key, [{ name: "Mix" }]); });
  await until(() => expect(h.vocabulary).toHaveBeenCalledWith(["Mix"]));
  await act(async () => { client.setQueryData(key, []); });
  await until(() => expect(h.vocabulary).toHaveBeenLastCalledWith([]));
});

it("reports no content for a donated song withdrawn from TIDAL", async () => {
  const track = { id: "tidal:5", title: "Song", duration_ms: 1000 };
  h.pending.mockResolvedValue([{
    mediaItems: [trackSiriMediaItem(track)], requestId: "donation", mediaType: "song",
  }]);
  h.getTrack.mockResolvedValue({ ...track, source: "tidal", unavailable: true });
  unmount = await mount();
  expect(h.getTrack).toHaveBeenCalledWith(track.id, expect.anything());
  expect(h.play).not.toHaveBeenCalled();
  expect(h.complete).toHaveBeenCalledWith("donation", "noContent");
});
