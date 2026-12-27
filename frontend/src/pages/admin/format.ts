export function adminDateFormatter() {
  return new Intl.DateTimeFormat(undefined, {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

/** Reuse a formatter for long lists. Otherwise pick up the current time zone. */
export function formatDate(value?: string | null, formatter?: Intl.DateTimeFormat): string {
  if (!value) return "-";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "-" : (formatter ?? adminDateFormatter()).format(date);
}

/** Human scan cadence (e.g. "60 min", "1.5 hr") from a seconds interval. */
export function formatInterval(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return "-";
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `${minutes} min`;
  const hours = Math.round((minutes / 60) * 10) / 10;
  return `${hours} hr`;
}
