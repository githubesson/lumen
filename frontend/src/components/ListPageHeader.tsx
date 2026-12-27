import type { ReactNode } from "react";
import { trackCoverUrl, type TrackListItem } from "../api";

// The art is 200px wide; enough for a 2x screen.
const ART_SIZE = 400;

export default function ListPageHeader({
  kind,
  title,
  description,
  heroTrack,
  fallbackIcon,
  art,
  meta,
  actions,
}: {
  kind: ReactNode;
  title: ReactNode;
  /** Muted paragraph between title and meta (e.g. a playlist description). */
  description?: ReactNode;
  heroTrack?: TrackListItem | null;
  fallbackIcon?: ReactNode;
  /** Custom art node; overrides the heroTrack/fallback art when provided. */
  art?: ReactNode;
  meta?: ReactNode;
  actions?: ReactNode;
}) {
  const cover = heroTrack ? trackCoverUrl(heroTrack, ART_SIZE) : null;
  return (
    <header className="detail-header">
      {art ?? (
        <div
          className="detail-art"
          style={
            cover
              ? { backgroundImage: `url(${cover})` }
              : { background: "var(--muted)" }
          }
        >
          {!cover && fallbackIcon}
        </div>
      )}
      <div className="detail-body">
        <div className="detail-kind">{kind}</div>
        <h1 className="detail-title">{title}</h1>
        {description != null && (
          <p
            style={{
              color: "var(--muted-foreground)",
              fontSize: 14,
              margin: "0 0 10px",
              maxWidth: "60ch",
            }}
          >
            {description}
          </p>
        )}
        {meta != null && <div className="detail-meta">{meta}</div>}
        {actions != null && <div className="detail-actions">{actions}</div>}
      </div>
    </header>
  );
}
