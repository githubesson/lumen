import { memo, useCallback, useLayoutEffect, useMemo, useRef, useState } from "react";
import { flushSync } from "react-dom";
import { Link, NavLink, useMatch } from "react-router-dom";
import {
  ChevronDown as ChevronDownIcon,
  ChevronUp as ChevronUpIcon,
  Plus as PlusIcon,
  ListMusic as QueueListIcon,
} from "lucide-react";
import { playlistArtUrl, type Playlist } from "../../api";
import { useTheme } from "../../context/Theme";
import { useScrollEdges } from "../../lib/useScrollEdges";
import CoverArt from "../CoverArt";
import NavItem from "./NavItem";

// Covers are drawn at 20px; ask for the smallest size the server makes.
const THUMB_SIZE = 64;

// .sidebar-playlist keeps the same height in the compact rail and drawer.
const ROW_HEIGHT = 32;
const OVERSCAN = 8;
const WHOLE_LIST_MAX = 50;

interface ScrollAnchor {
  playlists: Playlist[];
  first: number;
  end: number;
  scrollTop: number;
}

// The track menu can move several playlists to the front in one refresh.
// Follow the median movement of the visible rows, ignoring deleted ones.
function restorePosition(list: HTMLElement, before: ScrollAnchor, playlists: Playlist[]) {
  const shifts: number[] = [];
  const moved = new Map<string, number>();
  for (let i = before.first; i < before.end; i++) {
    const id = before.playlists[i].id;
    if (playlists[i]?.id === id) shifts.push(0);
    else moved.set(id, i);
  }
  // At most one walk through the new list, only if visible rows changed.
  for (let i = 0; moved.size && i < playlists.length; i++) {
    const id = playlists[i].id;
    const previous = moved.get(id);
    if (previous === undefined) continue;
    shifts.push(i - previous);
    moved.delete(id);
  }
  // Even writing the same scrollTop cancels a smooth arrow scroll.
  if (shifts.every((shift) => shift === 0)) return;
  shifts.sort((a, b) => a - b);
  const target = before.scrollTop + shifts[Math.floor(shifts.length / 2)] * ROW_HEIGHT;
  if (list.scrollTop !== target) list.scrollTop = target;
}

/**
 * The sidebar's playlists, scrolling without a scrollbar: one would take its
 * width from the collapsed rail and push the covers off centre. Like
 * ShelfScroller, the ends fade where there's more, and on hover arrows page
 * through.
 */
export default function SidebarPlaylists({
  playlists,
}: {
  /** Null until loaded: shows nothing rather than "None yet". */
  playlists: Playlist[] | null;
}) {
  const { layout } = useTheme();
  const { ref, edges, measure, page } = useScrollEdges<HTMLDivElement>("y");
  const rows = useRef<HTMLUListElement>(null);
  const count = playlists?.length ?? 0;
  // Keep small collections fully available to browser find.
  const windowed = count > WHOLE_LIST_MAX;
  const [range, setRange] = useState({ start: 0, end: 20 });
  const anchor = useRef<ScrollAnchor>();
  // During an arrow scroll, let the browser finish moving to its target.
  // Expire the guard on older browsers that don't dispatch scrollend.
  const pagingUntil = useRef(0);
  const finishPaging = useCallback(() => { pagingUntil.current = 0; }, []);
  const scrollPage = (direction: 1 | -1) => {
    if (!window.matchMedia("(prefers-reduced-motion: reduce)").matches) {
      pagingUntil.current = performance.now() + 1000;
      ref.current?.addEventListener("scrollend", finishPaging, { once: true });
    }
    page(direction);
  };

  const updateRange = useCallback(() => {
    const list = ref.current;
    if (!list || !rows.current) return;
    // Both the section title and "All playlists" scroll with the rows.
    const scrollTop = list.scrollTop;
    const top = scrollTop - rows.current.offsetTop;
    const first = Math.floor(top / ROW_HEIGHT);
    const visibleEnd = Math.min(count, Math.ceil((top + list.clientHeight) / ROW_HEIGHT));
    // While the heading is in view, leave the list at the top on refresh.
    anchor.current = playlists && first >= 0 ? { playlists, first, end: visibleEnd, scrollTop } : undefined;
    if (!windowed) return;
    const start = Math.max(0, first - OVERSCAN);
    const end = Math.min(count, visibleEnd + OVERSCAN);
    setRange((prev) => (prev.start === start && prev.end === end ? prev : { start, end }));
  }, [count, playlists, ref, windowed]);

  useLayoutEffect(() => {
    const list = ref.current;
    const before = anchor.current;
    anchor.current = undefined;
    if (list && playlists && before && performance.now() >= pagingUntil.current) {
      restorePosition(list, before, playlists);
    }

    // The list is a single child of the scroller. A count change can move
    // either edge (or clamp scrollTop) without replacing that child.
    measure();
    updateRange();
    if (!windowed || !list || typeof ResizeObserver === "undefined") return;
    const resize = new ResizeObserver(updateRange);
    resize.observe(list);
    return () => resize.disconnect();
  }, [measure, playlists, ref, updateRange, windowed]);

  // Keep the current route exposed, and let native Tab enter from either end
  // or move one row from focus even after a jump to a distant scroll position.
  const [focusedId, setFocusedId] = useState<string>();
  const activeId = useMatch("/playlists/:id")?.params.id;
  const focused = usePlaylistIndex(playlists, focusedId);
  const active = usePlaylistIndex(playlists, activeId);
  const wanted = new Set([0, count - 1, active, focused - 1, focused, focused + 1]);
  const { start, end } = windowed ? range : { start: 0, end: count };
  for (let i = start; i < end; i++) wanted.add(i);
  const rendered = [...wanted].filter((i) => i >= 0 && i < count).sort((a, b) => a - b);

  return (
    <div
      className="sidebar-playlists-scroller"
      data-back={edges.back || undefined}
      data-forward={edges.forward || undefined}
    >
      <div
        ref={ref}
        className="sidebar-playlists"
        data-windowed={windowed || undefined}
        onScroll={() => {
          measure();
          // Fill a large scroll jump before the browser paints it.
          if (windowed) flushSync(updateRange);
          else updateRange();
        }}
      >
        <div className="nav-section-title">
          <span>Playlists</span>
          <Link
            to="/playlists/new"
            className="iconbtn"
            style={{ width: 22, height: 22 }}
            aria-label="New playlist"
            title="New playlist"
          >
            <PlusIcon className="size-3" />
          </Link>
        </div>
        <NavItem
          to="/playlists"
          end
          icon={<QueueListIcon className="nav-icon" />}
          label="All playlists"
        />
        {playlists?.length === 0 && (
          <div
            className="mono sidebar-playlists-empty"
            style={{
              padding: "4px 10px",
              fontSize: 12,
              color: "var(--muted-foreground)",
            }}
          >
            None yet
          </div>
        )}
        {playlists && count > 0 && (
          <ul ref={rows} role="list" aria-label="Playlists">
            {rendered.map((i, n) => {
              const playlist = playlists[i];
              // The first and last rows stay mounted, so gaps between rows
              // account for all the missing height.
              const skipped = n > 0 ? i - rendered[n - 1] - 1 : 0;
              return (
                <li
                  key={playlist.id}
                  aria-setsize={count}
                  aria-posinset={i + 1}
                  style={skipped ? { marginTop: skipped * ROW_HEIGHT } : undefined}
                  onFocus={() => setFocusedId(playlist.id)}
                >
                  <PlaylistLink playlist={playlist} compact={layout === "compact"} />
                </li>
              );
            })}
          </ul>
        )}
      </div>
      {/* Pointer shortcuts only: tabbing brings each playlist into view. */}
      <button
        type="button"
        className="sidebar-scroll-arrow sidebar-scroll-arrow-up"
        tabIndex={-1}
        aria-hidden="true"
        disabled={!edges.back}
        onClick={() => scrollPage(-1)}
      >
        <ChevronUpIcon className="size-3.5" />
      </button>
      <button
        type="button"
        className="sidebar-scroll-arrow sidebar-scroll-arrow-down"
        tabIndex={-1}
        aria-hidden="true"
        disabled={!edges.forward}
        onClick={() => scrollPage(1)}
      >
        <ChevronDownIcon className="size-3.5" />
      </button>
    </div>
  );
}

// Follow a playlist across list refreshes without searching on every scroll.
function usePlaylistIndex(playlists: Playlist[] | null, id: string | undefined) {
  return useMemo(() => (playlists && id ? playlists.findIndex((p) => p.id === id) : -1), [playlists, id]);
}

// Scrolling only needs to mount links entering the window.
const PlaylistLink = memo(function PlaylistLink({ playlist, compact }: { playlist: Playlist; compact: boolean }) {
  return (
    <NavLink
      to={`/playlists/${playlist.id}`}
      title={compact ? playlist.name : undefined}
      data-tooltip-side="right"
      className={({ isActive }) => "sidebar-playlist" + (isActive ? " active" : "")}
    >
      <CoverArt
        className="sidebar-playlist-art"
        src={playlistArtUrl(playlist, THUMB_SIZE)}
        label={playlist.name}
      />
      <span className="sidebar-playlist-name">{playlist.name}</span>
    </NavLink>
  );
});
