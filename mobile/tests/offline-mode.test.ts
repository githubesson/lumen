import { beforeEach, describe, expect, it, vi } from "vitest";

type Network = {
  isConnected: boolean;
  type: string;
  details?: { isConnectionExpensive: boolean };
};
const harness = vi.hoisted(() => ({
  network: (_state: Network) => {},
  get: vi.fn(),
  set: vi.fn().mockResolvedValue(undefined),
}));

vi.mock("@react-native-community/netinfo", () => ({
  default: { addEventListener: (listener: (state: Network) => void) => { harness.network = listener; } },
}));
vi.mock("@react-native-async-storage/async-storage", () => ({
  default: { getItem: harness.get, setItem: harness.set },
}));
vi.mock("../lib/downloads/download-store", () => ({
  downloadStore: { isDownloaded: (id: string) => id === "downloaded" },
}));

beforeEach(() => {
  vi.resetModules();
  harness.get.mockReset().mockResolvedValue(null);
  harness.set.mockClear();
});

describe("offline playback policy", () => {
  it("awaits a saved preference once and immediately gates new streams", async () => {
    harness.get.mockResolvedValue("1");
    const { offlineStore, isTrackPlayableOffline } = await import("../lib/offline-mode");
    offlineStore.start();
    expect(await offlineStore.isOfflineAfterHydration()).toBe(true);
    expect(harness.get).toHaveBeenCalledOnce();
    expect(isTrackPlayableOffline("stream")).toBe(false);
    expect(isTrackPlayableOffline("downloaded")).toBe(true);
    expect(offlineStore.canPrefetch()).toBe(false);
  });

  it("keeps an explicit choice made while the saved preference was loading", async () => {
    const { offlineStore } = await import("../lib/offline-mode");
    harness.get.mockResolvedValue("1");
    offlineStore.start();
    offlineStore.setForced(false);
    expect(await offlineStore.isOfflineAfterHydration()).toBe(false);
    expect(harness.set).toHaveBeenCalledWith("offline-mode.forced.v1", "0");
  });

  it("holds sync, but not queries, until the user shown at launch is confirmed", async () => {
    const { offlineStore } = await import("../lib/offline-mode");
    await offlineStore.isOfflineAfterHydration();
    harness.network({ isConnected: true, type: "wifi" });
    const changed = vi.fn();
    offlineStore.subscribe(changed);
    offlineStore.setSessionConfirmed(true);
    expect(changed).not.toHaveBeenCalled();

    offlineStore.setSessionConfirmed(false);
    expect(offlineStore.playbackSyncSuspended()).toBe(true);
    expect(offlineStore.canPrefetch()).toBe(false);
    expect(offlineStore.queriesPaused()).toBe(false);
    expect(offlineStore.isOffline()).toBe(false);

    offlineStore.setSessionConfirmed(true);
    expect(offlineStore.playbackSyncSuspended()).toBe(false);
    expect(changed).toHaveBeenCalledTimes(2);
  });

  it("permits speculative art on inexpensive Wi-Fi only after a single reconnect check", async () => {
    const { offlineStore } = await import("../lib/offline-mode");
    await offlineStore.isOfflineAfterHydration();
    let finish!: () => void;
    const check = new Promise<void>((resolve) => { finish = resolve; });
    const refresh = vi.fn(() => check);
    const release = offlineStore.onReconnect(refresh);
    harness.network({ isConnected: true, type: "cellular" });
    expect(offlineStore.canPrefetch()).toBe(false);
    harness.network({ isConnected: true, type: "wifi", details: { isConnectionExpensive: true } });
    expect(offlineStore.canPrefetch()).toBe(false);
    harness.network({ isConnected: true, type: "wifi", details: { isConnectionExpensive: false } });
    expect(offlineStore.canPrefetch()).toBe(true);
    expect(refresh).not.toHaveBeenCalled();
    offlineStore.setForced(true);
    expect(offlineStore.canPrefetch()).toBe(false);
    offlineStore.setForced(false);
    expect(offlineStore.playbackSyncSuspended()).toBe(true);
    expect(offlineStore.canPrefetch()).toBe(false);
    expect(refresh).toHaveBeenCalledOnce();
    finish();
    await check;
    expect(offlineStore.playbackSyncSuspended()).toBe(false);
    expect(offlineStore.canPrefetch()).toBe(true);
    release();
  });
});
