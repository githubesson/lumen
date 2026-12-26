import { memo, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { createPortal, flushSync } from "react-dom";
import { Music as MusicalNoteIcon, X as XMarkIcon } from "lucide-react";
import { queueProgress } from "@music-library/core";
import { trackCoverUrl, type TrackListItem } from "../api";
import { usePlayer, usePlayerControls, useRemotePlayback } from "../context/Player";
import { displayText } from "../lib/format";
import { useDismiss } from "../lib/useDismiss";
import { useTransitionMount } from "../lib/useTransitionMount";
import CoverArt from "./CoverArt";
import {
  useContextMenuClickGuard,
  useTrackContextMenu,
} from "../lib/useTrackContextMenu";

type BindTrackContext = ReturnType<typeof useTrackContextMenu>["bind"];

interface Props {
  open: boolean;
  /** Element the popover anchors above; usually the queue button. */
  anchor: HTMLElement | null;
  onClose: () => void;
}

/**
 * Upcoming-tracks list anchored above the mini-player queue button.
 * Click a row to jump playback there. Portaled to body so the mini-player's
 * `overflow: hidden` can't clip it.
 */
export default function QueuePopover({
  open,
  anchor,
  onClose,
}: Props) {
  const { targetDevice } = useRemotePlayback();
  const position = useQueuePosition();
  const ref = useRef<HTMLDivElement>(null);
  // Same right-click menu as every other track list. Only for this app's
  // own queue: a remote device's rows aren't ours to act on.
  const {
    bind: bindCtx,
    menu: ctxMenu,
    close: closeCtx,
    isOpen: ctxOpen,
  } = useTrackContextMenu();
  const canContext = !targetDevice;

  useDismiss(ref, {
    onDismiss: onClose,
    // While the row menu is open, Escape and outside clicks are the menu's:
    // the first one closes only the menu, the next one the queue.
    enabled: open && !ctxOpen,
    capture: true,
    // The context menu is portaled outside the popover; using it mustn't
    // close the queue it was opened from.
    ignore: (target) =>
      !!anchor?.contains(target) ||
      (target instanceof Element && !!target.closest(".ctx-menu")),
  });

  // The queue stops mousedown from bubbling, so the row menu never sees
  // clicks inside it; the guard closes it instead, and swallows the click so
  // it can't also play a row and close the queue.
  const clickGuard = useContextMenuClickGuard(closeCtx);

  // The menu belongs to a queue row; it goes when the queue does.
  useEffect(() => {
    if (!open) closeCtx();
  }, [open, closeCtx]);

  const { mounted, visible } = useTransitionMount(open, 180);

  if (!mounted || !anchor) return null;

  const rect = anchor.getBoundingClientRect();
  const width = 360;
  const maxHeight = Math.min(440, window.innerHeight - 120);
  const bottom = Math.max(12, window.innerHeight - rect.top + 8);
  const right = Math.max(12, window.innerWidth - rect.right);

  return createPortal(
    <div
      ref={ref}
      className="queue-pop"
      data-closed={!visible || undefined}
      // Mounted only to play its exit: pointer-events alone would still
      // leave these controls tabbable and exposed to assistive tech.
      inert={visible ? undefined : ""}
      role="dialog"
      aria-label="Play queue"
      style={{ bottom, right, width, maxHeight }}
      onPointerDown={(e) => e.stopPropagation()}
      onMouseDown={(e) => e.stopPropagation()}
      onMouseDownCapture={clickGuard.onMouseDownCapture}
      onClickCapture={clickGuard.onClickCapture}
    >
      <div className="queue-pop-head">
        <span className="queue-pop-title-h">Queue</span>
        {position && <span className="queue-pop-pos">{position}</span>}
        <span style={{ flex: 1 }} />
        <button
          type="button"
          className="iconbtn queue-pop-close"
          aria-label="Close queue"
          onClick={onClose}
        >
          <XMarkIcon className="size-3.5" />
        </button>
      </div>

      <QueueList
        bindCtx={canContext ? bindCtx : undefined}
        onJumped={onClose}
      />
      {ctxMenu}
    </div>,
    document.body,
  );
}

/** "12 / 40": where playback is in the queue, or null with nothing playing. */
export function useQueuePosition(): string | null {
  const { queue, index, current } = usePlayer();
  const { targetDevice } = useRemotePlayback();
  const remoteQueue = targetDevice?.queue;
  if (!current) return null;
  const { position, total } = queueProgress({ queue, index }, remoteQueue);
  return `${position} / ${total}`;
}

/**
 * The now-playing row and everything after it. Click a row to jump playback
 * there. Shared by the queue popover and the mini player's queue panel.
 *
 * Renders two items for its container's flex column: the playing track's
 * band, and under it the scrolling "Up next" list. The band stays put while
 * the list scrolls, and spans the container whatever its scrollbar takes.
 */
export function QueueList({
  bindCtx,
  onJumped,
}: {
  /** Right-click menu for this app's own queue rows. */
  bindCtx?: BindTrackContext;
  /** Called after a row click jumps playback. */
  onJumped?: () => void;
}) {
  const { queue, index, current } = usePlayer();
  const { jumpTo } = usePlayerControls();
  const { targetDevice } = useRemotePlayback();
  // A remote device's queue arrives as a window of a longer one.
  const { upcoming: upcomingTotal } = queueProgress(
    { queue, index },
    targetDevice?.queue,
  );
  return <QueueContents queue={queue} index={index} current={current} jumpTo={jumpTo} upcomingTotal={upcomingTotal} bindCtx={bindCtx} onJumped={onJumped} />;
}

const QueueContents = memo(function QueueContents({ queue, index, current, jumpTo, upcomingTotal, bindCtx, onJumped }: {
  queue: TrackListItem[];
  index: number;
  current: TrackListItem | null;
  jumpTo: (index: number) => void;
  /** Tracks after the current one in the whole queue, beyond any remote window. */
  upcomingTotal: number;
  bindCtx?: BindTrackContext;
  onJumped?: () => void;
}) {
  if (!current && queue.length === 0) {
    return (
      <div className="queue-pop-list">
        <div className="queue-pop-empty">
          <MusicalNoteIcon className="size-5" aria-hidden="true" />
          <span>Play something to start a queue.</span>
        </div>
      </div>
    );
  }

  return (
    <>
      {current && (
        <QueueRow
          title={current.title}
          artist={current.artist}
          coverUrl={trackCoverUrl(current, 96)}
          active
          onContextMenu={bindCtx?.(current, { queue, onPlay: () => jumpTo(index) })}
        />
      )}

      {index + 1 < queue.length ? (
        <UpNextList
          queue={queue}
          first={index + 1}
          total={upcomingTotal}
          jumpTo={jumpTo}
          bindCtx={bindCtx}
          onJumped={onJumped}
        />
      ) : (
        <div className="queue-pop-list">
          <div className="queue-pop-hint">Nothing queued after this.</div>
        </div>
      )}
    </>
  );
});

/** Height of a .queue-pop-row under "Up next": a 32px cover with 4px around it. */
const ROW_HEIGHT = 40;

/** A list up to this long is rendered whole, so the browser's find covers it. */
const WHOLE_LIST_MAX = 50;

/** Rows rendered above and below the ones in view of a longer list. */
const OVERSCAN = 8;

/**
 * The queue from `first` on. A queue can hold thousands of tracks, so of a
 * long one only the rows near the viewport are rendered, in a box as tall as
 * all of them, with a margin in place of the rows left out.
 */
function UpNextList({ queue, first, total, jumpTo, bindCtx, onJumped }: {
  queue: TrackListItem[];
  /** Queue index of the first upcoming track. */
  first: number;
  /** Upcoming tracks in the whole queue, beyond any remote window. */
  total: number;
  jumpTo: (index: number) => void;
  bindCtx?: BindTrackContext;
  onJumped?: () => void;
}) {
  const listRef = useRef<HTMLDivElement>(null);
  const rowsRef = useRef<HTMLDivElement>(null);
  const count = queue.length - first;

  // Until it scrolls, a list shows its first rows: enough here to fill it.
  const [range, setRange] = useState({ start: 0, end: 20 });
  const scrollTop = useRef(0);
  const updateRange = useCallback(() => {
    const list = listRef.current;
    const rows = rowsRef.current;
    if (!list || !rows) return;
    scrollTop.current = list.scrollTop;
    const top = list.scrollTop - rows.offsetTop;
    const start = Math.floor(top / ROW_HEIGHT) - OVERSCAN;
    const end = Math.ceil((top + list.clientHeight) / ROW_HEIGHT) + OVERSCAN;
    setRange((prev) => (prev.start === start && prev.end === end ? prev : { start, end }));
  }, []);

  useEffect(() => {
    if (!listRef.current || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(updateRange);
    observer.observe(listRef.current);
    return () => observer.disconnect();
  }, [updateRange]);

  // When playback moves, rows leave or join above the ones in view. Those
  // stay where they are on screen, unless the list is at its top. The
  // browser's scroll anchoring (off for this list) loses them on a long jump,
  // when none of the rendered rows survive. The offset is the one from before
  // the change: a shorter list may have clamped it already.
  const shown = useRef({ queue, first });
  useLayoutEffect(() => {
    const before = shown.current;
    shown.current = { queue, first };
    const list = listRef.current;
    const rows = rowsRef.current;
    if (!list || !rows || !scrollTop.current) return;
    const moved = (before.first - first) * ROW_HEIGHT;
    const above = Math.floor((scrollTop.current - rows.offsetTop) / ROW_HEIGHT);
    const inView = Math.max(first, before.first + above);
    if (moved && above >= 0 && queue[inView]?.id === before.queue[inView]?.id) {
      list.scrollTop = scrollTop.current + moved;
    }
    updateRange();
  }, [queue, first, updateRange]);

  // Rows outside the window that stay rendered: the one last focused or
  // right-clicked, so scrolling away can't drop focus or the place a closing
  // menu returns it to, and the rows Tab goes to from there and from either
  // side of the list.
  const [held, setHeld] = useState(-1);
  const wanted = new Set([0, held - first - 1, held - first, held - first + 1, count - 1]);
  const whole = count <= WHOLE_LIST_MAX;
  for (let i = whole ? 0 : range.start; i < (whole ? count : range.end); i++) wanted.add(i);
  const rendered = [...wanted].filter((i) => i >= 0 && i < count).sort((a, b) => a - b);

  return (
    <div
      ref={listRef}
      className="queue-pop-list"
      // In the same frame, so a jump down the list never paints without rows.
      onScroll={() => flushSync(updateRange)}
    >
      <div className="queue-pop-heading">Up next · {total}</div>
      <div ref={rowsRef} role="list" style={{ height: count * ROW_HEIGHT }}>
        {rendered.map((i, n) => (
          <UpNextRow
            key={`${queue[first + i].id}-${first + i}`}
            queue={queue}
            at={first + i}
            position={i + 1}
            total={total}
            skipped={n > 0 ? i - rendered[n - 1] - 1 : 0}
            jumpTo={jumpTo}
            bindCtx={bindCtx}
            onJumped={onJumped}
            onHold={setHeld}
          />
        ))}
      </div>
    </div>
  );
}

// Memoized: a scrolled frame renders only the rows it brings in.
const UpNextRow = memo(function UpNextRow({ queue, at, position, total, skipped, jumpTo, bindCtx, onJumped, onHold }: {
  queue: TrackListItem[];
  /** Queue index of the row's track. */
  at: number;
  /** 1-based place under "Up next". */
  position: number;
  total: number;
  /** Rows left out between this one and the one rendered before it. */
  skipped: number;
  jumpTo: (index: number) => void;
  bindCtx?: BindTrackContext;
  onJumped?: () => void;
  onHold: (at: number) => void;
}) {
  const t = queue[at];
  return (
    <div
      role="listitem"
      aria-setsize={total}
      aria-posinset={position}
      style={skipped ? { marginTop: skipped * ROW_HEIGHT } : undefined}
      onFocus={() => onHold(at)}
      onContextMenu={() => onHold(at)}
    >
      <QueueRow
        title={t.title}
        artist={t.artist}
        coverUrl={trackCoverUrl(t, 64)}
        onClick={() => {
          jumpTo(at);
          onJumped?.();
        }}
        onContextMenu={bindCtx?.(t, { queue, onPlay: () => jumpTo(at) })}
      />
    </div>
  );
});

function QueueRow({
  title,
  artist,
  coverUrl,
  active,
  onClick,
  onContextMenu,
}: {
  title: string;
  artist?: string;
  coverUrl?: string;
  active?: boolean;
  onClick?: () => void;
  onContextMenu?: React.MouseEventHandler<HTMLElement>;
}) {
  const content = (
    <>
      <CoverArt className="queue-pop-art" src={coverUrl} label={title} />
      <div className="queue-pop-text">
        {/* The playing track is a band of its own, captioned like the share
            page's header, rather than a section heading over a row. */}
        {active && <div className="queue-pop-eyebrow">Now playing</div>}
        <div className="queue-pop-title">{displayText(title)}</div>
        <div className="queue-pop-artist">{displayText(artist, "Unknown artist")}</div>
      </div>
    </>
  );
  if (!onClick) {
    return (
      <div className={"queue-pop-row" + (active ? " active" : "")} onContextMenu={onContextMenu}>
        {content}
      </div>
    );
  }
  return (
    <button
      type="button"
      className={"queue-pop-row" + (active ? " active" : "")}
      onClick={onClick}
      onContextMenu={onContextMenu}
    >
      {content}
    </button>
  );
}
