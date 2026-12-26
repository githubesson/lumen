import { useEffect, useMemo, useRef, useState } from "react";
import { Command, defaultFilter } from "cmdk";
import { Description as DialogDescription, Title as DialogTitle } from "@radix-ui/react-dialog";
import { useNavigate } from "react-router-dom";
import {
  SlidersHorizontal as AdjustmentsHorizontalIcon,
  LayoutDashboard as CustomizeIcon,
  LogOut as ArrowLeftEndOnRectangleIcon,
  Repeat as ArrowPathRoundedSquareIcon,
  Upload as ArrowUpTrayIcon,
  Shuffle as ArrowsRightLeftIcon,
  SkipBack as BackwardIcon,
  ChevronDown,
  ChevronUp,
  Clock as ClockIcon,
  Settings as Cog6ToothIcon,
  Disc3 as DiscIcon,
  Mail as EnvelopeIcon,
  SkipForward as ForwardIcon,
  Heart as HeartIcon,
  House as HomeIcon,
  Search as MagnifyingGlassIcon,
  Moon as MoonIcon,
  Music as MusicalNoteIcon,
  Pause as PauseIcon,
  Play as PlayIcon,
  Plus as PlusIcon,
  ListMusic as QueueListIcon,
  Sun as SunIcon,
  UserRound as UserIcon,
} from "lucide-react";
import {
  albumArtUrl,
  api,
  artistImageUrl,
  errorMessage,
  trackCoverUrl,
  SEARCH_TYPE_OPTIONS,
  searchTyped,
  type SearchResponse,
  type SearchType,
  type SearchAlbum,
  type SearchArtist,
  type Playlist,
  type TrackListItem,
} from "../api";
import CoverArt from "./CoverArt";
import HoldRow from "./HoldRow";
import SegmentedControl from "./SegmentedControl";
import { displayText } from "../lib/format";
import { albumSubtitle, artistSubtitle } from "@music-library/core/entity-labels";
import { searchEntityTarget } from "@music-library/core/entity-target";
import { useTrackContextMenu } from "../lib/useTrackContextMenu";
import { CUSTOMIZE_HOME_PATH } from "./home/homeArrangement";
import { useAuth } from "../context/Auth";
import { usePlayer } from "../context/Player";
import { useTheme } from "../context/Theme";

const SEARCH_PLACEHOLDER_NOUN: Record<SearchType, string> = {
  all: "music",
  track: "songs",
  album: "albums",
  artist: "artists",
};

interface Props {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  playlists: Playlist[];
  pendingInvites: number;
  onOpenTweaks: () => void;
  onOpenUpload: () => void;
}

export default function CommandPalette({
  open,
  onOpenChange,
  playlists,
  pendingInvites,
  onOpenTweaks,
  onOpenUpload,
}: Props) {
  const navigate = useNavigate();
  const { me, logout } = useAuth();
  const { theme, toggle: toggleTheme } = useTheme();
  // Displayed state: it follows the device the player controls route to.
  const {
    current,
    isPlaying,
    toggle,
    next,
    prev,
    toggleShuffle,
    cycleRepeat,
    play,
  } = usePlayer();
  const hasTrack = !!current;

  const [query, setQuery] = useState("");
  const [searchType, setSearchType] = useState<SearchType>("all");
  const inputRef = useRef<HTMLInputElement>(null);
  const [tracks, setTracks] = useState<TrackListItem[]>([]);
  const [albums, setAlbums] = useState<SearchAlbum[]>([]);
  const [artists, setArtists] = useState<SearchArtist[]>([]);
  const [loading, setLoading] = useState(false);
  // Library results are up and usable, TIDAL's are still out.
  const [tidalPending, setTidalPending] = useState(false);
  const [searchError, setSearchError] = useState<string | null>(null);
  const reqId = useRef(0);
  const listRef = useRef<HTMLDivElement>(null);
  // Whether the highlight is where the pointer or the arrow keys put it.
  const aimed = useRef(false);

  // Reset query whenever the dialog opens so the user starts fresh.
  useEffect(() => {
    if (open) {
      // Opening the external dialog state starts a fresh search session.
      // eslint-disable-next-line react-hooks/set-state-in-effect
      setQuery("");
      setSearchType("all");
      setTracks([]);
      setAlbums([]);
      setArtists([]);
      setSearchError(null);
    }
  }, [open]);

  // Fetch only the selected entity type; the library page continues this
  // preview with full source/type pagination.
  useEffect(() => {
    const q = query.trim();
    aimed.current = false;
    if (!open || q.length < 2) {
      // A non-searchable query intentionally clears the previous result set.
      // eslint-disable-next-line react-hooks/set-state-in-effect
      setTracks([]);
      setAlbums([]);
      setArtists([]);
      setSearchError(null);
      setLoading(false);
      setTidalPending(false);
      return;
    }
    setSearchError(null);
    setLoading(true);
    setTidalPending(false);
    const id = ++reqId.current;
    const controller = new AbortController();
    const show = (result: SearchResponse, partial: boolean) => {
      if (controller.signal.aborted || id !== reqId.current) return;
      setAlbums(result.albums ?? []);
      setArtists(result.artists ?? []);
      setTracks(result.tracks ?? []);
      setSearchError(result.warnings?.join(" ") || null);
      setLoading(false);
      setTidalPending(partial);
    };
    const t = window.setTimeout(async () => {
      try {
        const result = await api.searchLocalFirst(
          {
            q,
            type: searchType,
            limit: searchType === "all" ? 8 : 20,
            signal: controller.signal,
          },
          (local) => show(local, true),
        );
        show(result, false);
      } catch (err) {
        if (controller.signal.aborted) return;
        if (id === reqId.current) {
          // A failed query must not reactivate the previous query's results.
          setTracks([]);
          setAlbums([]);
          setArtists([]);
          setSearchError(errorMessage(err, "Search failed."));
          setLoading(false);
        }
      }
    }, 160);
    return () => {
      controller.abort();
      window.clearTimeout(t);
    };
  }, [query, open, searchType]);

  const searching = query.trim().length >= 2;
  const hasResults = albums.length + artists.length + tracks.length > 0;
  // The palette mounts on open, so a one-time read is enough. Next to the
  // type switcher a phone-width input only fits the short placeholder.
  const [compact] = useState(() => window.matchMedia("(max-width: 480px)").matches);

  // TIDAL's rows land among the library's. A row someone has picked out stays
  // put meanwhile, so the click or Enter on its way hits what it was meant for.
  const heldRow = () =>
    aimed.current
      ? listRef.current?.querySelector<HTMLElement>('[cmdk-item][aria-selected="true"]') ?? null
      : null;

  const close = () => onOpenChange(false);

  // Music results are disabled while a search is out; commands stay usable.
  const run = (fn: () => void) => {
    fn();
    close();
  };

  const isAdmin = me?.role === "admin";
  const {
    bind: bindCtx,
    menu: trackCtxMenu,
    close: closeCtx,
    isOpen: isCtxOpen,
  } = useTrackContextMenu();

  const actions = useMemo(
    () =>
      [
        {
          id: "theme",
          label: theme === "dark" ? "Switch to light mode" : "Switch to dark mode",
          keywords: "appearance theme dark light mode",
          icon: theme === "dark" ? SunIcon : MoonIcon,
          perform: toggleTheme,
        },
        {
          id: "tweaks",
          label: "Open settings",
          keywords: "tweaks preferences radius density layout output last.fm updates server discord desktop",
          icon: AdjustmentsHorizontalIcon,
          perform: onOpenTweaks,
        },
        {
          id: "customize-home",
          label: "Customize Home",
          keywords: "rearrange reorder move swap hide panels board layout",
          icon: CustomizeIcon,
          perform: () => navigate(CUSTOMIZE_HOME_PATH),
        },
        {
          id: "upload",
          label: "Upload music",
          keywords: "add import ingest files",
          icon: ArrowUpTrayIcon,
          perform: onOpenUpload,
        },
        {
          id: "import-playlist",
          label: "Import playlist",
          keywords: "link spotify apple music tidal deezer youtube lab86",
          icon: QueueListIcon,
          perform: () => navigate("/playlists/import"),
        },
        {
          id: "new-playlist",
          label: "New playlist",
          keywords: "create playlist",
          icon: PlusIcon,
          perform: () => navigate("/playlists/new"),
        },
        {
          id: "logout",
          label: "Sign out",
          keywords: "logout sign out",
          icon: ArrowLeftEndOnRectangleIcon,
          perform: async () => {
            await logout();
            navigate("/login", { replace: true });
          },
        },
      ].filter(Boolean),
    [theme, toggleTheme, onOpenTweaks, onOpenUpload, navigate, logout],
  );

  const playback = useMemo(
    () => [
      {
        id: "playpause",
        label: isPlaying ? "Pause" : "Play",
        keywords: "playback toggle",
        icon: isPlaying ? PauseIcon : PlayIcon,
        perform: toggle,
        disabled: !hasTrack,
      },
      {
        id: "next",
        label: "Next track",
        keywords: "skip forward",
        icon: ForwardIcon,
        perform: next,
        disabled: !hasTrack,
      },
      {
        id: "prev",
        label: "Previous track",
        keywords: "back prev",
        icon: BackwardIcon,
        perform: prev,
        disabled: !hasTrack,
      },
      {
        id: "shuffle",
        label: "Toggle shuffle",
        keywords: "random",
        icon: ArrowsRightLeftIcon,
        perform: toggleShuffle,
      },
      {
        id: "repeat",
        label: "Cycle repeat",
        keywords: "repeat loop",
        icon: ArrowPathRoundedSquareIcon,
        perform: cycleRepeat,
      },
    ],
    [isPlaying, hasTrack, toggle, next, prev, toggleShuffle, cycleRepeat],
  );

  return (
    <Command.Dialog
      open={open}
      onOpenChange={(v) => {
        // When a right-click menu is open, Radix's dismissable-layer fires
        // close-intent for any click on the portaled menu (it sits outside
        // the dialog's content tree). Swallow that one dismissal and close
        // just the ctx menu — keep the palette itself up.
        if (!v && isCtxOpen) {
          closeCtx();
          return;
        }
        if (!v) closeCtx();
        onOpenChange(v);
      }}
      label="Command palette"
      shouldFilter={!searching}
      // Match the trimmed query used to rank playlists before paging. Their
      // IDs distinguish duplicate names but shouldn't affect the score.
      filter={(value, search, keywords) =>
        value.startsWith("playlist ")
          ? defaultFilter("playlist", search.trim(), keywords)
          : defaultFilter(value, search, keywords)}
      loop
    >
      <DialogTitle className="sr-only">Command palette</DialogTitle>
      <DialogDescription className="sr-only">Search your music or run a command.</DialogDescription>
      <div className="cmdk-input-row">
        <MagnifyingGlassIcon className="size-4 shrink-0 text-muted-foreground" />
        <Command.Input
          autoFocus
          ref={inputRef}
          value={query}
          onValueChange={(value) => {
            searchTyped();
            if (listRef.current) listRef.current.scrollTop = 0;
            setQuery(value);
          }}
          onKeyDown={(e) => {
            // While a library search is in flight, swallow Enter so the user
            // doesn't accidentally activate a stale highlight from the previous
            // query. cmdk processes Enter on capture, so stop it there too.
            if (e.key === "Enter" && loading) {
              e.preventDefault();
              e.stopPropagation();
            }
          }}
          onKeyDownCapture={(e) => {
            if (/^(ArrowUp|ArrowDown|Home|End)$/.test(e.key) || e.ctrlKey) aimed.current = true;
            if (e.key === "Enter" && loading) {
              e.preventDefault();
              e.stopPropagation();
            }
          }}
          placeholder={compact ? `Search ${SEARCH_PLACEHOLDER_NOUN[searchType]}` : `Type a command or search ${SEARCH_PLACEHOLDER_NOUN[searchType]}…`}
        />
        <div className="cmdk-type" onKeyDown={(event) => { if (event.key !== "Escape" && event.key !== "Tab") event.stopPropagation(); }}>
          <SegmentedControl
            aria-label="Search type"
            value={searchType}
            options={SEARCH_TYPE_OPTIONS}
            onChange={(type) => { setSearchType(type); inputRef.current?.focus(); }}
          />
        </div>
      </div>

      <Command.List ref={listRef} className="cmdk-list" onPointerMove={() => { aimed.current = true; }}>
        <HoldRow search={`${searchType} ${query}`} settling={tidalPending} row={heldRow} scroller=".cmdk-list">
          {loading && <Command.Loading>Searching…</Command.Loading>}
          {searchError ? (
            !hasResults && (
              <div className="cmdk-empty" role="alert">
                {searchError}
              </div>
            )
          ) : (
            <Command.Empty className="cmdk-empty">No results.</Command.Empty>
          )}

          {albums.length > 0 && (
            <Command.Group heading="Albums">
              {albums.map((a) => {
                const target = searchEntityTarget(a);
                const art = albumArtUrl(a, 64);
                return (
                  <Command.Item
                    disabled={loading}
                    key={`album-${a.id}`}
                    value={`album ${a.id} ${a.title} ${a.artist_name ?? ""}`}
                    onSelect={() =>
                      run(() =>
                        navigate(
                          `/library?q=${encodeURIComponent(query.trim())}&type=${searchType}&${target.kind === "tidal" ? "tidalAlbum" : "album"}=${encodeURIComponent(target.id)}`,
                        ),
                      )
                    }
                  >
                    <CoverArt
                      className="cmdk-art"
                      src={art}
                      label={a.title}
                      forcePlaceholder={!art}
                    />
                    <span className="cmdk-item-main">
                      <span className="cmdk-item-title">{displayText(a.title)}</span>
                      <span className="cmdk-item-sub">{albumSubtitle(a)}</span>
                    </span>
                    <span className="cmdk-shortcut">open</span>
                  </Command.Item>
                );
              })}
            </Command.Group>
          )}

          {artists.length > 0 && (
            <Command.Group heading="Artists">
              {artists.map((a) => {
                const target = searchEntityTarget(a);
                const art = artistImageUrl(a, [], 64);
                return (
                  <Command.Item
                    disabled={loading}
                    key={`artist-${a.id}`}
                    value={`artist ${a.id} ${a.name}`}
                    onSelect={() =>
                      run(() =>
                        navigate(
                          `/library?q=${encodeURIComponent(query.trim())}&type=${searchType}&${target.kind === "tidal" ? "tidalArtist" : "artist"}=${encodeURIComponent(target.id)}&artistName=${encodeURIComponent(a.name)}`,
                        ),
                      )
                    }
                  >
                    <CoverArt
                      className="cmdk-art"
                      label={a.name}
                      src={art}
                      radius={999}
                      forcePlaceholder={!art}
                    />
                    <span className="cmdk-item-main">
                      <span className="cmdk-item-title">{displayText(a.name)}</span>
                      <span className="cmdk-item-sub">{artistSubtitle(a)}</span>
                    </span>
                    <span className="cmdk-shortcut">open</span>
                  </Command.Item>
                );
              })}
            </Command.Group>
          )}

          {tracks.length > 0 && (
            <Command.Group heading="Tracks">
              {tracks.map((t) => (
                <Command.Item
                  disabled={loading}
                  key={`track-${t.id}`}
                  value={`track ${t.id} ${t.title} ${t.artist ?? ""} ${t.album_title ?? ""}`}
                  onSelect={() =>
                    run(() => play(t, tracks))
                  }
                  onContextMenu={bindCtx(t, { queue: tracks })}
                >
                  <CoverArt
                    className="cmdk-art"
                    src={trackCoverUrl(t, 64)}
                    label={t.album_title || t.title}
                  />
                  <span className="cmdk-item-main">
                    <span className="cmdk-item-title">{displayText(t.title)}</span>
                    <span className="cmdk-item-sub">
                      {displayText(t.artist, "Unknown artist")}
                      {t.album_title ? ` · ${displayText(t.album_title)}` : ""}
                      {t.source === "tidal" ? " · TIDAL" : ""}
                    </span>
                  </span>
                  <span className="cmdk-shortcut">play</span>
                </Command.Item>
              ))}
            </Command.Group>
          )}

          {searching && <Command.Item value="show all search results" onSelect={() => run(() => navigate(`/library?q=${encodeURIComponent(query.trim())}&type=${searchType}`))}>
            <MagnifyingGlassIcon className="size-4" /><span>View all results</span>
          </Command.Item>}

          {(!searching || searchType === "all") && <>
          <Command.Group heading="Navigate">
            <NavItem icon={HomeIcon} label="Home" hint="/" onSelect={() => run(() => navigate("/"))} />
            <NavItem icon={MusicalNoteIcon} label="Tracks" hint="/library" onSelect={() => run(() => navigate("/library"))} />
            <NavItem icon={DiscIcon} label="Albums" hint="/library?view=albums" onSelect={() => run(() => navigate("/library?view=albums"))} />
            <NavItem icon={UserIcon} label="Artists" hint="/library?view=artists" onSelect={() => run(() => navigate("/library?view=artists"))} />
            <NavItem icon={HeartIcon} label="Favorites" hint="/favorites" onSelect={() => run(() => navigate("/favorites"))} />
            <NavItem icon={ClockIcon} label="Recent" hint="/recent" onSelect={() => run(() => navigate("/recent"))} />
            <NavItem icon={QueueListIcon} label="Playlists" hint="/playlists" onSelect={() => run(() => navigate("/playlists"))} />
            {pendingInvites > 0 && (
              <NavItem
                icon={EnvelopeIcon}
                label="Pending invites"
                hint={`${pendingInvites}`}
                onSelect={() => run(() => navigate("/invites"))}
              />
            )}
            {isAdmin && (
              <NavItem
                icon={Cog6ToothIcon}
                label="Admin"
                hint="/admin"
                onSelect={() => run(() => navigate("/admin"))}
              />
            )}
          </Command.Group>

          <PlaylistCommands
            key={query}
            playlists={playlists}
            query={query.trim()}
            onSelect={(id) => run(() => navigate(`/playlists/${id}`))}
          />

          <Command.Group heading="Playback">
            {playback.map((a) => (
              <Command.Item
                key={a.id}
                value={`playback ${a.label} ${a.keywords}`}
                onSelect={() => !a.disabled && run(a.perform)}
                disabled={a.disabled}
              >
                <a.icon className="size-4 shrink-0 text-muted-foreground" />
                <span className="cmdk-item-main">
                  <span className="cmdk-item-title">{a.label}</span>
                </span>
              </Command.Item>
            ))}
          </Command.Group>

          <Command.Group heading="Actions">
            {actions.map((a) => (
              <Command.Item
                key={a.id}
                value={`action ${a.label} ${a.keywords}`}
                onSelect={() => run(a.perform)}
              >
                <a.icon className="size-4 shrink-0 text-muted-foreground" />
                <span className="cmdk-item-main">
                  <span className="cmdk-item-title">{a.label}</span>
                </span>
              </Command.Item>
            ))}
          </Command.Group>
          </>}
        </HoldRow>
      </Command.List>
      {/* Outside the list, so it shows without moving the rows. */}
      {searchError && hasResults && <div className="cmdk-notice" role="alert">{searchError}</div>}

      <div className="cmdk-footer">
        <span className="mono">
          <kbd className="cmdk-kbd">↵</kbd> to select
        </span>
        <span className="mono">
          <kbd className="cmdk-kbd">↑</kbd>
          <kbd className="cmdk-kbd">↓</kbd> to navigate
        </span>
        <span className="mono">
          <kbd className="cmdk-kbd">esc</kbd> to close
        </span>
        <span style={{ flex: 1 }} />
        <span className="mono cmdk-footer-brand">{tidalPending ? "Searching TIDAL…" : "Lumen"}</span>
      </div>
      {trackCtxMenu}
    </Command.Dialog>
  );
}

const PLAYLIST_PAGE_SIZE = 25;

function PlaylistCommands({ playlists, query, onSelect }: {
  playlists: Playlist[];
  query: string;
  onSelect: (id: string) => void;
}) {
  const [offset, setOffset] = useState(0);
  const group = useRef<HTMLDivElement>(null);
  // Rank the whole collection before paging, even when music search turns
  // off cmdk's filtering. Opening the palette doesn't need to scan it at all.
  const matches = useMemo(() => {
    if (!query) return playlists;
    return playlists
      // A single letter still uses cmdk's command matching. For music
      // searches, rank titles directly so "play" doesn't match every row.
      .map((p) => ({ p, score: defaultFilter(query.length === 1 ? `playlist ${p.name}` : p.name, query) }))
      .filter(({ score }) => score > 0)
      .sort((a, b) => b.score - a.score)
      .map(({ p }) => p);
  }, [playlists, query]);
  const start = offset < matches.length ? offset : 0;
  const end = Math.min(start + PLAYLIST_PAGE_SIZE, matches.length);
  const changePage = (nextOffset: number) => {
    setOffset(nextOffset);
    // cmdk finishes filtering newly registered items after the page changes.
    requestAnimationFrame(() => {
      group.current?.querySelector('[aria-selected="true"]')?.scrollIntoView({ block: "nearest" });
    });
  };

  if (!matches.length) return null;
  const heading = matches.length > PLAYLIST_PAGE_SIZE
    ? `Playlists · ${start + 1}–${end} of ${matches.length}`
    : "Playlists";
  // Each paging command becomes the adjacent playlist when selected. Keep
  // its key, cmdk value and DOM id so the highlight follows it across pages.
  const first = Math.max(0, start - 1);
  return (
    <Command.Group ref={group} heading={heading} onMouseDown={(e) => e.preventDefault()}>
      {matches.slice(first, end + 1).map((p, index) => {
        const previous = first + index < start;
        const next = first + index === end;
        const Icon = previous ? ChevronUp : next ? ChevronDown : QueueListIcon;
        return (
          <Command.Item
            key={p.id}
            value={`playlist ${p.id}`}
            keywords={[p.name]}
            onSelect={() => {
              if (previous) changePage(start - PLAYLIST_PAGE_SIZE);
              else if (next) changePage(end);
              else onSelect(p.id);
            }}
          >
            <Icon className="size-4 shrink-0 text-muted-foreground" />
            <span className="cmdk-item-main">
              <span className="cmdk-item-title">
                {previous ? "Previous playlists" : next ? "Next playlists" : p.name}
              </span>
              {!previous && !next && (
                <span className="cmdk-item-sub">
                  {p.visibility === "collaborative" ? "collaborative" : "private"}
                </span>
              )}
            </span>
          </Command.Item>
        );
      })}
    </Command.Group>
  );
}

function NavItem({
  icon: Icon,
  label,
  hint,
  onSelect,
}: {
  icon: typeof MusicalNoteIcon;
  label: string;
  hint?: string;
  onSelect: () => void;
}) {
  return (
    <Command.Item value={`navigate ${label}`} onSelect={onSelect}>
      <Icon className="size-4 shrink-0 text-muted-foreground" />
      <span className="cmdk-item-main">
        <span className="cmdk-item-title">{label}</span>
      </span>
      {hint && <span className="cmdk-shortcut">{hint}</span>}
    </Command.Item>
  );
}
