import { useEffect, useState } from "react";
import { api, errorMessage, type LastFMStatus } from "../api";

interface Options {
  enabled?: boolean;
  openAuthorization: (url: string) => Promise<unknown>;
  // Native browser sheets resolve when dismissed, so polling starts before
  // awaiting them. Desktop launchers can first confirm that opening succeeded.
  pendingBeforeOpen?: boolean;
}

export function useLastFMConnection({
  enabled = true,
  openAuthorization,
  pendingBeforeOpen = false,
}: Options) {
  const [status, setStatus] = useState<LastFMStatus | null>(null);
  const [attempt, setAttempt] = useState(0);
  const retry = () => {
    setError(null);
    setAttempt((n) => n + 1);
  };
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!enabled) return;
    let cancelled = false;
    void api.getLastFMStatus().then(
      (next) => {
        if (cancelled) return;
        setStatus(next);
        setError(null);
      },
      (err) => {
        if (cancelled) return;
        setStatus(null);
        setError(errorMessage(err, "Could not load Last.fm status."));
      },
    );
    return () => {
      cancelled = true;
    };
  }, [attempt, enabled]);

  useEffect(() => {
    if (!enabled || !status?.configured || status.connected || !status.pending)
      return;
    const controller = new AbortController();
    // Each new authorization wait owns a fresh error state.
    setError(null);
    void api.waitForLastFMAuthorization({ signal: controller.signal }).then(
      ({ username }) => {
        if (controller.signal.aborted) return;
        setStatus((current) => ({
          configured: current?.configured ?? true,
          connected: true,
          pending: false,
          username,
        }));
      },
      (err) => {
        // Only this effect's own abort is a cancellation. A poll request
        // that hit the transport deadline also rejects with an AbortError,
        // and swallowing that would leave the screen waiting forever.
        if (controller.signal.aborted) return;
        // Leave the waiting state, so connecting again starts a fresh poll.
        setStatus((current) =>
          current ? { ...current, pending: false } : current,
        );
        setError(
          errorMessage(err, "Could not complete Last.fm authorization."),
        );
      },
    );
    return () => controller.abort();
  }, [enabled, status?.configured, status?.connected, status?.pending]);

  const markPending = () =>
    setStatus((current) =>
      current ? { ...current, pending: true, last_error: undefined } : current,
    );

  const connect = async () => {
    setBusy(true);
    setError(null);
    try {
      const { authorization_url } = await api.connectLastFM();
      if (pendingBeforeOpen) markPending();
      await openAuthorization(authorization_url);
      if (!pendingBeforeOpen) markPending();
    } catch (err) {
      setError(errorMessage(err, "Could not connect Last.fm."));
    } finally {
      setBusy(false);
    }
  };

  const disconnect = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.disconnectLastFM();
      setStatus((current) => ({
        configured: current?.configured ?? true,
        connected: false,
        pending: false,
      }));
    } catch (err) {
      setError(errorMessage(err, "Could not disconnect Last.fm."));
    } finally {
      setBusy(false);
    }
  };

  return { status, busy, error, connect, disconnect, retry };
}

export type LastFMConnectionKind =
  | "failed"
  | "checking"
  | "unavailable"
  | "connected"
  | "pending"
  | "disconnected";

/**
 * Where the Last.fm connection stands, described for a settings row. The
 * hook's own error (a failed connect, say) wins over the server's last one.
 */
export function lastFMConnectionState(
  status: LastFMStatus | null,
  error?: string | null,
): { kind: LastFMConnectionKind; description: string; error: string | null } {
  const shownError = error || status?.last_error || null;
  if (!status) {
    if (shownError) return { kind: "failed", description: "Status unavailable.", error: shownError };
    return { kind: "checking", description: "Checking…", error: shownError };
  }
  if (!status.configured) {
    return {
      kind: "unavailable",
      description: "Not set up on this server.",
      error: shownError,
    };
  }
  if (status.connected) {
    return {
      kind: "connected",
      description: `Scrobbling as ${status.username || "your account"}.`,
      error: shownError,
    };
  }
  if (status.pending) {
    return {
      kind: "pending",
      description: "Waiting for you to approve Lumen on Last.fm.",
      error: shownError,
    };
  }
  return {
    kind: "disconnected",
    description: "Send what you play to your Last.fm profile.",
    error: shownError,
  };
}
