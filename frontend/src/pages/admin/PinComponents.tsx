import { ReactNode } from "react";
import {
  RefreshCw as ArrowPathIcon,
  History as HistoryIcon,
  Pause as PauseIcon,
  Play as PlayIcon,
  Trash2 as TrashIcon,
} from "lucide-react";
import { isValidPinID } from "../../api";
import { Button } from "../../components/Button";
import ErrorBanner from "../../components/ErrorBanner";
import { AdminSectionTitle } from "./AdminSectionTitle";
import { formatDate, formatInterval } from "./format";
import {
  downloadCounts,
  type DownloadLike,
  type PinLike,
  type PinManager,
} from "./usePinManager";

/**
 * Per-pin status cell: a badge only when paused, then the missing id, last
 * error or download counts.
 */
function PinStatusCell({
  pin,
  hasPinID,
  counts,
}: {
  pin: PinLike;
  hasPinID: boolean;
  counts: string | null;
}) {
  return (
    <div style={{ display: "grid", gap: 4, justifyItems: "start" }}>
      {!pin.enabled && <span className="badge">paused</span>}
      {!hasPinID ? (
        <span style={{ color: "var(--destructive)", fontSize: 12 }}>
          missing pin id
        </span>
      ) : pin.last_error ? (
        <span style={{ color: "var(--destructive)", fontSize: 12 }}>
          {pin.last_error}
        </span>
      ) : counts ? (
        <span
          className="mono"
          style={{ color: "var(--muted-foreground)", fontSize: 12 }}
        >
          {counts}
        </span>
      ) : pin.enabled && pin.root_exists ? (
        <span>Scheduled</span>
      ) : null}
    </div>
  );
}

/** Scan / Pause-Resume / History / Remove, as quiet icon buttons. */
function PinActions<Pin extends PinLike, Download extends DownloadLike>({
  pin,
  pinID,
  name,
  hasPinID,
  busy,
  manager,
}: {
  pin: Pin;
  pinID: string;
  /** What the row is called, for the buttons' accessible names. */
  name: string;
  hasPinID: boolean;
  busy: boolean;
  manager: PinManager<Pin, Download>;
}) {
  const historyOpen = hasPinID && manager.historyPinID === pinID;
  return (
    <div className="admin-actions">
      <button
        type="button"
        className="iconbtn"
        onClick={() => manager.scanPin(pin)}
        disabled={busy || !hasPinID || !pin.root_exists}
        aria-label={`Scan ${name} now`}
        title={pin.root_exists ? "Scan now" : "The source folder is missing"}
      >
        <ArrowPathIcon className="size-4" aria-hidden="true" />
      </button>
      <button
        type="button"
        className="iconbtn"
        onClick={() => manager.togglePin(pin)}
        disabled={busy || !hasPinID}
        aria-label={`${pin.enabled ? "Pause" : "Resume"} ${name}`}
        title={pin.enabled ? "Pause scheduled scans" : "Resume scheduled scans"}
      >
        {pin.enabled ? (
          <PauseIcon className="size-4" aria-hidden="true" />
        ) : (
          <PlayIcon className="size-4" aria-hidden="true" />
        )}
      </button>
      <button
        type="button"
        className={"iconbtn" + (historyOpen ? " active" : "")}
        onClick={() => manager.toggleHistory(pinID)}
        disabled={busy || !hasPinID}
        aria-label={`Download history for ${name}`}
        aria-pressed={historyOpen}
        title="Download history"
      >
        <HistoryIcon className="size-4" aria-hidden="true" />
      </button>
      <button
        type="button"
        className="iconbtn iconbtn-danger"
        onClick={() => manager.removePin(pin)}
        disabled={busy || !hasPinID}
        aria-label={`Remove ${name}`}
        title="Remove"
      >
        <TrashIcon className="size-4" aria-hidden="true" />
      </button>
    </div>
  );
}

export function PinTable<Pin extends PinLike, Download extends DownloadLike>({
  manager,
  emptyLabel,
  nameHeader,
  rowKey,
  rowName,
  renderName,
}: {
  manager: PinManager<Pin, Download>;
  emptyLabel: string;
  nameHeader: string;
  rowKey: (pin: Pin) => string;
  /** The row's display name, reused in its buttons' accessible names. */
  rowName: (pin: Pin) => string;
  renderName: (pin: Pin) => ReactNode;
}) {
  const { pins, busyPins, downloadsByPin } = manager;
  return (
    <table className="table table-static admin-pins">
      <thead>
        <tr>
          <th>{nameHeader}</th>
          <th>Destination</th>
          <th>Schedule</th>
          <th>Last scan</th>
          <th>Status</th>
          <th className="col-acts" />
        </tr>
      </thead>
      <tbody>
        {manager.loadError && (
          <tr>
            <td colSpan={6}>
              <ErrorBanner message={manager.loadError} onRetry={manager.reload} />
            </td>
          </tr>
        )}
        {pins === null && manager.loading && (
          <tr>
            <td colSpan={6} className="mono" style={{ color: "var(--muted-foreground)" }}>
              Loading...
            </td>
          </tr>
        )}
        {pins?.length === 0 && (
          <tr>
            <td colSpan={6} style={{ color: "var(--muted-foreground)" }}>
              {emptyLabel}
            </td>
          </tr>
        )}
        {pins?.map((pin) => {
          const pinID = pin.id?.trim() ?? "";
          const hasPinID = isValidPinID(pinID);
          const busy = hasPinID && busyPins.has(pinID);
          const counts = hasPinID
            ? downloadCounts(downloadsByPin[pinID])
            : null;
          return (
            <tr key={rowKey(pin)}>
              <td>{renderName(pin)}</td>
              <PinDestinationCell path={pin.destination_path} rootExists={pin.root_exists} />
              <td data-label="Schedule" className="mono">{formatInterval(pin.scan_interval_seconds)}</td>
              <td data-label="Last scan" className="mono">{formatDate(pin.last_scan_at)}</td>
              <td data-label="Status">
                <PinStatusCell pin={pin} hasPinID={hasPinID} counts={counts} />
              </td>
              <td className="col-acts">
                <PinActions
                  pin={pin}
                  pinID={pinID}
                  name={rowName(pin)}
                  hasPinID={hasPinID}
                  busy={busy}
                  manager={manager}
                />
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

export function DownloadHistoryTable<Pin extends PinLike, Download extends DownloadLike & {
  error?: string;
  file_path?: string;
  updated_at: string;
  source_url?: string;
  source_path?: string;
}>({
  manager,
  title,
  sourceField,
}: {
  manager: PinManager<Pin, Download>;
  title: (pin: Pin | undefined) => string;
  sourceField: "source_url" | "source_path";
}) {
  const { historyPinID, pins, downloadsByPin, loadDownloads, historyError } = manager;
  if (!historyPinID) return null;
  const pin = pins?.find((pin) => pin.id === historyPinID);
  const rows = downloadsByPin[historyPinID];
  return (
    <section className="surface" style={{ padding: 16 }}>
      <div
        style={{
          display: "flex",
          justifyContent: "space-between",
          gap: 12,
          alignItems: "center",
          marginBottom: 10,
        }}
      >
        <div>
          <AdminSectionTitle as="div">Recent downloads</AdminSectionTitle>
          <div style={{ fontSize: 14, color: "var(--muted-foreground)" }}>{title(pin)}</div>
        </div>
        <Button
          size="sm"
          onClick={() => loadDownloads(historyPinID)}
          leadingIcon={<ArrowPathIcon className="size-3.5" />}
        >
          Refresh
        </Button>
      </div>
      {historyError && <ErrorBanner message={historyError} />}
      <table className="table table-static">
        <thead>
          <tr>
            <th>Status</th>
            <th>File</th>
            <th>Source</th>
            <th>Updated</th>
          </tr>
        </thead>
        <tbody>
          {!rows && !historyError && (
            <tr>
              <td colSpan={4} className="mono" style={{ color: "var(--muted-foreground)" }}>
                Loading...
              </td>
            </tr>
          )}
          {rows?.length === 0 && (
            <tr>
              <td colSpan={4} style={{ color: "var(--muted-foreground)" }}>
                No download records yet.
              </td>
            </tr>
          )}
          {rows?.map((row) => (
            <tr key={row.id}>
              <td>
                <span
                  className={
                    "badge" +
                    (row.status === "downloaded" || row.status === "existing"
                      ? " badge-accent"
                      : "")
                  }
                >
                  {row.status}
                </span>
                {row.error && (
                  <div
                    style={{
                      color: "var(--destructive)",
                      fontSize: 12,
                      marginTop: 4,
                    }}
                  >
                    {row.error}
                  </div>
                )}
              </td>
              <td data-label="File" className="font-mono" style={{ wordBreak: "break-all" }}>
                {row.file_path || "-"}
              </td>
              <td data-label="Source" className="font-mono" style={{ wordBreak: "break-all" }}>
                {row[sourceField]}
              </td>
              <td data-label="Updated" className="mono">{formatDate(row.updated_at)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  );
}

function PinDestinationCell({ path, rootExists }: { path: string; rootExists: boolean }) {
  return (
    <td data-label="Destination" className="font-mono" style={{ wordBreak: "break-all" }}>
      <div>
        {path}
        {!rootExists && (
          <span title="The pinned source root does not exist on the server"
            style={{ marginLeft: 8, color: "var(--warning)", fontSize: 12 }}>
            missing
          </span>
        )}
      </div>
    </td>
  );
}
