import { rescanChangedLibrary, watchRescan } from "@music-library/core/admin/music-roots";
import { useCallback, useEffect, useRef, useState } from "react";
import { api, errorMessage, type RescanStatus } from "../../api";
import { libraryChanged } from "../../lib/events";
import { useApiResource } from "../../lib/useApiResource";

/** Follow a running scan until it finishes or the user leaves Admin. */
export function useAdminRescan(active: boolean) {
  const [rescan, setRescan] = useState<RescanStatus | null>(null);
  const [starting, setStarting] = useState(false);
  const [watching, setWatching] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const clearError = useCallback(() => setError(null), []);
  const current = useRef<AbortController | null>(null);

  // The server caches measurements. Keep the refresh request pending if the
  // scan finishes on a different tab or a tab change aborts the measurement.
  const refreshUsage = useRef(false);
  const usage = useApiResource(
    async (signal) => {
      const refresh = refreshUsage.current;
      const result = await api.musicRootUsage({ refresh }, { signal });
      if (refresh && !signal.aborted) refreshUsage.current = false;
      return result;
    },
    "Couldn't measure the folders.",
    { cacheKey: "admin:roots-usage", enabled: active },
  );
  const errors = useApiResource(
    (signal) => api.listIngestErrors({ signal }),
    "the request failed",
    { cacheKey: "admin:ingest-errors", enabled: active },
  );
  const { reload: reloadUsage } = usage;
  const { reload: reloadErrors } = errors;

  const watch = useCallback(async (controller: AbortController) => {
    setWatching(true);
    setError(null);
    const finished = await watchRescan({
      fetchStatus: (signal) => api.rescanStatus({ signal }),
      onStatus: setRescan,
      intervalMs: 1000,
      isPaused: () => document.hidden,
      signal: controller.signal,
    });
    if (controller.signal.aborted) return;
    current.current = null;
    setWatching(false);
    if (!finished) {
      setError("Lost track of the rescan: the server stopped answering. It may still be running.");
      return;
    }
    if (rescanChangedLibrary(finished)) libraryChanged.emit();
    refreshUsage.current = true;
    void reloadUsage();
    void reloadErrors();
  }, [reloadUsage, reloadErrors]);

  useEffect(() => () => {
    current.current?.abort();
    current.current = null;
  }, []);

  // Discover scans started elsewhere. An idle status is just a summary and
  // must not trigger the completion work a second time.
  useEffect(() => {
    if (!active || current.current) return;
    const controller = new AbortController();
    current.current = controller;
    void api.rescanStatus({ signal: controller.signal }).then(
      (status) => {
        if (controller.signal.aborted) return;
        setError(null);
        setRescan(status);
        if (status.running) void watch(controller);
        else current.current = null;
      },
      () => {
        if (!controller.signal.aborted) current.current = null;
      },
    );
  }, [active, watch]);

  const start = async () => {
    if (starting || watching) return;
    current.current?.abort();
    const controller = new AbortController();
    current.current = controller;
    setStarting(true);
    setError(null);
    try {
      await api.startRescan();
    } catch (err) {
      if (controller.signal.aborted) return;
      current.current = null;
      setError(errorMessage(err, "Failed to start rescan."));
      return;
    } finally {
      if (!controller.signal.aborted) setStarting(false);
    }
    if (controller.signal.aborted) return;
    setRescan({ running: true });
    await watch(controller);
  };

  return { rescan, watching, starting, start, error, clearError, usage, errors };
}
