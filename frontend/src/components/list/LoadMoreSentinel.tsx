import LoadingState from "../LoadingState";

export default function LoadMoreSentinel({
  innerRef,
  loadingMore,
  hasMore,
}: {
  innerRef: React.Ref<HTMLDivElement>;
  loadingMore: boolean;
  hasMore: boolean;
}) {
  return (
    <>
      {hasMore && <div ref={innerRef} aria-hidden="true" style={{ height: 1 }} />}
      {loadingMore && <LoadingState label="Loading more…" />}
    </>
  );
}
