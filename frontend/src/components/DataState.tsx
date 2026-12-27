import type { ReactNode } from "react";
import ErrorBanner from "./ErrorBanner";
import LoadingState from "./LoadingState";

interface DataStateProps<T> {
  data: T | null;
  error?: string | null;
  empty: (data: T) => boolean;
  emptyState: ReactNode;
  children: (data: T) => ReactNode;
  style?: React.CSSProperties;
}

/** Keep existing data visible if a refresh fails. */
export default function DataState<T>({
  data,
  error,
  empty,
  emptyState,
  children,
  style,
}: DataStateProps<T>) {
  return (
    <div style={style}>
      {error && <ErrorBanner message={error} />}
      {data === null && !error && <LoadingState />}
      {data !== null && (empty(data) ? emptyState : children(data))}
    </div>
  );
}
