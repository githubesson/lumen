import AsyncStorage from "@react-native-async-storage/async-storage";
import NetInfo from "@react-native-community/netinfo";
import { useSyncExternalStore } from "react";
import { canStartTrack, type TrackListItem } from "@music-library/core";
import { downloadStore } from "./downloads/download-store";

/**
 * App-wide offline state, Spotify-style: offline is device connectivity loss
 * (NetInfo) OR the user's persisted "Offline mode" switch. Server-unreachable
 * while connected is intentionally NOT offline. Module singleton consumed via
 * `useSyncExternalStore`, mirroring {@link downloadStore}.
 */

const FORCED_KEY = "offline-mode.forced.v1"; // AsyncStorage; "1" | "0"

type Listener = () => void;

class OfflineStore {
  // NetInfo isConnected === null (cold start, unknown) counts as ONLINE so the
  // banner never flashes during launch. Only an explicit `false` is offline.
  private connected = true;
  private forced = false;
  private hydration?: Promise<void>;
  private unmetered = false;
  private chosen = false;
  private wasOffline = false;
  private revalidate?: () => Promise<void>;
  private sessionCheck?: Promise<void>;
  private unconfirmed = false;
  private listeners = new Set<Listener>();

  subscribe = (listener: Listener): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  isOffline = (): boolean => this.forced || !this.connected;

  isForced = (): boolean => this.forced;

  /** Offline, or back online with the cached account's cookie still unchecked. */
  queriesPaused = (): boolean => this.isOffline() || !!this.sessionCheck;

  /**
   * Hold playback writes, sockets and downloads until the app has checked the
   * cached account's cookie. Queries don't pause for the check at launch: core
   * holds their requests, so a list with nothing cached reads as loading, not
   * as empty. Native covers and a stream the user starts aren't held at launch:
   * reads that the server checks the cookie for, and holding them would hide
   * the covers this phone already has.
   */
  playbackSyncSuspended = (): boolean => this.queriesPaused() || this.unconfirmed;

  /** Whether the server has answered for the user shown at launch. */
  setSessionConfirmed(confirmed: boolean): void {
    if (this.unconfirmed === !confirmed) return;
    this.unconfirmed = !confirmed;
    this.emit();
  }

  onReconnect(refresh: () => Promise<void>): () => void {
    this.revalidate = refresh;
    return () => {
      if (this.revalidate !== refresh) return;
      this.revalidate = undefined;
      this.sessionCheck = undefined;
    };
  }

  // Only speculate on a known, inexpensive connection. User-initiated
  // streams and visible artwork still work on cellular.
  canPrefetch = (): boolean => this.unmetered && !this.playbackSyncSuspended();

  isOfflineAfterHydration = async (): Promise<boolean> => {
    this.start();
    await this.hydration;
    return this.isOffline();
  };

  /** Idempotent: subscribe to NetInfo and load the persisted forced flag. */
  start(): void {
    if (this.hydration) return;
    NetInfo.addEventListener((state) => {
      const connected = state.isConnected !== false;
      const unmetered =
        (state.type === "wifi" || state.type === "ethernet") &&
        state.details?.isConnectionExpensive !== true;
      if (connected === this.connected && unmetered === this.unmetered) return;
      this.unmetered = unmetered;
      this.connected = connected;
      this.emit();
    });
    this.hydration = AsyncStorage.getItem(FORCED_KEY)
      .then((raw) => {
        const forced = raw === "1";
        if (this.chosen || forced === this.forced) return;
        this.forced = forced;
        this.emit();
      })
      .catch(() => {
        // Best effort — an unreadable flag just means "not forced".
      });
  }

  setForced(value: boolean): void {
    if (this.chosen && value === this.forced) return;
    this.chosen = true;
    this.forced = value;
    this.emit();
    // Persistence is best-effort; the in-memory flag drives this session.
    AsyncStorage.setItem(FORCED_KEY, value ? "1" : "0").catch(() => {});
  }

  private emit(): void {
    const offline = this.isOffline();
    const reconnect = this.wasOffline && !offline;
    this.wasOffline = offline;
    if (reconnect && this.revalidate) {
      // Install the gate before notifying the player, even if React commits
      // the connection change synchronously. A later check supersedes this one.
      const check = this.revalidate();
      this.sessionCheck = check;
      const finish = () => {
        if (this.sessionCheck !== check) return;
        this.sessionCheck = undefined;
        this.emit();
      };
      void check.then(finish, finish);
    }
    for (const listener of this.listeners) listener();
  }
}

export const offlineStore = new OfflineStore();

/**
 * Stable identity; reads live singleton state. Passed to `usePlayerCore` as
 * the queue-advance gate: offline → only downloaded tracks are playable.
 */
export function isTrackPlayableOffline(trackId: string): boolean {
  return !offlineStore.isOffline() || downloadStore.isDownloaded(trackId);
}

/** A list's tracks that can start now: still available, and downloaded when
 *  offline. */
export function startableTracks<T extends TrackListItem>(tracks: readonly T[] = []): T[] {
  return tracks.filter((track) => canStartTrack(track, isTrackPlayableOffline));
}

// The third argument is required: app.json sets web.output "static", so Expo
// Router prerenders on the server and React throws "Missing getServerSnapshot"
// for two-argument calls. `useIsOffline` backs the offline banner, so without
// it `expo export --platform web` fails outright.
export function useIsOffline(options?: { waitForSession: boolean }): boolean {
  const snapshot = options?.waitForSession ? offlineStore.queriesPaused : offlineStore.isOffline;
  return useSyncExternalStore(offlineStore.subscribe, snapshot, snapshot);
}

export function usePlaybackSyncSuspended(): boolean {
  return useSyncExternalStore(
    offlineStore.subscribe,
    offlineStore.playbackSyncSuspended,
    offlineStore.playbackSyncSuspended,
  );
}

export function useCanPrefetch(): boolean {
  return useSyncExternalStore(
    offlineStore.subscribe,
    offlineStore.canPrefetch,
    offlineStore.canPrefetch,
  );
}

export function useOfflineForced(): boolean {
  return useSyncExternalStore(
    offlineStore.subscribe,
    offlineStore.isForced,
    offlineStore.isForced,
  );
}

/** offline AND not downloaded → row is dimmed/unplayable. */
export function useTrackUnavailableOffline(trackId: string): boolean {
  const offline = useIsOffline();
  const isDownloaded = () => downloadStore.isDownloaded(trackId);
  const downloaded = useSyncExternalStore(
    downloadStore.subscribe,
    isDownloaded,
    isDownloaded,
  );
  return offline && !downloaded;
}
