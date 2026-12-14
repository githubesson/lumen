import { useEffect, useMemo } from "react";
import { useIsFocused } from "expo-router";
import { hashKey, useQueryClient, type QueryKey } from "@tanstack/react-query";
import { useIsOffline } from "./offline-mode";

// React Query can ask for the interval several times per response. Count
// unchanged *responses*, so unrelated renders never stretch the interval.
export function makePollInterval() {
  let last: string | number | undefined;
  let previousUpdate = -1;
  let repeats = 0;
  return (base: number | false, status: string | number | undefined, updatedAt: number) => {
    if (!base) {
      previousUpdate = -1;
      repeats = 0;
      return false;
    }
    if (previousUpdate !== updatedAt || status !== last) {
      repeats = previousUpdate < 0 || last !== status ? 0 : repeats + 1;
      previousUpdate = updatedAt;
      last = status;
    }
    // A server-directed retry beyond a minute must never be brought forward.
    return Math.max(base, Math.min(60_000, base * (1 + Math.floor(repeats / 3))));
  };
}

function screenPoll(client: ReturnType<typeof useQueryClient>, hash: string) {
  let poll = makePollInterval();
  let interrupted = false;
  return {
    resume() {
      if (!interrupted) return;
      interrupted = false;
      poll = makePollInterval();
      const query = client.getQueryCache().get(hash);
      if (query?.isActive() && query.state.fetchStatus === "idle") {
        void client.refetchQueries({ queryKey: query.queryKey, exact: true });
      }
    },
    interval(active: boolean, base: number | false, status?: string | number) {
      if (!active) {
        interrupted = !!base;
        return false;
      }
      const updatedAt = client.getQueryCache().get(hash)?.state.dataUpdatedAt ?? 0;
      return poll(base, status, updatedAt);
    },
  };
}

export function useScreenPoll(key: QueryKey) {
  const focused = useIsFocused();
  const offline = useIsOffline();
  const client = useQueryClient();
  const hash = hashKey(key);
  const poll = useMemo(() => screenPoll(client, hash), [client, hash]);
  const active = focused && !offline;
  useEffect(() => {
    if (active) poll.resume();
  }, [active, poll]);
  return (base: number | false, status?: string | number) =>
    poll.interval(active, base, status);
}
