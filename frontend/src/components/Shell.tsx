import { Suspense, lazy, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { Outlet } from "react-router-dom";
import { api, type Playlist } from "../api";
import { useAuth } from "../context/Auth";
import { usePlaylists } from "../context/Playlists";
import { useKey } from "../lib/keybindings";
import { useLyricsPanel } from "../context/LyricsPanel";
import MiniPlayer from "./MiniPlayer";
import LyricsSidebar from "./LyricsSidebar";
import { isElectron } from "../lib/platform";

import Sidebar from "./shell/Sidebar";
import Topbar from "./shell/Topbar";
import { useMobileNav } from "./shell/useMobileNav";
import { useSidebarToggle } from "./shell/useSidebarToggle";
import { claimResourceCache, clearResourceCache } from "../lib/resourceCache";
import { useApiResource } from "../lib/useApiResource";
import { useLazyOpen } from "../lib/useLazyOpen";
import {
  CommandPalette,
  commandPaletteChunk,
  SettingsDialog,
  settingsDialogChunk,
  UploadDialog,
  uploadDialogChunk,
} from "./lazyDialogs";

const UpdateToast = lazy(() => import("./UpdateToast"));
// Desktop-only, so the web build never downloads it.
const DiscordPresence = lazy(() => import("../lib/discordPresence"));
const EMPTY_PLAYLISTS: Playlist[] = [];

// The last pending-invite count, so the sidebar's Invites row is there from
// the first frame instead of pushing the nav down when the request lands.
const pendingKey = (userId: string) => `lumen.pendingInvites.${userId}`;
function readPendingCount(userId: string | undefined) {
  if (!userId) return 0;
  try {
    return Number(localStorage.getItem(pendingKey(userId))) || 0;
  } catch {
    return 0;
  }
}

export default function Shell() {
  const { me } = useAuth();
  claimResourceCache(me?.id ?? null);
  const { open: lyricsOpen } = useLyricsPanel();
  const { data: playlistRows } = usePlaylists();
  const playlists = playlistRows ?? EMPTY_PLAYLISTS;
  // The invites page edits this same list, so the sidebar and command
  // palette reflect a response even if the subsequent refresh fails.
  const pendingInvites = useApiResource(
    async (signal) => (await api.listPendingInvites({ signal })) ?? [],
    "Failed to load invites.",
    { enabled: !!me && !me.must_reset_password },
  );
  const [cachedPendingCount] = useState(() => readPendingCount(me?.id));
  const pendingCount = pendingInvites.data?.length ?? cachedPendingCount;
  const { reload: reloadInvites } = pendingInvites;
  const lastMe = useRef(me);
  useEffect(() => {
    if (lastMe.current === me) return;
    lastMe.current = me;
    void reloadInvites();
  }, [me, reloadInvites]);
  const [uploadOpen, setUploadOpen] = useState(false);
  const [tweaksOpen, setTweaksOpen] = useState(false);
  const [paletteOpen, setPaletteOpen] = useState(false);
  // Radix returns focus only to a Dialog.Trigger, and the palette opens from
  // several places without one. Note the opener while it still has focus
  // (before the app goes inert) and give focus back on close, unless
  // something else, such as Settings, has taken it.
  useLayoutEffect(() => {
    if (!paletteOpen) return;
    const opener = document.activeElement;
    return () => {
      const lost = !document.activeElement || document.activeElement === document.body;
      if (lost && opener instanceof HTMLElement && opener.isConnected) opener.focus();
    };
  }, [paletteOpen]);
  const { mobileNavOpen, setMobileNavOpen } = useMobileNav();

  const [settingsLoaded, setSettingsLoaded] = useState(false);
  const [uploadLoaded, setUploadLoaded] = useState(false);

  // Pages cache their last results for revisits. Nothing is kept once the
  // signed-in shell goes (sign-out); a switch to another account is handled
  // by the claim above, before its pages render.
  useEffect(() => () => clearResourceCache(), []);

  useEffect(() => {
    if (!me || !pendingInvites.data) return;
    try {
      localStorage.setItem(pendingKey(me.id), String(pendingInvites.data.length));
    } catch {
      // Only costs the head start on the next launch.
    }
  }, [me, pendingInvites.data]);

  const { open: openLazy, cancel, errorDialog } = useLazyOpen();
  // Settings and Upload are small: fetch them once the page is idle so a
  // first open is instant.
  useEffect(() => {
    const preload = () => {
      void settingsDialogChunk.load().catch(() => {});
      void uploadDialogChunk.load().catch(() => {});
    };
    if (typeof window.requestIdleCallback === "function") {
      const id = window.requestIdleCallback(preload, { timeout: 5000 });
      return () => window.cancelIdleCallback(id);
    }
    const timer = window.setTimeout(preload, 3000);
    return () => window.clearTimeout(timer);
  }, []);

  const openSettings = useCallback(() => {
    openLazy(settingsDialogChunk, () => {
      setSettingsLoaded(true);
      setTweaksOpen(true);
    });
  }, [openLazy]);
  const openUpload = useCallback(() => {
    openLazy(uploadDialogChunk, () => {
      setUploadLoaded(true);
      setUploadOpen(true);
    });
  }, [openLazy]);
  const openPalette = useCallback(() => {
    openLazy(commandPaletteChunk, () => setPaletteOpen(true));
  }, [openLazy]);

  const toggleSidebar = useSidebarToggle();

  useKey(
    "mod+k",
    (e) => {
      e.preventDefault();
      // The palette layers below Settings; hand over instead of hiding behind
      // it, including a Settings open still waiting on its chunk.
      cancel(settingsDialogChunk);
      setTweaksOpen(false);
      if (paletteOpen) {
        setPaletteOpen(false);
      } else if (cancel(commandPaletteChunk)) {
        // A second press while the palette chunk loads toggles it back off.
      } else {
        openPalette();
      }
    },
    {
      id: "palette:toggle",
      allowInInput: true,
      // Settings hands over to the palette rather than blocking it.
      whileModal: true,
    },
  );
  useKey(
    "ctrl+b",
    (e) => {
      e.preventDefault();
      toggleSidebar();
    },
    { id: "sidebar:toggle" },
  );

  return (
    <div
      className="app"
      data-lyrics-open={lyricsOpen ? "true" : undefined}
      // The palette is portaled outside the app. Radix only aria-hides the
      // rest; inert also takes it out of the tab order and pointer reach.
      inert={paletteOpen ? "" : undefined}
    >
      {errorDialog}
      {/* Sidebar */}
      <Sidebar
        mobileOpen={mobileNavOpen}
        playlists={playlistRows}
        pendingCount={pendingCount}
        onAddMusic={() => {
          setMobileNavOpen(false);
          openUpload();
        }}
        onOpenTweaks={() => {
          setMobileNavOpen(false);
          openSettings();
        }}
      />
      <button
        type="button"
        className={`mobile-nav-backdrop${mobileNavOpen ? " visible" : ""}`}
        aria-label="Close navigation"
        aria-hidden={!mobileNavOpen}
        tabIndex={mobileNavOpen ? 0 : -1}
        onClick={() => setMobileNavOpen(false)}
      />

      {/* Main */}
      <main className="main">
        <Topbar
          playlists={playlists}
          mobileNavOpen={mobileNavOpen}
          tweaksOpen={tweaksOpen}
          onToggleMobileNav={() => setMobileNavOpen((open) => !open)}
          onToggleSidebar={toggleSidebar}
          onOpenPalette={openPalette}
          onOpenUpload={openUpload}
          onToggleTweaks={() => {
            if (tweaksOpen) setTweaksOpen(false);
            else openSettings();
          }}
        />

        <div className="content">
          <Outlet context={pendingInvites} />
        </div>

        {/* Update prompts only exist in the desktop app. */}
        {isElectron() && <Suspense fallback={null}><UpdateToast /></Suspense>}
      </main>

      <LyricsSidebar />

      {/* Player */}
      <MiniPlayer />

      {isElectron() && <Suspense fallback={null}><DiscordPresence /></Suspense>}
      <Suspense fallback={null}>
        {settingsLoaded && <SettingsDialog
          open={tweaksOpen}
          onClose={() => setTweaksOpen(false)}
        />}

        {uploadLoaded && <UploadDialog
          open={uploadOpen}
          isAdmin={me?.role === "admin"}
          onClose={() => setUploadOpen(false)}
        />}
      </Suspense>

      {paletteOpen && (
        <Suspense fallback={null}>
          <CommandPalette
            open
            onOpenChange={setPaletteOpen}
            playlists={playlists}
            pendingInvites={pendingCount}
            onOpenTweaks={openSettings}
            onOpenUpload={openUpload}
          />
        </Suspense>
      )}
    </div>
  );
}
