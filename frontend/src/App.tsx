import { Suspense, lazy, useEffect, useState } from "react";
import { Navigate, Route, Routes, useLocation } from "react-router-dom";
import { useAuth } from "./context/Auth";
import Login from "./pages/Login";
import ForceReset from "./pages/ForceReset";
import Shell from "./components/Shell";
import WindowControls from "./components/WindowControls";
import StartupConnection from "./components/StartupConnection";
import CenteredCard from "./components/CenteredCard";
import { Button } from "./components/Button";
import { useDesktopConfigState } from "./lib/desktopConfig";
import { isElectron } from "./lib/platform";
import { PlaylistsProvider } from "./context/Playlists";

const Register = lazy(() => import("./pages/Register"));
const SharePreview = lazy(() => import("./pages/SharePreview"));
const Welcome = lazy(() => import("./pages/Welcome"));

const loadHome = () => import("./pages/Home");
const Home = lazy(loadHome);
const Library = lazy(() => import("./pages/Library"));
const Discover = lazy(() => import("./pages/Discover"));
const Favorites = lazy(() => import("./pages/Favorites"));
const Recent = lazy(() => import("./pages/Recent"));
const Replay = lazy(() => import("./pages/Replay"));
const Playlists = lazy(() => import("./pages/Playlists"));
const PlaylistImport = lazy(() => import("./pages/PlaylistImport"));
const PlaylistNew = lazy(() => import("./pages/PlaylistNew"));
const PlaylistDetail = lazy(() => import("./pages/PlaylistDetail"));
const PendingInvites = lazy(() => import("./pages/PendingInvites"));
const Admin = lazy(() => import("./pages/Admin"));

const PageFallback = () => (
  <div
    style={{
      display: "grid",
      placeItems: "center",
      height: "100%",
      color: "var(--muted-foreground)",
      fontSize: 12,
    }}
  >
    Loading...
  </div>
);

export default function App() {
  const { status, me, refreshError } = useAuth();
  const { pathname } = useLocation();
  const desktopConfig = useDesktopConfigState();
  const [changingServer, setChangingServer] = useState(false);

  useEffect(() => {
    // Fetch/parse the landing route while /me is in flight. Its data requests
    // still begin only after authentication permits the route to mount.
    if (pathname === "/") void loadHome().catch(() => {});
  }, [pathname]);

  if (isElectron()) {
    // Nothing to sign in to until the app knows its server.
    if (!desktopConfig) return null;
    if (desktopConfig === "failed") {
      return (
        <>
          <WindowControls className="root-window-controls" />
          <CenteredCard title="Could not load desktop settings">
            <Button variant="primary" onClick={() => window.location.reload()}>Reload</Button>
          </CenteredCard>
        </>
      );
    }
    if (!desktopConfig.backendUrl || (changingServer && !me)) {
      return (
        <>
          <WindowControls className="root-window-controls" />
          <Suspense fallback={<PageFallback />}><Welcome
            mode={desktopConfig.backendUrl ? "change" : "first-run"}
            onCancel={() => setChangingServer(false)}
          /></Suspense>
        </>
      );
    }
  }
  const changeServer = isElectron() ? () => setChangingServer(true) : undefined;

  // A public share link needs no session: render it without waiting for /me
  // (a 401 for most visitors) or showing the connection screen.
  if (pathname.startsWith("/shared/")) {
    return (
      <>
        {!me && <WindowControls className="root-window-controls" />}
        <Suspense fallback={<PageFallback />}><Routes>
          <Route path="/shared/track/:id" element={<SharePreview />} />
          <Route path="*" element={<Navigate to="/" replace />} />
        </Routes></Suspense>
      </>
    );
  }

  if (status === "loading" || (!me && refreshError && pathname !== "/register")) {
    return (
      <>
        <WindowControls className="root-window-controls" />
        <StartupConnection key={status} onChangeServer={changeServer} />
      </>
    );
  }

  return (
    <>
      {!me && <WindowControls className="root-window-controls" />}
      <Suspense fallback={<PageFallback />}><Routes>
        <Route path="/login" element={me ? <Navigate to="/" replace /> : <Login onChangeServer={changeServer} />} />
        <Route path="/register" element={<Register />} />

        <Route element={me ? (
          <PlaylistsProvider key={`${me.id}:${me.must_reset_password}`}><Shell /></PlaylistsProvider>
        ) : <Navigate to="/login" replace />}>
          <Route
            path="/"
            element={
              <Suspense fallback={<PageFallback />}>
                {me?.must_reset_password ? <Navigate to="/reset-password" replace /> : <Home />}
              </Suspense>
            }
          />
          <Route path="/reset-password" element={<ForceReset />} />
          <Route path="/library" element={<Suspense fallback={<PageFallback />}><Library /></Suspense>} />
          <Route path="/discover" element={<Suspense fallback={<PageFallback />}><Discover /></Suspense>} />
          <Route path="/favorites" element={<Suspense fallback={<PageFallback />}><Favorites /></Suspense>} />
          <Route path="/recent" element={<Suspense fallback={<PageFallback />}><Recent /></Suspense>} />
          <Route path="/replay" element={<Suspense fallback={<PageFallback />}><Replay /></Suspense>} />
          <Route path="/playlists" element={<Suspense fallback={<PageFallback />}><Playlists /></Suspense>} />
          <Route path="/playlists/import" element={<Suspense fallback={<PageFallback />}><PlaylistImport /></Suspense>} />
          <Route path="/playlists/new" element={<Suspense fallback={<PageFallback />}><PlaylistNew /></Suspense>} />
          <Route path="/playlists/:id" element={<Suspense fallback={<PageFallback />}><PlaylistDetail /></Suspense>} />
          <Route path="/invites" element={<Suspense fallback={<PageFallback />}><PendingInvites /></Suspense>} />
          <Route
            path="/admin"
            element={
              <Suspense fallback={<PageFallback />}>
                {me?.role === "admin" ? <Admin /> : <Navigate to="/" replace />}
              </Suspense>
            }
          />
          <Route
            path="/admin/invites"
            element={<Navigate to="/admin?section=invites" replace />}
          />
          <Route
            path="/admin/users"
            element={<Navigate to="/admin?section=users" replace />}
          />
          <Route
            path="/admin/library"
            element={<Navigate to="/admin" replace />}
          />
        </Route>

        <Route path="*" element={<Navigate to="/" replace />} />
      </Routes></Suspense>
    </>
  );
}
