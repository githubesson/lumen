import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setBaseUrl, type TrackListItem } from "@music-library/core";
import { createQueueArtPrefetcher } from "../lib/queue-artwork";

const h = vi.hoisted(() => ({
  canPrefetch: true,
  headers: vi.fn(),
  prefetch: vi.fn(),
}));
vi.mock("expo-image", () => ({ Image: { prefetch: h.prefetch } }));
vi.mock("../lib/offline-mode", () => ({ offlineStore: { canPrefetch: () => h.canPrefetch } }));
vi.mock("../lib/downloads", () => ({
  sessionCookieHeader: h.headers,
  downloadStore: {
    coverUriFor: (id: string) => id === "stored" ? "file:///art.jpg" : undefined,
    albumCoverUriFor: (id: string) => id === "album" ? "file:///album.jpg" : undefined,
  },
}));

const song = (id: string, patch: Partial<TrackListItem> = {}): TrackListItem => ({
  id, title: id, duration_ms: 60_000, ...patch,
});
beforeEach(() => {
  setBaseUrl("https://lumen.test");
  h.canPrefetch = true;
  h.headers.mockReset().mockResolvedValue({ Cookie: "session=test" });
  h.prefetch.mockReset().mockResolvedValue(true);
});
afterEach(() => setBaseUrl(""));

describe("queue artwork", () => {
  it("only requests known server artwork just beyond the viewport and deduplicates it per queue", async () => {
    const queue = [
      song("visible"), song("stored"), song("unknown", { has_cover: false }),
      song("remote", { cover_url: "https://external.test/art.jpg" }), song("next"), song("far"),
    ];
    const prefetch = createQueueArtPrefetcher(queue);
    const { signal } = new AbortController();
    await prefetch(1, 128, signal);
    await prefetch(1, 128, signal);
    expect(h.prefetch).toHaveBeenCalledExactlyOnceWith(
      ["https://lumen.test/api/tracks/next/cover?size=128"],
      { cachePolicy: "memory-disk", headers: { Cookie: "session=test" } },
    );
    await createQueueArtPrefetcher([song("art", { album_id: "album" })])(0, 128, signal);
    expect(h.headers).toHaveBeenCalledOnce();
  });

  it("checks the live connection after reading cookies and ignores a closed panel", async () => {
    const prefetch = createQueueArtPrefetcher([song("next")]);
    const controller = new AbortController();
    const pending = prefetch(0, 128, controller.signal);
    h.canPrefetch = false;
    await pending;
    await prefetch(0, 128, controller.signal);
    expect(h.headers).toHaveBeenCalledOnce();
    h.canPrefetch = true;
    const closing = prefetch(0, 128, controller.signal);
    controller.abort();
    await closing;
    expect(h.prefetch).not.toHaveBeenCalled();
  });

  it("skips missing credentials and allows a retry after an image failure", async () => {
    const prefetch = createQueueArtPrefetcher([song("next")]);
    const { signal } = new AbortController();
    h.headers.mockResolvedValueOnce({});
    await prefetch(0, 128, signal);
    expect(h.prefetch).not.toHaveBeenCalled();
    h.prefetch.mockRejectedValueOnce(new Error("network"));
    await prefetch(0, 128, signal);
    await prefetch(0, 128, signal);
    expect(h.prefetch).toHaveBeenCalledTimes(2);
  });
});
