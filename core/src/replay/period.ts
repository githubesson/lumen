import type { ReplayBucket } from "../api";

/**
 * Each variant maps to a stable cache key, a chip label, a hero title, and a
 * from/to/bucket range for the API.
 */
export type Period =
  | { kind: "all" }
  | { kind: "this-year" }
  | { kind: "year"; year: number }
  | { kind: "this-month" }
  | { kind: "last-30" };

/** Stable string key for query caching and picker selection. */
export function periodKey(p: Period): string {
  return p.kind === "year" ? `year:${p.year}` : p.kind;
}

/**
 * The period a {@link periodKey} names, or null for anything else. Lets a
 * link open Replay on a given window (`/replay?period=last-30`).
 */
export function parsePeriodKey(key: string | null | undefined): Period | null {
  switch (key) {
    case "all":
    case "this-year":
    case "this-month":
    case "last-30":
      return { kind: key };
  }
  const year = /^year:(\d{4})$/.exec(key ?? "");
  return year ? { kind: "year", year: Number(year[1]) } : null;
}

/**
 * The one spelling of a `?period=` value, or null for the default (this
 * year). Null also stands in for anything with no pill to show it: a value
 * that isn't a period, the current year by number, or a year the server has
 * no plays for. `availableYears` is null while unknown, and a year is kept
 * until it is known.
 */
export function canonicalPeriodKey(
  param: string | null | undefined,
  availableYears: readonly number[] | null,
  currentYear = new Date().getFullYear(),
): string | null {
  const period = parsePeriodKey(param);
  if (!period || period.kind === "this-year") return null;
  if (period.kind === "year") {
    if (period.year === currentYear) return null;
    if (availableYears && !availableYears.includes(period.year)) return null;
  }
  return periodKey(period);
}

/** Short label for the period picker chips. */
export function periodLabel(p: Period): string {
  switch (p.kind) {
    case "all":
      return "All time";
    case "this-year":
      return "This year";
    case "year":
      return String(p.year);
    case "this-month":
      return "This month";
    case "last-30":
      return "Last 30 days";
  }
}

/** Fuller title for the hero, playlist names, and share images. */
export function periodTitle(p: Period): string {
  switch (p.kind) {
    case "this-year":
      return `This year · ${new Date().getFullYear()}`;
    case "this-month":
      return new Date().toLocaleDateString(undefined, {
        month: "long",
        year: "numeric",
      });
    default:
      return periodLabel(p);
  }
}

/**
 * API date range and activity bucket size for a period.
 *
 * The boundaries are built in UTC deliberately: the backend stores play
 * timestamps in UTC, so deriving them from local-time components would shift
 * every window by the viewer's offset and move plays between buckets.
 */
export function periodRange(p: Period): {
  from?: string;
  to?: string;
  bucket?: ReplayBucket;
} {
  const now = new Date();
  switch (p.kind) {
    case "all":
      return { bucket: "month" };
    case "this-year": {
      const from = new Date(Date.UTC(now.getFullYear(), 0, 1));
      const to = new Date(Date.UTC(now.getFullYear() + 1, 0, 1));
      return { from: from.toISOString(), to: to.toISOString(), bucket: "month" };
    }
    case "year": {
      const from = new Date(Date.UTC(p.year, 0, 1));
      const to = new Date(Date.UTC(p.year + 1, 0, 1));
      return { from: from.toISOString(), to: to.toISOString(), bucket: "month" };
    }
    case "this-month": {
      const from = new Date(Date.UTC(now.getFullYear(), now.getMonth(), 1));
      const to = new Date(Date.UTC(now.getFullYear(), now.getMonth() + 1, 1));
      return { from: from.toISOString(), to: to.toISOString(), bucket: "day" };
    }
    case "last-30": {
      const to = new Date();
      const from = new Date(to.getTime() - 30 * 24 * 60 * 60 * 1000);
      return { from: from.toISOString(), to: to.toISOString(), bucket: "day" };
    }
  }
}

/**
 * Picker options: the evergreen windows first, then any past years the
 * server has plays for, then "All time".
 */
export function buildPeriodOptions(availableYears: number[]): Period[] {
  const currentYear = new Date().getFullYear();
  const out: Period[] = [
    { kind: "this-year" },
    { kind: "last-30" },
    { kind: "this-month" },
  ];
  for (const y of availableYears) {
    if (y === currentYear) continue;
    out.push({ kind: "year", year: y });
  }
  out.push({ kind: "all" });
  return out;
}

/**
 * How verbosely to spell a listening total.
 *
 * The two clients disagreed here and the disagreement is legitimate rather
 * than accidental drift: the phone renders this inside narrow summary tiles
 * where "45m" fits and "45 min" wraps, while the web has room for the fuller
 * wording. Compound values ("2d 4h", "3h 12m") are identical either way — only
 * the single-unit tail differs.
 */
export type ListeningTimeStyle = "compact" | "verbose";

/** Listening total in ms -> "2d 4h" / "3h 12m" / "45m". */
export function formatListeningTime(
  ms: number,
  style: ListeningTimeStyle = "compact",
): string {
  const verbose = style === "verbose";
  if (ms <= 0) return verbose ? "0 min" : "0m";
  const totalMinutes = Math.floor(ms / 60_000);
  const days = Math.floor(totalMinutes / (60 * 24));
  const hours = Math.floor((totalMinutes - days * 60 * 24) / 60);
  const minutes = totalMinutes - days * 60 * 24 - hours * 60;
  if (days >= 1) {
    if (hours > 0) return `${days}d ${hours}h`;
    return verbose ? `${days} ${days === 1 ? "day" : "days"}` : `${days}d`;
  }
  if (hours >= 1) return minutes > 0 ? `${hours}h ${minutes}m` : `${hours}h`;
  return verbose ? `${minutes} min` : `${minutes}m`;
}
