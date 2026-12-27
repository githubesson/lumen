import { useCallback, useEffect, useRef, useState } from "react";
import { Trash2 as TrashIcon } from "lucide-react";
import { errorMessage, isValidPinID } from "../../api";
import { useConfirm, type ConfirmSubject } from "../../context/Confirm";
import { libraryChanged } from "../../lib/events";
import { useApiResource } from "../../lib/useApiResource";

export interface PinLike {
  id: string;
  enabled: boolean;
  root_exists: boolean;
  destination_path: string;
  scan_interval_seconds: number;
  last_scan_at?: string | null;
  last_error?: string;
}

/** Minimal shape every download row shares. */
export interface DownloadLike {
  id: number;
  status: "downloaded" | "existing" | "skipped" | "failed";
}

export interface PinManagerConfig<Pin extends PinLike, Download extends DownloadLike> {
  list: () => Promise<Pin[]>;
  update: (id: string, patch: { enabled: boolean }) => Promise<unknown>;
  remove: (id: string) => Promise<unknown>;
  scan: (id: string) => Promise<unknown>;
  /** Fetch recent downloads for a pin. */
  listDownloads: (id: string, limit: number) => Promise<Download[]>;
  /** Human label for this source, used in error copy ("Tracker" / "Filen share"). */
  kind: string;
  /** The pin, as the confirmation before removing it shows it. */
  subject: (pin: Pin) => ConfirmSubject;
  /** Report errors to the shared section error banner (empty string clears). */
  onError: (message: string) => void;
}

export interface PinManager<Pin extends PinLike, Download extends DownloadLike> {
  pins: Pin[] | null;
  loading: boolean;
  loadError: string | null;
  busyPins: Set<string>;
  historyPinID: string | null;
  historyError: string | null;
  downloadsByPin: Record<string, Download[]>;
  reload: () => Promise<void>;
  togglePin: (pin: Pin) => void;
  removePin: (pin: Pin) => void;
  scanPin: (pin: Pin) => void;
  toggleHistory: (pinID: string) => void;
  loadDownloads: (pinID: string) => void;
}

const missingIDMessage = (kind: string) =>
  `This ${kind} is missing its pin id. Refresh sources or restart the backend.`;

/** Manage scans, per-pin actions, and recent downloads for one import source. */
export function usePinManager<Pin extends PinLike, Download extends DownloadLike>(
  config: PinManagerConfig<Pin, Download>,
): PinManager<Pin, Download> {
  const confirm = useConfirm();
  const { data: pins, error: loadError, loading, reload, update } = useApiResource(
    () => config.list(),
    `Failed to load ${config.kind}s.`,
  );
  const [busyPins, setBusyPins] = useState<Set<string>>(() => new Set());
  const [selectedID, setSelectedID] = useState<string | null>(null);
  const historyPinID = pins?.some((pin) => pin.id === selectedID) ? selectedID : null;
  const [downloadsByPin, setDownloadsByPin] = useState<Record<string, Download[]>>(
    {},
  );
  const [downloadErrors, setDownloadErrors] = useState<Record<string, string | null>>({});
  const downloadRequests = useRef(new Map<string, symbol>());

  // Always read the latest config (parent re-creates it each render). Written
  // from an effect, not during render: a render React throws away must not
  // mutate a ref. Every reader below runs from a callback or effect.
  const cfg = useRef(config);
  useEffect(() => {
    cfg.current = config;
  }, [config]);

  // Cancel follow-up requests on unmount or before rescheduling a scan.
  const scanTimersRef = useRef<Map<string, number[]>>(new Map());

  const clearScanTimers = useCallback((id?: string) => {
    const timers = scanTimersRef.current;
    if (id === undefined) {
      timers.forEach((ids) => ids.forEach((t) => window.clearTimeout(t)));
      timers.clear();
      return;
    }
    timers.get(id)?.forEach((t) => window.clearTimeout(t));
    timers.delete(id);
  }, []);

  const mounted = useRef(false);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      clearScanTimers();
    };
  }, [clearScanTimers]);

  const loadDownloads = useCallback(async (pinID: string) => {
    const id = pinID.trim();
    if (!isValidPinID(id)) {
      cfg.current.onError(missingIDMessage(cfg.current.kind));
      return;
    }
    // Scan timers and manual refreshes can race, independently for each pin.
    const request = Symbol();
    downloadRequests.current.set(id, request);
    setDownloadErrors((current) => current[id] ? { ...current, [id]: null } : current);
    try {
      const rows = await cfg.current.listDownloads(id, 80);
      if (downloadRequests.current.get(id) !== request) return;
      setDownloadsByPin((current) => ({ ...current, [id]: rows }));
    } catch (err) {
      if (downloadRequests.current.get(id) !== request) return;
      const error = errorMessage(err, `Failed to load ${cfg.current.kind} downloads.`);
      setDownloadErrors((current) => ({ ...current, [id]: error }));
    }
  }, []);

  const withBusy = useCallback(async (id: string, fn: () => Promise<void>) => {
    setBusyPins((current) => new Set(current).add(id));
    cfg.current.onError("");
    try {
      await fn();
    } catch (err) {
      cfg.current.onError(errorMessage(err, `${cfg.current.kind} update failed.`));
    } finally {
      setBusyPins((current) => {
        const next = new Set(current);
        next.delete(id);
        return next;
      });
    }
  }, []);

  const requireID = useCallback((pin: Pin): string | null => {
    const id = pin.id?.trim() ?? "";
    if (isValidPinID(id)) return id;
    cfg.current.onError(missingIDMessage(cfg.current.kind));
    return null;
  }, []);

  const togglePin = useCallback(
    (pin: Pin) => {
      const id = requireID(pin);
      if (!id) return;
      void withBusy(id, async () => {
        await cfg.current.update(id, { enabled: !pin.enabled });
        await reload();
      });
    },
    [requireID, withBusy, reload],
  );

  const removePin = useCallback(
    (pin: Pin) => {
      const id = requireID(pin);
      if (!id) return;
      void confirm({
        title: `Remove this ${cfg.current.kind}?`,
        message: "It stops being scanned. Files it downloaded stay on disk and in the library.",
        subject: cfg.current.subject(pin),
        confirmLabel: "Remove",
        confirmIcon: TrashIcon,
      }).then((confirmed) => {
        if (!confirmed) return;
        return withBusy(id, async () => {
          await cfg.current.remove(id);
          clearScanTimers(id);
          downloadRequests.current.delete(id);
          update((current) => current?.filter((row) => row.id !== id) ?? null);
          await reload();
        });
      });
    },
    [requireID, confirm, withBusy, reload, clearScanTimers, update],
  );

  const scanPin = useCallback(
    (pin: Pin) => {
      const id = requireID(pin);
      if (!id) return;
      void withBusy(id, async () => {
        await cfg.current.scan(id);
        if (!mounted.current) return;
        await reload();
        if (!mounted.current) return;
        // The backend scans asynchronously; poll a couple of times so the row
        // and download history catch up once files land. Timers are tracked so
        // they're cancelled on unmount or if the pin is removed/re-scanned.
        clearScanTimers(id);
        const refetch = () => {
          void reload();
          void loadDownloads(id);
          libraryChanged.emit();
        };
        scanTimersRef.current.set(id, [
          window.setTimeout(refetch, 2500),
          window.setTimeout(refetch, 8000),
        ]);
      });
    },
    [requireID, withBusy, reload, loadDownloads, clearScanTimers],
  );

  const toggleHistory = useCallback(
    (pinID: string) => {
      const id = pinID.trim();
      if (!isValidPinID(id)) {
        cfg.current.onError(missingIDMessage(cfg.current.kind));
        return;
      }
      const opening = historyPinID !== id;
      setSelectedID(opening ? id : null);
      if (opening && !downloadsByPin[id]) void loadDownloads(id);
    },
    [historyPinID, downloadsByPin, loadDownloads],
  );

  return {
    pins,
    loadError,
    loading,
    busyPins,
    historyPinID,
    historyError: historyPinID ? downloadErrors[historyPinID] ?? null : null,
    downloadsByPin,
    reload,
    togglePin,
    removePin,
    scanPin,
    toggleHistory,
    loadDownloads,
  };
}

/** Summarise download statuses for the per-pin status cell. */
export function downloadCounts(rows?: DownloadLike[]): string | null {
  if (!rows?.length) return null;
  const counts = rows.reduce(
    (acc, row) => {
      acc[row.status] += 1;
      return acc;
    },
    { downloaded: 0, existing: 0, skipped: 0, failed: 0 },
  );
  const parts = [
    counts.downloaded ? `${counts.downloaded} new` : "",
    counts.existing ? `${counts.existing} existing` : "",
    counts.failed ? `${counts.failed} failed` : "",
    counts.skipped ? `${counts.skipped} skipped` : "",
  ].filter(Boolean);
  return parts.join(" / ") || null;
}
