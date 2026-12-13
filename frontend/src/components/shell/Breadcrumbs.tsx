import { useMemo } from "react";
import { Link, useLocation, useParams } from "react-router-dom";
import { ChevronRight as ChevronRightIcon } from "lucide-react";
import type { Playlist } from "../../api";
import { hasLibraryDrill, withoutLibraryDrill } from "../../lib/libraryDrill";

type Crumb = { label: string; to?: string; replace?: boolean; current?: boolean };

export default function Breadcrumbs({ playlists }: { playlists: Playlist[] }) {
  const location = useLocation();
  const params = useParams();
  const crumbs = useMemo(
    () => buildCrumbs(location.pathname, location.search, params, playlists),
    [location.pathname, location.search, params, playlists],
  );

  return (
    <nav className="crumbs" aria-label="Breadcrumb">
      {crumbs.map((c, i) => (
        <span key={i} className="crumb">
          {i > 0 && <ChevronRightIcon className="size-3" aria-hidden="true" />}
          {c.current ? (
            <b aria-current="page">{c.label}</b>
          ) : c.to ? (
            <Link to={c.to} replace={c.replace}>
              {c.label}
            </Link>
          ) : (
            <span>{c.label}</span>
          )}
        </span>
      ))}
    </nav>
  );
}

function buildCrumbs(
  pathname: string,
  search: string,
  params: Record<string, string | undefined>,
  playlists: Playlist[],
): Crumb[] {
  if (pathname === "/") return [{ label: "Home", current: true }];
  if (pathname.startsWith("/library")) {
    // On an album or artist page it's the way back to the list (and the
    // search) the page was opened from, like Library's own back step.
    const query = new URLSearchParams(search);
    if (hasLibraryDrill(query)) {
      const rest = withoutLibraryDrill(query).toString();
      return [{ label: "Library", to: rest ? `/library?${rest}` : "/library", replace: true }];
    }
    return [{ label: "Library", current: true }];
  }
  if (pathname === "/discover") {
    const query = new URLSearchParams(search);
    if (query.get("seed") || query.has("mix")) {
      return [
        { label: "Discover", to: "/discover" },
        { label: query.get("seed") ? "Song radio" : "Made for you", current: true },
      ];
    }
    return [{ label: "Discover", current: true }];
  }
  if (pathname.startsWith("/favorites")) {
    return [
      { label: "Library", to: "/library" },
      { label: "Favorites", current: true },
    ];
  }
  if (pathname.startsWith("/recent")) {
    return [
      { label: "Library", to: "/library" },
      { label: "Recent", current: true },
    ];
  }
  if (pathname.startsWith("/replay")) {
    return [
      { label: "Library", to: "/library" },
      { label: "Replay", current: true },
    ];
  }
  if (pathname === "/playlists") {
    return [{ label: "Playlists", current: true }];
  }
  if (pathname === "/playlists/new" || pathname === "/playlists/import") {
    return [
      { label: "Playlists", to: "/playlists" },
      { label: pathname === "/playlists/new" ? "New" : "Import", current: true },
    ];
  }
  if (pathname.startsWith("/playlists/") && params.id) {
    const p = playlists.find((x) => x.id === params.id);
    return [
      { label: "Playlists", to: "/playlists" },
      { label: p?.name ?? "…", current: true },
    ];
  }
  if (pathname.startsWith("/invites")) {
    return [{ label: "Invites", current: true }];
  }
  if (pathname.startsWith("/admin")) {
    return [{ label: "Admin", current: true }];
  }
  if (pathname.startsWith("/reset-password")) {
    return [{ label: "Reset password", current: true }];
  }
  return [{ label: "Home", current: true }];
}
