import CookieManager from "@preeternal/react-native-cookie-manager";
import { useEffect, useLayoutEffect, useState, useSyncExternalStore, type ReactNode } from "react";
import { ActivityIndicator, AppState, View } from "react-native";
import Constants from "expo-constants";
import {
  ErrorBoundary as RouterErrorBoundary,
  Stack,
  useNavigationContainerRef,
  useRouter,
  useSegments,
  type ErrorBoundaryProps,
} from "expo-router";
import { StatusBar } from "expo-status-bar";
import { GestureHandlerRootView } from "react-native-gesture-handler";
import {
  focusManager,
  QueryClient,
  QueryClientProvider,
  IsRestoringProvider,
  onlineManager,
  useIsRestoring,
} from "@tanstack/react-query";
import { clearAlbumCovers } from "../lib/album-cover-revisions";
import {
  ThemeProvider as NavThemeProvider,
  DarkTheme as NavDarkTheme,
  DefaultTheme as NavDefaultTheme,
} from "expo-router/react-navigation";
import {
  AuthProvider,
  libraryChanged,
  setBaseUrl,
  setFormFetch,
  setOfflineCheck,
  useAuth,
} from "@music-library/core";
import { PlayerProvider } from "../context/player";
import { flushPendingFavoriteRemovals } from "../context/favorites";
import { ThemeProvider, useTheme } from "../theme/theme";
import { invalidateLibrary } from "../lib/query-keys";
import { DownloadsProvider } from "../lib/downloads";
import { formFetch } from "../lib/form-fetch";
import { RemoteControlIndicator } from "../components/remote-control-indicator";
import { AddConfirmationOverlay } from "../components/add-confirmation/add-confirmation-overlay";
import { CarPlayBridge } from "../components/carplay-bridge";
import { SiriMediaBridge } from "../components/siri-media-bridge";
import { expireMediaFiles } from "../lib/media-files";
import { createQueryPersistence } from "../lib/query-persister";
import { QUERY_STALE_TIME, retryQuery } from "../lib/query-policy";
import { offlineStore } from "../lib/offline-mode";
import { asyncStorageAdapter } from "../adapters/async-storage-adapter";
import { freeClosedScreens } from "../lib/animation-memory";
import {
  recordCrashBreadcrumb,
  reportError,
  setCrashRoute,
} from "../lib/crash-reporting";

// Expo Router catches route render errors before the global error handler.
export function ErrorBoundary(props: ErrorBoundaryProps) {
  useEffect(() => reportError(props.error), [props.error]);
  return <RouterErrorBoundary {...props} />;
}

// Resolve the backend base URL. Prefer a build-time env var (EXPO_PUBLIC_...)
// for flexibility across dev / staging / prod; fall back to app.json `extra`.
const apiBaseUrl =
  process.env.EXPO_PUBLIC_API_BASE_URL ??
  (Constants.expoConfig?.extra as { apiBaseUrl?: string } | undefined)
    ?.apiBaseUrl ??
  "";

// Point the shared API client at our backend before any React code fires
// `api.me()`. Module side-effect is safe: imports resolve synchronously.
setBaseUrl(apiBaseUrl);

// Uploads skip Expo's global fetch, which can't send file parts (see formFetch).
if (process.env.EXPO_OS !== "web") setFormFetch(formFetch);

// How long a persisted page cache stays usable offline. Kept generous so the
// app still renders after days without a launch; `gcTime` matches so restored
// queries aren't evicted from memory before `maxAge`. `CACHE_BUSTER` drops the
// whole on-disk cache when the app version changes (schema/shape drift).
const CACHE_MAX_AGE = 7 * 24 * 60 * 60 * 1000;
// v3 replaces numeric browse page parameters with per-source search cursors.
const CACHE_BUSTER = `v3:${Constants.expoConfig?.version ?? "0"}`;

// React Query: one client for the app. Mutations and the library event bus
// invalidate affected keys immediately; the freshness window only prevents
// repeated mount/focus requests for data fetched in the last couple of minutes.
// Offline, `onlineManager` pauses requests and the selective persisted cache is
// what renders. `gcTime` matches the disk cache's maximum age.
const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: QUERY_STALE_TIME.default,
      gcTime: CACHE_MAX_AGE,
      retry: retryQuery,
      refetchOnReconnect: true,
    },
  },
});

const persistence = createQueryPersistence(queryClient, CACHE_BUSTER, CACHE_MAX_AGE);

// Wire React Query to the offline store so queries pause cleanly while
// offline instead of spamming retries. Forced offline must also pause React
// Query, so onlineManager follows the offline store, not NetInfo directly.
offlineStore.start();
setOfflineCheck(offlineStore.isForced);
onlineManager.setEventListener((setOnline) => {
  setOnline(!offlineStore.queriesPaused());
  return offlineStore.subscribe(() => setOnline(!offlineStore.queriesPaused()));
});

/**
 * Root layout. Composes every provider the tree needs and renders a small
 * auth gate that redirects between (auth) and (tabs) based on session.
 *
 * Note on cookies: requests use the platform's native cookie jar
 * (NSHTTPCookieStorage on iOS), which `fetch()` reads automatically.
 * `@preeternal/react-native-cookie-manager` is only for the cases fetch can't
 * cover: clearing the jar on sign-out (`clearSessionCookies` below) and
 * reading the session cookie for native background downloads.
 */
export default function RootLayout() {
  const phase = useSyncExternalStore(
    persistence.subscribeAccount, persistence.getRestorePhase, persistence.getRestorePhase,
  );
  const navigation = useNavigationContainerRef();
  useEffect(() => freeClosedScreens(navigation), [navigation]);
  useEffect(() => {
    const cleanup = setTimeout(() => void expireMediaFiles().catch(() => {}), 5000);
    void persistence.start();
    focusManager.setFocused(AppState.currentState === "active");
    const subscription = AppState.addEventListener("change", (status) => {
      if (status === "background") void persistence.flush();
      recordCrashBreadcrumb("app-state", { status });
      focusManager.setFocused(status === "active");
    });
    return () => {
      clearTimeout(cleanup);
      persistence.stop();
      subscription.remove();
    };
  }, []);

  return (
    <GestureHandlerRootView style={{ flex: 1 }}>
      <QueryClientProvider client={queryClient}>
        <IsRestoringProvider value={phase !== "ready"}>
          <ThemeProvider>
            <ThemedNavigation>
              <AuthProvider
                isOffline={offlineStore.isOfflineAfterHydration}
                sessionCache={asyncStorageAdapter}
                onCachedSession={holdPlaybackSync}
                clearSession={clearSessionCookies}
                // Favorites swiped away still wait on Undo: send them while the
                // session lasts, before the account switch clears the cache.
                beforeLogout={flushPendingFavoriteRemovals}
              >
                <AccountScopedProviders homeReady={phase === "playlists"}>
                  <AuthGate />
                  <ThemedStatusBar />
                  {/* Above every screen and sheet; plays after the playlist
                      picker closes. */}
                  <AddConfirmationOverlay />
                </AccountScopedProviders>
              </AuthProvider>
            </ThemedNavigation>
          </ThemeProvider>
        </IsRestoringProvider>
      </QueryClientProvider>
    </GestureHandlerRootView>
  );
}

/** The cached user is about to show; the account's commit releases it. */
function holdPlaybackSync() {
  offlineStore.setSessionConfirmed(false);
}

/** Keep React Navigation's UIKit-owned headers on the app's resolved theme,
 * including a persisted override that differs from the device setting. */
function ThemedNavigation({ children }: { children: ReactNode }) {
  const theme = useTheme();
  const navTheme = theme.scheme === "dark" ? NavDarkTheme : NavDefaultTheme;
  return <NavThemeProvider value={navTheme}>{children}</NavThemeProvider>;
}

function AccountScopedProviders({ children, homeReady }: { children: ReactNode; homeReady: boolean }) {
  const { status, me, confirmed, refresh } = useAuth();
  const restoring = useIsRestoring();
  const accountKey = status === "authed" ? me?.id ?? "authed" : status;
  // Auth and disk restore run concurrently. Select the owner before mounting
  // observers. Clearing a query after mounting it can leave an observer
  // displaying the previous account's browse data while offline.
  const accountId = me?.id ?? null;
  const owner = useSyncExternalStore(persistence.subscribeAccount, persistence.getAccount, persistence.getAccount);
  useLayoutEffect(() => {
    if (status === "loading") return;
    if (persistence.selectAccount(accountId)) clearAlbumCovers();
  }, [accountId, status]);

  // Revalidate the session on the offline → online edge: a cookie that
  // expired while offline turns into a 401 here, which sends AuthGate to
  // login and the account-switch purge above clears the caches.
  // The promise returned by refresh can settle before React commits the
  // new account. Release paused work from the commit, after old subscribers
  // have been removed, even if the server returned a different user or 401.
  const [checked, setChecked] = useState<{ release: () => void }>();
  useEffect(() => offlineStore.onReconnect(async () => {
    await refresh();
    await new Promise<void>((release) => setChecked({ release }));
  }), [refresh]);
  useEffect(() => { checked?.release(); }, [checked]);
  // Likewise once the server has answered for the user shown at launch. It can
  // answer before they're ever committed as unconfirmed, hence the other deps.
  useEffect(() => {
    if (confirmed) offlineStore.setSessionConfirmed(true);
  }, [confirmed, me, status]);
  useEffect(() => {
    let previous = offlineStore.isOffline();
    return offlineStore.subscribe(() => {
      const offline = offlineStore.isOffline();
      if (previous !== offline) recordCrashBreadcrumb("connectivity", { offline });
      previous = offline;
    });
  }, []);

  // The library event bus is the single signal that library content changed
  // (upload, delete, metadata edit, admin rescan). One subscriber here turns
  // every emit into a cache invalidation so the browse lists, detail screens,
  // favorites, recent and playlists all refresh. Without it the emits were
  // no-ops, which left deleted tracks and post-rescan changes stale on screen.
  // `queryClient` is a module-scoped singleton, so an empty dep array is right.
  useEffect(() => libraryChanged.on((change) => invalidateLibrary(queryClient, change)), []);

  // An offline launch or a fast /me can also beat the disk. In particular,
  // mount Home's legacy favorites fallback only after its full list is back.
  if (status === "loading" || owner !== accountId ||
      (restoring && status === "authed" && !homeReady)) return <LoadingSplash />;

  return (
    <DownloadsProvider key={`downloads:${accountKey}`} accountId={status === "authed" ? me?.id ?? null : null}>
      <PlayerProvider key={`player:${accountKey}`}>
        {children}
        <RemoteControlIndicator />
        {/* Native keeps the connection and pending requests. Both bridges
            can read playlist tracks directly, outside query observers. */}
        {!restoring && <CarPlayBridge />}
        {!restoring && <SiriMediaBridge />}
      </PlayerProvider>
    </DownloadsProvider>
  );
}

/**
 * Redirects between the (auth) and (tabs) route groups based on session. Root
 * stack renders (auth), (tabs), and now-playing (as a modal); this gate just
 * observes session status and replaces the route when it changes.
 */
function AuthGate() {
  const { status, me } = useAuth();
  const segments = useSegments();
  const restoring = useIsRestoring();
  // Only the initial Home route can open early. Keep the navigator mounted
  // if the listener switches tabs while the remaining files arrive.
  const [homeLaunch] = useState(() => segments.every((part) => part === "(tabs)" || part === "(library)"));
  const waiting = restoring && !homeLaunch;
  const router = useRouter();
  // Segments preserve [id] placeholders instead of recording user data.
  const route = segments.join("/");
  useEffect(() => setCrashRoute(route), [route]);

  useEffect(() => {
    if (status === "loading" || waiting) return;
    const routeSegments = Array.from(segments);
    const inAuthGroup = segments[0] === "(auth)";
    const atResetPassword =
      inAuthGroup && routeSegments[1] === "reset-password";

    if (status === "guest" && !inAuthGroup) {
      router.replace("/(auth)/welcome");
      return;
    }
    if (status === "authed") {
      if (me?.must_reset_password && !atResetPassword) {
        router.replace("/(auth)/reset-password");
        return;
      }
      if (!me?.must_reset_password && inAuthGroup) {
        router.replace("/(tabs)/(library)");
        return;
      }
    }
  }, [status, me, segments, router, waiting]);

  if (status === "loading" || waiting) {
    return <LoadingSplash />;
  }

  return (
    <Stack
      screenOptions={{ headerShown: false }}
      screenLayout={({ route, children }) =>
        restoring && (route.name === "playlist-picker" || route.name === "share-track")
          ? <LoadingSplash />
          : children}
    >
      <Stack.Screen name="(auth)" />
      <Stack.Screen name="(tabs)" />
      <Stack.Screen
        name="playlist-picker"
        options={{
          // Half height, draggable to full; the screen draws its own top.
          presentation: "formSheet",
          sheetAllowedDetents: [0.5, 1],
          sheetGrabberVisible: true,
          headerShown: false,
          // Clear, so iOS 26 can draw the half sheet in Liquid Glass.
          contentStyle: { backgroundColor: "transparent" },
        }}
      />
      <Stack.Screen
        name="share-track"
        options={{
          presentation: "fullScreenModal",
          gestureEnabled: false,
          headerShown: true,
          headerLargeTitle: false,
        }}
      />
      <Stack.Screen
        name="now-playing"
        options={{
          // Modal (sheet) presentation keeps the tabs screen (and the
          // floating dock) mounted behind it, and the iOS sheet gives
          // native drag-down-to-dismiss for free.
          presentation: "modal",
          gestureEnabled: true,
        }}
      />
    </Stack>
  );
}

function LoadingSplash() {
  const theme = useTheme();
  return (
    <View
      style={{
        flex: 1,
        justifyContent: "center",
        alignItems: "center",
        backgroundColor: theme.color.bg,
      }}
    >
      <ActivityIndicator color={theme.color.fgMuted} />
    </View>
  );
}

function ThemedStatusBar() {
  const theme = useTheme();
  return <StatusBar style={theme.scheme === "dark" ? "light" : "dark"} />;
}

async function clearSessionCookies() {
  await CookieManager.clearAll();
}
