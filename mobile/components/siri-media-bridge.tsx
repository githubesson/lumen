import { useCallback, useEffect, useEffectEvent, useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  api,
  pluralize,
  startShuffledListPlayback,
  useAuth,
  watchSession,
  type PlayerControls,
  type Playlist,
  type TrackListItem,
} from "@music-library/core";

import {
  useCurrentTrack,
  usePlayerControls,
  usePlayerPlayback,
} from "../context/player";
import {
  cachedSiriCatalog,
  loadSiriMediaQueue,
  resolveSiriMediaRequest,
  trackSiriMediaItem,
} from "../lib/siri-media";
import { diagnosticsLog } from "../lib/diagnostics/log";
import { offlineStore } from "../lib/offline-mode";
import { startableListTracks } from "../lib/use-play-queue";
import { qk } from "../lib/query-keys";
import { QUERY_STALE_TIME } from "../lib/query-policy";
import {
  addSiriPlayMediaRequestListener,
  completeSiriMediaPlayback,
  donateSiriPlayback,
  getPendingSiriMediaRequests,
  isSiriMediaAvailable,
  requestSiriAuthorization,
  setSiriPlaylistVocabulary,
  siriAuthorizationStatus,
  type SiriAuthorizationStatus,
  type SiriPlayMediaRequest,
} from "../modules/siri-media";

const JS_REQUEST_TIMEOUT_MS = 25_000;
const PLAYER_HANDOFF_DELAY_MS = 350;
const MAX_HANDLED_REQUESTS = 100;

function requestTitle(request: SiriPlayMediaRequest) {
  return (
    request.mediaName ??
    request.mediaContainer?.title ??
    request.mediaItems[0]?.title
  );
}

function waitForPlayerHandoff() {
  return new Promise<void>((resolve) => {
    setTimeout(resolve, PLAYER_HANDOFF_DELAY_MS);
  });
}

/**
 * Headless bridge between SiriKit and the authenticated React player.
 *
 * Native requests may arrive before React has mounted during a background
 * launch, so the module retains them and this component drains that queue
 * after installing its live listener.
 */
export function SiriMediaBridge() {
  const { status, me } = useAuth();
  const queryClient = useQueryClient();
  const userId = me?.id;
  const controls = usePlayerControls();
  const current = useCurrentTrack();
  const { isPlaying, shuffle } = usePlayerPlayback();
  const handledRef = useRef(new Set<string>());
  const lastDonationRef = useRef<string | null>(null);
  const [authorization, setAuthorization] = useState<SiriAuthorizationStatus>(
    () => siriAuthorizationStatus(),
  );
  const available = isSiriMediaAvailable();

  const playlistsQuery = useQuery({
    queryKey: qk.playlists(userId),
    queryFn: ({ signal }) => api.listPlaylists({ signal }),
    enabled: available && authorization === "authorized" && status === "authed",
    staleTime: QUERY_STALE_TIME.default,
  });

  useEffect(() => {
    if (!available || status !== "authed") return;
    if (authorization !== "notDetermined") return;
    void requestSiriAuthorization().then(setAuthorization);
  }, [authorization, available, status]);

  useEffect(() => {
    const playlists = playlistsQuery.data;
    if (!playlists?.length) return;
    void setSiriPlaylistVocabulary(
      playlists.map((playlist: Playlist) => playlist.name),
    );
  }, [playlistsQuery.data]);

  const rememberRequest = useCallback((requestId: string) => {
    const handled = handledRef.current;
    if (handled.has(requestId)) return false;
    handled.add(requestId);
    if (handled.size > MAX_HANDLED_REQUESTS) {
      handled.delete(handled.values().next().value!);
    }
    return true;
  }, []);

  const handleRequest = useCallback(
    async (request: SiriPlayMediaRequest) => {
      // Auth hydration is normally quick. Leave the request in native pending
      // storage and let the effect below drain it again on the next render.
      if (status === "loading") return;
      if (!rememberRequest(request.requestId)) return;

      const requestedTitle = requestTitle(request);
      diagnosticsLog.append({
        scope: "siri",
        level: "info",
        event: "siri-request",
        message: `Play request received (${request.mediaType})`,
        title: requestedTitle,
      });

      if (status !== "authed") {
        diagnosticsLog.append({
          scope: "siri",
          level: "warn",
          event: "siri-auth-required",
          message: "Siri playback reached Lumen without an authenticated session.",
          title: requestedTitle,
        });
        await completeSiriMediaPlayback(request.requestId, "requiresAppLaunch");
        return;
      }

      const controller = new AbortController();
      const timeout = setTimeout(
        () => controller.abort(),
        JS_REQUEST_TIMEOUT_MS,
      );
      // The work ends with its session. Not completed here, the request stays
      // pending in native, and the next account's bridge (or the signed-out
      // one) starts it over.
      const sessionEnded = watchSession();

      try {
        const hasRequestedMedia = Boolean(
          request.mediaName ||
            request.mediaIdentifier ||
            request.mediaItems.length ||
            request.mediaContainer,
        );
        if (!hasRequestedMedia && current && !request.playShuffled) {
          controls.resume();
          await waitForPlayerHandoff();
          if (sessionEnded()) return;
          diagnosticsLog.append({
            scope: "siri",
            level: "info",
            event: "siri-resumed",
            message: "Siri resumed the current queue.",
            trackId: current.id,
            title: current.title,
          });
          await completeSiriMediaPlayback(request.requestId, "success");
          return;
        }

        const catalog = cachedSiriCatalog(queryClient, userId, () =>
          offlineStore.isOffline(),
        );
        const [entity] = hasRequestedMedia
          ? await resolveSiriMediaRequest(request, controller.signal, catalog)
          : [];
        if (hasRequestedMedia && !entity) {
          diagnosticsLog.append({
            scope: "siri",
            level: "warn",
            event: "siri-no-match",
            message: "No catalog item matched the Siri request.",
            title: requestedTitle,
          });
          await completeSiriMediaPlayback(request.requestId, "unsupported");
          return;
        }
        const loadedQueue = entity
          ? await loadSiriMediaQueue(entity, controller.signal, catalog)
          : await catalog.listRecent(100, { signal: controller.signal });
        if (sessionEnded()) return;
        const playableQueue = startableListTracks(loadedQueue);
        if (!playableQueue.length) {
          diagnosticsLog.append({
            scope: "siri",
            level: "warn",
            event: "siri-empty-queue",
            message: "The matched Siri item had no playable tracks.",
            title: entity?.title ?? requestedTitle,
          });
          await completeSiriMediaPlayback(request.requestId, "noContent");
          return;
        }

        // A shuffled start picks its own track (and turns shuffle mode on only
        // if the player accepts it), so note whichever track did start, for
        // the log and the donation.
        let started = null as TrackListItem | null;
        const play: PlayerControls["play"] = (track, queue, options) => {
          const result = controls.play(track, queue, options);
          if (result !== false) started = track;
          return result;
        };
        if (request.playShuffled) startShuffledListPlayback(play, playableQueue);
        else play(playableQueue[0], playableQueue);
        if (!started) {
          diagnosticsLog.append({
            scope: "siri",
            level: "warn",
            event: "siri-play-refused",
            message: "The player refused to start the Siri request.",
            title: entity?.title ?? requestedTitle,
          });
          await completeSiriMediaPlayback(request.requestId, "failure");
          return;
        }
        // Let React commit the queue and activate the native audio session
        // before reporting `.success` to SiriKit.
        await waitForPlayerHandoff();
        if (sessionEnded()) return;

        diagnosticsLog.append({
          scope: "siri",
          level: "info",
          event: "siri-playback-started",
          message: `Siri handed ${pluralize(playableQueue.length, "track")} to the player.`,
          trackId: started.id,
          title: started.title,
          source: entity?.type,
        });

        const container = !entity || entity.type === "song" ? null : entity;
        void donateSiriPlayback(
          trackSiriMediaItem(started),
          container,
          request.playShuffled === true,
        );
        await completeSiriMediaPlayback(request.requestId, "success");
      } catch (error) {
        if (sessionEnded()) return;
        diagnosticsLog.append({
          scope: "siri",
          level: "error",
          event: "siri-playback-error",
          message:
            error instanceof Error
              ? error.message
              : "Unknown Siri playback failure.",
          title: requestedTitle,
        });
        await completeSiriMediaPlayback(request.requestId, "failure");
      } finally {
        clearTimeout(timeout);
      }
    },
    [controls, current, queryClient, rememberRequest, status, userId],
  );

  // Reads the latest player state when a request arrives, so the listener
  // isn't reinstalled (and the pending queue re-read) on every track change.
  const onRequest = useEffectEvent((request: SiriPlayMediaRequest) => {
    void handleRequest(request);
  });

  useEffect(() => {
    if (!available) return;
    const subscription = addSiriPlayMediaRequestListener((request) =>
      onRequest(request),
    );
    // Also re-run when auth settles: requests that arrived while it was
    // loading were left in the native queue for this drain.
    void getPendingSiriMediaRequests().then((requests) => {
      for (const request of requests) onRequest(request);
    });
    return () => {
      subscription.remove();
    };
  }, [available, status]);

  useEffect(() => {
    if (authorization !== "authorized" || !current || !isPlaying) return;
    const donationKey = `${current.id}:${shuffle}`;
    if (lastDonationRef.current === donationKey) return;
    lastDonationRef.current = donationKey;
    void donateSiriPlayback(trackSiriMediaItem(current), null, shuffle);
  }, [authorization, current, isPlaying, shuffle]);

  return null;
}
