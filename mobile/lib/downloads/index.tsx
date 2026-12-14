import { useEffect, useMemo, useState, useSyncExternalStore, type ReactNode } from "react";
import { AppState, Platform } from "react-native";
import { useQueryClient } from "@tanstack/react-query";
import Constants from "expo-constants";
import * as Updates from "expo-updates";
import type { TrackListItem } from "@music-library/core";
import { downloadStore, playlistOwner, setDownloadAccount } from "./download-store";
import { setAutoDownloadAccount } from "./auto-download";
import { diagnosticsLog } from "../diagnostics/log";
import { offlineStore } from "../offline-mode";

export {
  downloadStore,
  playlistOwner,
  sessionCookieHeader,
} from "./download-store";

export { autoDownloadStore, useAutoDownload } from "./auto-download";

/**
 * Hydrates the offline store once for the app. Mount high in the tree so the
 * in-memory record map is populated before the player resolves any track URI.
 *
 * Also drives auto-download syncs for opted-in playlists: once at startup, on
 * return to foreground, and whenever connectivity comes back.
 */
export function DownloadsProvider({ children, accountId }: { children: ReactNode; accountId: string | null }) {
  const queryClient = useQueryClient();
  const [readyAccount, setReadyAccount] = useState<string | null | undefined>(undefined);
  useEffect(() => {
    const downloads = setDownloadAccount(accountId, offlineStore.playbackSyncSuspended);
    const autoDownloads = setAutoDownloadAccount(downloads, queryClient);
    // The log deliberately depends on nothing but the filesystem, so the app
    // hands it the ambient context here. `appState` is what identifies a
    // failure that happened during an unattended background sync.
    diagnosticsLog.configure({
      context: () => ({
        net: offlineStore.isOffline() ? "offline" : "online",
        appState: AppState.currentState,
      }),
      describeBuild,
    });
    // The player resolves URIs synchronously. An offline cold start has no
    // network fallback, so wait for the local inventory before mounting it.
    let disposed = false;
    const hydrating = downloads.hydrate();
    if (accountId && offlineStore.isOffline()) {
      void hydrating.then(() => {
        if (!disposed) setReadyAccount(accountId);
      });
    } else {
      // The module-level account must be switched before mounting children.
      // eslint-disable-next-line react-hooks/set-state-in-effect
      setReadyAccount(accountId);
    }
    if (accountId) void autoDownloads.syncAll();

    // Only a return from the background counts as coming back to the app.
    // iOS also reports inactive → active for Control Center, Notification
    // Center and system alerts, and each of those used to re-fetch every
    // opted-in playlist.
    let backgrounded = false;
    const appStateSub = AppState.addEventListener("change", (state) => {
      if (state === "background") backgrounded = true;
      if (state !== "active" || !backgrounded) return;
      backgrounded = false;
      if (accountId) {
        void downloads.resumePending();
        void autoDownloads.syncAll();
      }
    });

    // Reconnect only after the offline account has revalidated its session.
    // Until then its cached user and the cookie jar can disagree.
    let wasSuspended = offlineStore.playbackSyncSuspended();
    const unsubscribeOffline = offlineStore.subscribe(() => {
      const suspended = offlineStore.playbackSyncSuspended();
      if (wasSuspended && !suspended && accountId) {
        void downloads.resumePending();
        void autoDownloads.syncAll();
      }
      wasSuspended = suspended;
    });

    return () => {
      disposed = true;
      downloads.retire();
      autoDownloads.retire();
      appStateSub.remove();
      unsubscribeOffline();
    };
  }, [accountId, queryClient]);
  return readyAccount === accountId ? <>{children}</> : null;
}

/**
 * One-line build identity for the head of each log session, so a log copied
 * out of the app says which binary and which OTA update produced it.
 * `expo-updates` is inert in a dev client, where these read as null.
 */
function describeBuild(): string {
  const version = Constants.expoConfig?.version ?? "?";
  const update = Updates.isEmbeddedLaunch
    ? "embedded"
    : (Updates.updateId ?? "none");
  const channel = Updates.channel ? ` · ${Updates.channel}` : "";
  return `${version} · ${Platform.OS} ${Platform.Version} · update ${update}${channel}`;
}

export { usePlaylistDownload } from "./playlist-progress";
export type { PlaylistDownloadState, PlaylistDownloadStatus } from "./playlist-progress";

/** Whether a playlist currently owns at least one downloaded track. */
export function usePlaylistDownloaded(playlistId: string): boolean {
  // The third argument is required: app.json sets web.output "static", so Expo
  // Router prerenders on the server and React throws "Missing getServerSnapshot"
  // for two-argument calls, failing `expo export --platform web`.
  const snapshot = () => downloadStore.hasOwner(playlistOwner(playlistId));
  return useSyncExternalStore(downloadStore.subscribe, snapshot, snapshot);
}

/**
 * Offline snapshots of a playlist's downloaded tracks, in stored order.
 * Fallback data source for the playlist screen when the query cache has
 * nothing to show — only stored tracks with snapshots appear.
 */
const skipSubscription = () => () => {};
const unchanged = () => 0;

export function useDownloadedPlaylistTracks(playlistId: string, enabled = true): TrackListItem[] {
  const store = downloadStore;
  const snapshot = enabled ? store.getVersion : unchanged;
  const version = useSyncExternalStore(enabled ? store.subscribe : skipSubscription, snapshot, snapshot);
  return useMemo(
    () => enabled ? store.tracksForOwner(playlistOwner(playlistId)) : [],
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [store, enabled, playlistId, version],
  );
}
