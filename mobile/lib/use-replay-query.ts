import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { api, periodRange, replayRequest, type Period } from "@music-library/core";
import { qk } from "./query-keys";
import { QUERY_STALE_TIME } from "./query-policy";

/** Home, Settings and Replay share a cache entry for each period and its dates. */
export function useReplayQuery(period: Period, today: string) {
  const request = useMemo(
    () => ({ ...replayRequest(period), asOf: today }),
    [period, today],
  );
  const query = useQuery({
    queryKey: qk.replay(request.cacheKey),
    queryFn: async ({ signal }) => {
      // The rolling window ends at fetch time, even on a same-day refresh.
      // Save its exact bounds with the answer for playlist and image actions.
      const range = period.kind === "last-30" ? periodRange(period) : request.range;
      const data = await api.getReplay(range, { signal });
      return { ...data, range };
    },
    staleTime: QUERY_STALE_TIME.replay,
  });
  // Persisted answers from earlier builds have no range.
  return { query, range: query.data?.range ?? request.range };
}
