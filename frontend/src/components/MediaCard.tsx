import { Link } from "react-router-dom";
import { Play as PlayIcon } from "lucide-react";
import type { ReactNode } from "react";
import CoverArt from "./CoverArt";

export default function MediaCard({
  to,
  coverUrl,
  title,
  subtitle,
  rankBadge,
  onPlay,
  playLabel,
}: {
  to: string;
  coverUrl?: string | null;
  title: string;
  subtitle?: ReactNode;
  rankBadge?: ReactNode;
  onPlay?: () => void;
  playLabel?: string;
}) {
  const playButton = onPlay && (
    <button
      type="button"
      className="card-play"
      aria-label={playLabel ?? "Play"}
      onClick={(e) => {
        e.preventDefault();
        e.stopPropagation();
        onPlay();
      }}
    >
      <PlayIcon className="size-4" />
    </button>
  );
  const art = (
    <CoverArt
      className="card-art"
      src={coverUrl}
      label={title}
    >
      {rankBadge}
    </CoverArt>
  );
  const sub = subtitle != null && <div className="card-sub">{subtitle}</div>;
  if (playButton) {
    // Opens and plays. The play button can't sit inside the link, so the
    // title is the link and stretches over the whole card (`.card-link`),
    // with the play button after it (for Tab order) and above it.
    return (
      <div className="card card-linked">
        {art}
        <div>
          <Link className="card-title card-link" to={to}>
            {title}
          </Link>
          {sub}
        </div>
        {playButton}
      </div>
    );
  }
  return (
    <Link className="card" to={to}>
      {art}
      <div>
        <div className="card-title">{title}</div>
        {sub}
      </div>
    </Link>
  );
}

/**
 * Stand-ins for a row of cards that is still loading. Same box as a real
 * card (square art, one title line, one subtitle line), so the row doesn't
 * change height when the cards arrive.
 */
export function MediaCardPlaceholders({ count = 6 }: { count?: number }) {
  return Array.from({ length: count }, (_, i) => (
    <div key={i} className="card card-placeholder" aria-hidden="true">
      <div className="card-art" />
      <div>
        <div className="card-title">
          <span className="skeleton-text" style={{ width: "70%" }} />
        </div>
        <div className="card-sub">
          <span className="skeleton-text" style={{ width: "45%" }} />
        </div>
      </div>
    </div>
  ));
}
