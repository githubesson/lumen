import {
  useCallback,
  useEffect,
  useEffectEvent,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
} from "react";
import {
  useQuery,
  useQueryClient,
  type FetchQueryOptions,
  type QueryClient,
  type QueryKey,
} from "@tanstack/react-query";
import {
  api,
  displayText,
  startListPlayback,
  startShuffledListPlayback,
  toQueueItem,
  useAuth,
  watchSession,
  type Album,
  type Playlist,
  type TrackListItem,
} from "@music-library/core";

import { favoritesQueryOptions, useFavorite, useFavoriteActions } from "../context/favorites";
import {
  useCurrentTrack,
  usePlayerControls,
  usePlayerPlayback,
  usePlayerQueue,
} from "../context/player";
import {
  buildLibraryTabs,
  buildLockedTemplate,
  buildQueueTemplate,
  buildSignedOutTemplate,
  buildTrackListTemplate,
  carPlayAlbumId,
  CARPLAY_TAB,
  decodeDestination,
  greetingFor,
  nowPlayingNavButton,
  pushedTemplateId,
  trackArtwork,
  type CarPlayDestination,
} from "../lib/carplay/templates";
import { downloadStore } from "../lib/downloads";
import {
  isTrackPlayableOffline,
  offlineStore,
  useIsOffline,
} from "../lib/offline-mode";
import { playlistPreview, playlistTracksOptions } from "../lib/playlist-tracks-query";
import { useOfflineFavorites } from "../lib/use-offline-favorites";
import { startableListTracks } from "../lib/use-play-queue";
import { qk } from "../lib/query-keys";
import { QUERY_STALE_TIME, isRefusal } from "../lib/query-policy";
import {
  addCarPlayAlbumArtistListener,
  addCarPlayConnectListener,
  addCarPlayDisconnectListener,
  addCarPlayNowPlayingButtonListener,
  addCarPlayProtectedDataListener,
  addCarPlaySelectListener,
  addCarPlayUpNextListener,
  canSelectCarPlayTab,
  carPlayListLimits,
  configureCarPlayNowPlaying,
  finishCarPlaySelection,
  isCarPlayConnected,
  isCarPlayProtectedDataAvailable,
  isCarPlayTabsSupported,
  pushCarPlayList,
  pushCarPlayNowPlaying,
  selectCarPlayTab,
  setCarPlayRootList,
  setCarPlayRootTabs,
  updateCarPlayList,
  type CarPlayListTemplate,
  type CarPlaySelectEvent,
} from "../modules/carplay";

/** Matches the phone's Recent list so both share one cache entry. */
const RECENT_LIMIT = 100;
/** Fetched in one page; the head unit truncates well below this. */
const ALBUM_PAGE_LIMIT = 300;
/**
 * Track lists kept for in-place refresh. CarPlay owns the pushed stack and
 * gives us no pop callback, so entries are trimmed by age instead — a few more
 * than the stack can hold (5) covers the visible screens.
 */
const TRACKED_LIST_LIMIT = 8;
/** Leave time to open a list before the native selection expires at 10 s. */
const PLAYLIST_PREVIEW_MS = 1_000;
type PreviewFor<T> = (client: QueryClient, key: QueryKey) =>
  { subscribe: (listener: (next: T | undefined) => void) => () => void; current: () => T | undefined } | undefined;

/** A track list on screen, kept so its rows can be rebuilt and replayed.
 *  Without tracks, the server has since refused it. */
type TrackedList = { title: string; tracks: TrackListItem[] | undefined; stop?: () => void };

function subscribeToCarPlayConnection(onChange: () => void) {
  const connect = addCarPlayConnectListener(onChange);
  const disconnect = addCarPlayDisconnectListener(onChange);
  return () => {
    connect.remove();
    disconnect.remove();
  };
}

function subscribeToProtectedData(onChange: () => void) {
  const subscription = addCarPlayProtectedDataListener(onChange);
  return () => {
    subscription.remove();
  };
}

/**
 * Whether the app can read its own files. False between a cold boot and the
 * phone's first unlock — a state a car reaches often, since CarPlay is used
 * against a locked phone as a matter of course.
 *
 * Read as an external store for the same reason as the connection: the car can
 * be attached before this runtime exists, so the current value matters more
 * than the event that produced it.
 */
function useProtectedDataAvailable(): boolean {
  return useSyncExternalStore(
    subscribeToProtectedData,
    isCarPlayProtectedDataAvailable,
    isCarPlayProtectedDataAvailable,
  );
}

/**
 * Whether a car scene is attached. Read as an external store rather than
 * mirrored into state: the scene can connect before this runtime exists, and
 * `useSyncExternalStore` re-reads the snapshot on subscribe, so a connection
 * that happened between render and effect can't be missed.
 *
 * The third argument is required — app.json sets web.output "static", so Expo
 * Router prerenders on the server.
 */
function useCarPlayConnected(): boolean {
  return useSyncExternalStore(
    subscribeToCarPlayConnection,
    isCarPlayConnected,
    isCarPlayConnected,
  );
}

/**
 * Drives the CarPlay templates from the app's library data. Renders nothing on
 * the phone; mounted once, inside the player and auth providers.
 *
 * Three rules shape everything here:
 *
 *  - The car scene can connect before this runtime exists (app launched from
 *    the car's home screen), so connection is read as current state rather
 *    than waited for as an `onConnect` event.
 *  - Installing the root resets the car's navigation stack, so it runs only on
 *    connect and on account change. Every later change — a new current track,
 *    a list that finished loading — goes through `updateList`, which leaves
 *    the driver where they are.
 *  - The four browse tabs are fetched as soon as a car is attached rather than
 *    on selection. A tab that fills in after the driver has already looked at
 *    it is the one thing worse than a tab that was slow to open.
 */
export function CarPlayBridge() {
  const { refresh } = useAuth();
  const connected = useCarPlayConnected();
  const protectedData = useProtectedDataAvailable();
  // A session cached before the phone last booted can't be read until the
  // driver unlocks it, and `useAuth` can only report that as `guest`. Ask again
  // the moment the files come back — nothing else would, so the car would
  // otherwise spend the whole drive claiming the driver is signed out. Held
  // from the first render rather than set in the effect, so the wrong root is
  // never installed for the frame in between.
  const [recheckingSession, setRecheckingSession] = useState(
    () => !isCarPlayProtectedDataAvailable(),
  );

  useEffect(() => {
    if (!protectedData || !recheckingSession) return;
    // Concurrent calls share one request, so a re-run can't stack them up.
    void refresh().finally(() => setRecheckingSession(false));
  }, [protectedData, recheckingSession, refresh]);

  if (!connected) return null;
  return <ConnectedCarPlayBridge protectedDataReady={protectedData && !recheckingSession} />;
}

function ConnectedCarPlayBridge({ protectedDataReady }: { protectedDataReady: boolean }) {
  const queryClient = useQueryClient();
  const { status, me } = useAuth();
  const controls = usePlayerControls();
  const currentTrack = useCurrentTrack();
  const { queue, index, progress: queueProgress } = usePlayerQueue();
  const { shuffle, repeat } = usePlayerPlayback();
  const favorited = useFavorite(currentTrack?.id ?? "");
  const { toggle: toggleFavorite } = useFavoriteActions();
  // Rows for tracks that can't play right now are dimmed rather than left to
  // fail silently in the car, so the offline edge has to rebuild them.
  const offline = useIsOffline();

  const userId = me?.id;
  const signedIn = status === "authed" && !!userId && !me.must_reset_password;
  const currentTrackId = currentTrack?.id ?? null;

  const limits = useMemo(() => carPlayListLimits(), []);
  /** Track lists reachable from a row tap: the tabs, plus what's been pushed. */
  const tabListsRef = useRef(new Map<string, TrackedList>());
  const pushedRef = useRef(new Map<string, TrackedList>());
  const queuePushed = useRef(false);
  /** Counts pushed lists refreshed in place, to rebuild them. */
  const [pushedRefreshes, setPushedRefreshes] = useState(0);
  /** The installed tabs, and the copies iOS 16 pushes in place of selecting
   *  one (pushed id → tab id), which follow their tab's updates. */
  const tabsRef = useRef<CarPlayListTemplate[]>([]);
  const tabCopiesRef = useRef(new Map<string, string>());

  const recent = useQuery({
    queryKey: qk.recent(userId),
    queryFn: ({ signal }) => api.listRecent(RECENT_LIMIT, { signal }),
    enabled: signedIn,
  });
  const favorites = useQuery({
    ...favoritesQueryOptions(userId),
    enabled: signedIn,
  });
  const playlists = useQuery({
    queryKey: qk.playlists(userId),
    queryFn: ({ signal }) => api.listPlaylists({ signal }),
    enabled: signedIn,
  });
  const albums = useQuery({
    queryKey: qk.carPlayAlbums(userId),
    queryFn: async ({ signal }) =>
      (await api.listAlbumsPage({ limit: ALBUM_PAGE_LIMIT, signal })).items,
    enabled: signedIn,
  });

  /** Downloaded covers first: a car is exactly where the network isn't. */
  const coverFor = useCallback(
    (track: TrackListItem) =>
      downloadStore.coverUriFor(track.id) ??
      downloadStore.albumCoverUriFor(track.album_id) ??
      (offline ? undefined : trackArtwork(track)),
    [offline],
  );

  /** Rebuilt when connectivity flips, which is what makes every list holding
   *  it re-dim the rows that can't play right now. */
  const isPlayable = useCallback(
    (trackId: string) => isTrackPlayableOffline(trackId),
    // `offline` is the input the predicate reads through the store rather than
    // a value it closes over, so the linter can't see the dependency.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [offline],
  );

  /** Every screen carries the jump back to now playing. */
  const navButton = useMemo(
    () => nowPlayingNavButton(currentTrack),
    [currentTrack],
  );

  // Read at render: the string only changes twice a day, so it compares equal
  // and doesn't churn the templates that hold it.
  const greeting = greetingFor(new Date());

  // Destructured rather than passed as query objects: React Query hands back a
  // fresh result object every render, which would rebuild — and re-push — all
  // five tabs on every unrelated state change.
  const recentTracks = recent.data;
  const favoriteTracks = useOfflineFavorites(userId, favorites.data, signedIn);
  const playlistRows = playlists.data;
  const albumRows = albums.data;
  const recentLoading = isLoading(recent);
  const favoritesLoading = isLoading(favorites);
  const playlistsLoading = isLoading(playlists);
  const albumsLoading = isLoading(albums);

  const tabs = useMemo(
    () =>
      buildLibraryTabs({
        limits,
        coverFor,
        offline,
        greeting,
        currentTrack,
        currentTrackId,
        isPlayable,
        recent: { tracks: recentTracks, loading: recentLoading },
        favorites: { tracks: favoriteTracks, loading: favoritesLoading },
        playlists: { playlists: playlistRows, loading: playlistsLoading },
        albums: { albums: albumRows, loading: albumsLoading },
      }),
    [
      albumRows,
      albumsLoading,
      coverFor,
      currentTrack,
      currentTrackId,
      favoriteTracks,
      favoritesLoading,
      greeting,
      isPlayable,
      limits,
      offline,
      playlistRows,
      playlistsLoading,
      recentTracks,
      recentLoading,
    ],
  );

  useEffect(() => {
    tabsRef.current = tabs;
  }, [tabs]);

  // The tab lists are also playable lists: tapping a row has to find the tracks
  // behind it, and Play/Shuffle have to find the whole list.
  useEffect(() => {
    tabListsRef.current.set(CARPLAY_TAB.recent, {
      title: "Recent",
      tracks: recentTracks ?? [],
    });
    tabListsRef.current.set(CARPLAY_TAB.favorites, {
      title: "Favorites",
      tracks: favoriteTracks ?? [],
    });
    // Home's only track shelf is the favorites one, so a cover tapped there
    // plays from favorites.
    tabListsRef.current.set(CARPLAY_TAB.home, {
      title: "Favorites",
      tracks: favoriteTracks ?? [],
    });
  }, [favoriteTracks, recentTracks]);

  /** No readable session yet — not the same as no session, and the car must
   *  not say otherwise while the answer is still out of reach. */
  const sessionLocked = !signedIn && !protectedDataReady;

  // `installKey` changes only when the whole hierarchy must be rebuilt: a fresh
  // connection, a different account whose lists must not leak across, or the
  // moment an unreadable session becomes readable.
  const installKey = `${userId ?? ""}:${signedIn}:${sessionLocked}`;
  const installedKeyRef = useRef<string | null>(null);

  // A refresh can settle after the car disconnects. Retire the pushed
  // lists so its completion can't update a bridge that has unmounted.
  useEffect(() => {
    const pushed = pushedRef.current;
    return () => {
      installedKeyRef.current = null;
      queuePushed.current = false;
      for (const list of pushed.values()) list.stop?.();
      pushed.clear();
    };
  }, [installKey]);

  useEffect(() => {
    if (installedKeyRef.current !== installKey) {
      installedKeyRef.current = installKey;
      tabCopiesRef.current.clear();
      void installRoot(signedIn, sessionLocked, tabs);
      return;
    }

    if (!signedIn) return;
    for (const tab of tabs) void updateCarPlayList(tab);
    for (const [id, tabId] of tabCopiesRef.current) {
      const tab = tabs.find((candidate) => candidate.id === tabId);
      if (tab) void updateCarPlayList(tabCopy(tab, id));
    }
  }, [installKey, sessionLocked, signedIn, tabs]);

  // Move the playing indicator on lists the user already pushed, re-dim rows
  // when connectivity changes, and show what a refresh brought, without
  // disturbing the navigation stack.
  useEffect(() => {
    for (const [id, list] of pushedRef.current) {
      void updateCarPlayList(
        buildTrackListTemplate({
          id,
          title: list.title,
          limits,
          coverFor,
          tracks: list.tracks,
          currentTrackId,
          isPlayable,
          navButton,
        }),
      );
    }
  }, [coverFor, currentTrackId, isPlayable, limits, navButton, pushedRefreshes]);

  const upNextTemplate = useCallback(
    () => buildQueueTemplate({ limits, coverFor, queue, index, upcoming: queueProgress.upcoming }),
    [coverFor, index, limits, queue, queueProgress.upcoming],
  );
  useEffect(() => {
    if (queuePushed.current) void updateCarPlayList(upNextTemplate());
  }, [upNextTemplate]);

  // What the now-playing screen shows about itself: shuffle and repeat light
  // up when they're on, the heart matches the phone, and the two system
  // buttons only offer what there is to reach.
  useEffect(() => {
    void configureCarPlayNowPlaying({
      buttons: [
        { id: "shuffle", symbol: "shuffle", selected: shuffle },
        {
          id: "repeat",
          symbol: repeat === "one" ? "repeat.1" : "repeat",
          selected: repeat !== "off",
        },
        {
          id: "favorite",
          symbol: favorited ? "heart.fill" : "heart",
          selected: favorited,
          enabled: !!currentTrack,
        },
      ],
      upNextTitle: "Up Next",
      upNextEnabled: queueProgress.upcoming > 0,
      albumArtistEnabled: !!currentTrack && carPlayAlbumId(currentTrack) !== null,
    });
  }, [currentTrack, favorited, queueProgress.upcoming, repeat, shuffle]);

  const trackList = useCallback(
    (id: string, title: string, tracks: TrackListItem[] | undefined) => {
      // Reopening moves the list to the end of the map. A refused open
      // must also retire any tracks previously playable under this id.
      pushedRef.current.get(id)?.stop?.();
      pushedRef.current.delete(id);
      if (tracks) {
        pushedRef.current.set(id, { title, tracks });
        for (const oldest of pushedRef.current.keys()) {
          if (pushedRef.current.size <= TRACKED_LIST_LIMIT) break;
          pushedRef.current.get(oldest)?.stop?.();
          pushedRef.current.delete(oldest);
        }
      }
      return buildTrackListTemplate({
        id,
        title,
        limits,
        coverFor,
        tracks,
        currentTrackId,
        isPlayable,
        navButton,
      });
    },
    [coverFor, currentTrackId, isPlayable, limits, navButton],
  );

  /** A cached list opens at once, since a slow server can outlast the row's
   *  spinner; what the server answers then replaces it in place. */
  const openList = useCallback(
    async <T, K extends QueryKey>(
      id: string,
      options: FetchQueryOptions<T, Error, T, K>,
      read: (data: T | undefined) => TrackedList,
      previewFor?: PreviewFor<T>,
    ): Promise<CarPlayListTemplate | null> => {
      const installed = installedKeyRef.current;
      const { cached, first, final, preview } = load(queryClient, options, previewFor);
      let shown: T | undefined = cached ?? await first;
      if (installedKeyRef.current !== installed) return null;
      const { title, tracks } = read(shown);
      const template = trackList(id, title, tracks);
      if (shown !== undefined) {
        let opened = pushedRef.current.get(id);
        const update = (latest: T | undefined) => {
          // Not if the list was opened again, or its account has gone.
          if (latest === shown || pushedRef.current.get(id) !== opened) return;
          shown = latest;
          opened = { ...read(latest), stop: opened?.stop };
          pushedRef.current.set(id, opened);
          setPushedRefreshes((count) => count + 1);
        };
        const refresh = async () => {
          if (cached !== undefined) update(await first);
          // Once displayed, follow the preview through a stalled request,
          // retries and a closing phone screen, until the query replaces it.
          if (opened && pushedRef.current.get(id) === opened && shown && preview?.current() === shown) {
            const stop = preview.subscribe((next) => {
              if (!preview.current()) {
                stop();
                if (opened) opened.stop = undefined;
              }
              update(next);
            });
            opened.stop = stop;
          }
          // A manual cache write can retire the preview before the read
          // finishes. Still apply its final rows or refusal to this open.
          if (final !== first) update(await final);
        };
        void refresh();
      }
      return template;
    },
    [queryClient, trackList],
  );

  const templateFor = useCallback(
    async (
      destination: CarPlayDestination,
    ): Promise<CarPlayListTemplate | null> => {
      const id = pushedTemplateId(destination);
      switch (destination.kind) {
        case "playlist":
          return openList(
            id,
            playlistTracksOptions(userId, destination.id),
            (data) => ({
              title: playlistName(queryClient, userId, destination.id),
              tracks: data?.tracks.map(toQueueItem),
            }),
            playlistPreview,
          );
        case "album":
          return openList(
            id,
            {
              queryKey: qk.albumTracks(userId, destination.id),
              queryFn: ({ signal }) => api.listAlbumTracks(destination.id, { signal }),
            },
            (tracks) => ({
              title: albumTitle(queryClient, userId, destination.id, tracks),
              tracks,
            }),
          );
        default:
          return null;
      }
    },
    [openList, queryClient, userId],
  );

  const listFor = useCallback(
    (templateId: string) =>
      pushedRef.current.get(templateId) ??
      tabListsRef.current.get(tabCopiesRef.current.get(templateId) ?? templateId),
    [],
  );

  const handleSelect = useEffectEvent(
    async ({ selectionId, templateId, itemId, queueTrackId }: CarPlaySelectEvent) => {
      // The row spins until the selection is finished, so every path — including
      // an unrecognised row or a failed fetch — has to reach the `finally`.
      try {
        const destination = decodeDestination(itemId);
        if (!destination) return;

        switch (destination.kind) {
          case "now-playing":
            await pushCarPlayNowPlaying();
            return;

          // A shelf's chevron, and the shelf row itself: the full list is
          // already a tab, so move there instead of pushing a second copy.
          // Before iOS 17 an app can't select a tab, so the list is pushed
          // after all rather than the row spinning and doing nothing.
          case "recent":
          case "favorites":
          case "playlists":
          case "albums": {
            const tabId = CARPLAY_TAB[destination.kind];
            if (canSelectCarPlayTab()) {
              await selectCarPlayTab(tabId);
              return;
            }
            // The copy is updated with its tab (a list still loading fills
            // in), and its rows play from the tab's list.
            const tab = tabsRef.current.find((candidate) => candidate.id === tabId);
            if (!tab) return;
            const id = pushedTemplateId(destination);
            tabCopiesRef.current.set(id, tabId);
            await pushCarPlayList(tabCopy(tab, id));
            return;
          }

          // A position in the live queue: move there rather than restarting the
          // queue, and stay on the list so the driver sees it advance.
          case "queued": {
            const position = Number(destination.id);
            // A tap on an old row may cross the in-place update. Older
            // binaries only return the position, so keep accepting it.
            if (!Number.isInteger(position) || position <= index || !queue[position]) return;
            if (queueTrackId !== undefined && queue[position].id !== queueTrackId) return;
            controls.jumpTo(position);
            return;
          }

          case "track": {
            const list = listFor(templateId);
            const track = list?.tracks?.find(
              (candidate) => candidate.id === destination.id,
            );
            if (!track || !list) return;
            if (controls.play(track, list.tracks) === false) return;
            await pushCarPlayNowPlaying();
            return;
          }

          // Both list buttons start from what can play now. Offline that's
          // the downloaded tracks, so a list whose first track isn't stored
          // still plays in the car rather than raising an alert on the phone.
          // Play respects whatever shuffle mode is set, matching the phone.
          case "play-list": {
            const startable = startableListTracks(listFor(templateId)?.tracks);
            if (!startListPlayback(controls.play, startable, shuffle)) return;
            await pushCarPlayNowPlaying();
            return;
          }

          // Shuffle starts from a random track with shuffle mode on; a refused
          // start leaves the mode and the queue playing now alone.
          case "shuffle-list": {
            const startable = startableListTracks(listFor(templateId)?.tracks);
            if (!startShuffledListPlayback(controls.play, startable)) return;
            await pushCarPlayNowPlaying();
            return;
          }

          default: {
            const template = await templateFor(destination);
            if (template) await pushCarPlayList(template);
          }
        }
      } finally {
        void finishCarPlaySelection(selectionId);
      }
    },
  );

  useEffect(() => {
    const subscription = addCarPlaySelectListener((event) => {
      void handleSelect(event);
    });
    return () => {
      subscription.remove();
    };
  }, []);

  // Effect events read the latest track and queue when a button fires, so the
  // native listeners are installed once instead of on every track change.
  const onNowPlayingButton = useEffectEvent((buttonId: string) => {
    if (buttonId === "shuffle") controls.toggleShuffle();
    if (buttonId === "repeat") controls.cycleRepeat();
    if (buttonId === "favorite" && currentTrack) {
      void toggleFavorite(currentTrack);
    }
  });
  const onUpNext = useEffectEvent(() => {
    queuePushed.current = true;
    void pushCarPlayList(upNextTemplate());
  });
  const onAlbumArtist = useEffectEvent(() => {
    const albumId = currentTrack ? carPlayAlbumId(currentTrack) : null;
    if (!albumId) return;
    void templateFor({ kind: "album", id: albumId }).then((template) => {
      if (template) void pushCarPlayList(template);
    });
  });

  useEffect(() => {
    const subscriptions = [
      addCarPlayNowPlayingButtonListener(({ buttonId }) =>
        onNowPlayingButton(buttonId),
      ),
      addCarPlayUpNextListener(() => onUpNext()),
      addCarPlayAlbumArtistListener(() => onAlbumArtist()),
    ];

    return () => {
      for (const subscription of subscriptions) subscription.remove();
    };
  }, []);

  return null;
}

/**
 * Installs whichever root the running binary can show, and whichever the
 * current state warrants. Tabs need native code newer than some installed
 * builds; an older one still gets the Playing screen, rather than sitting on
 * the launch placeholder forever.
 */
function installRoot(
  signedIn: boolean,
  sessionLocked: boolean,
  tabs: CarPlayListTemplate[],
) {
  if (sessionLocked) return setCarPlayRootList(buildLockedTemplate());
  if (!signedIn) return setCarPlayRootList(buildSignedOutTemplate());
  if (!isCarPlayTabsSupported()) return setCarPlayRootList(tabs[0]);
  return setCarPlayRootTabs(tabs);
}

/** A tab is loading only while it has nothing to show; a background refresh
 *  must not replace a list the driver is reading with a spinner. */
function isLoading(query: { isFetching: boolean; data: unknown }): boolean {
  return query.isFetching && query.data === undefined;
}

/**
 * Read a list for the car: cache first when offline, otherwise fetch and fall
 * back to whatever is cached when the server can't be reached. A refusal (a
 * deleted playlist's 404: see `isRefusal`) drops the cached copy instead.
 * If a recheck stalls, open the first complete answer and refresh in place.
 */
function load<T, K extends QueryKey>(
  queryClient: QueryClient,
  options: FetchQueryOptions<T, Error, T, K>,
  previewFor?: PreviewFor<T>,
) {
  const { queryKey } = options;
  const cached = queryClient.getQueryData<T>(queryKey);
  // React Query pauses fetches while offline, which would hang rather than
  // fail; the persisted cache is what the car runs on in that case.
  if (offlineStore.isOffline()) {
    const preview = previewFor?.(queryClient, queryKey);
    const available = preview?.current() ?? cached;
    const first = Promise.resolve(available);
    return { cached: available, first, final: first, preview };
  }

  const sessionEnded = watchSession();
  const loading = queryClient.fetchQuery({
    ...options,
    staleTime: QUERY_STALE_TIME.default,
    retry: false,
  });
  // Look up the query after joining it. The phone may be between attempts
  // or have just stopped observing a read the car still needs.
  const preview = previewFor?.(queryClient, queryKey);
  const final = loading.then(
    (data) => sessionEnded() ? undefined : preview?.current() ?? data,
    (error: unknown) => {
      if (sessionEnded()) return undefined;
      const latest = queryClient.getQueryData<T>(queryKey);
      if (!isRefusal(error)) return preview?.current() ?? latest;
      if (latest === cached) queryClient.removeQueries({ queryKey, exact: true });
      return undefined;
    },
  );
  if (!preview) return { cached, first: final, final, preview };

  const first = new Promise<T | undefined>((resolve) => {
    let stop: (() => void) | undefined;
    const finish = (data: T | undefined) => {
      clearTimeout(timer);
      stop?.();
      resolve(data);
    };
    const timer = setTimeout(() => {
      const offer = () => {
        if (sessionEnded()) return;
        const latest = queryClient.getQueryData<T>(queryKey);
        const data = preview.current() ?? (latest !== cached ? latest : undefined);
        if (data !== undefined) finish(data);
      };
      stop = preview.subscribe(offer);
      offer();
    }, PLAYLIST_PREVIEW_MS);
    void final.then(finish);
  });
  const available = cached === undefined ? undefined : preview.current() ?? cached;
  return { cached: available, first, final, preview };
}

/** A tab's list, pushed under its own id: what iOS 16 shows in place of
 *  selecting the tab. */
function tabCopy(tab: CarPlayListTemplate, id: string): CarPlayListTemplate {
  return { ...tab, id, tabTitle: undefined, tabSymbol: undefined };
}

/** Playlist names come from the Playlists tab, which is always cached by the
 *  time one of its rows can be tapped. */
function playlistName(
  queryClient: QueryClient,
  userId: string | undefined,
  id: string,
): string {
  const playlists = queryClient.getQueryData<Playlist[]>(qk.playlists(userId));
  return playlists?.find((playlist) => playlist.id === id)?.name ?? "Playlist";
}

/** The Albums tab holds only the first page, and albums opened from Home's
 *  recents or from Now Playing are often past it; their tracks carry the
 *  title too. */
function albumTitle(
  queryClient: QueryClient,
  userId: string | undefined,
  id: string,
  tracks: TrackListItem[] | undefined,
): string {
  const albums = queryClient.getQueryData<Album[]>(qk.carPlayAlbums(userId));
  const title =
    albums?.find((album) => album.id === id)?.title ??
    tracks?.find((track) => track.album_title)?.album_title;
  return displayText(title) || "Album";
}

