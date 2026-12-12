import {
  addMusicRootInput,
  canManageMusicRoot,
  musicRootKey,
  musicRootName,
  rescanChangedLibrary,
  rescanProgress,
  rootRemovalChangedLibrary,
  watchRescan,
} from "@music-library/core/admin/music-roots";
import { FormEvent, useCallback, useEffect, useRef, useState } from "react";
import {
  RefreshCw as ArrowPathIcon,
  TriangleAlert as ExclamationTriangleIcon,
  FolderPlus as FolderPlusIcon,
  Trash2 as TrashIcon,
} from "lucide-react";
import {
  api,
  errorMessage,
  type IngestErrors,
  type MusicRoot,
  type MusicRootUsage,
  type RescanStatus,
} from "../../api";
import { Button } from "../../components/Button";
import { Field, TextInput } from "../../components/Field";
import { libraryChanged } from "../../lib/events";
import { fmtBytes } from "../../lib/format";
import { useApiResource } from "../../lib/useApiResource";
import { AdminSectionTitle } from "./AdminSectionTitle";
import { INGEST_ERRORS_ID, IngestErrorsList } from "./IngestErrorsList";
import { RemoveFolderDialog } from "./RemoveFolderDialog";

function Stat({
  label,
  value,
  onClick,
  title,
}: {
  label: string;
  value: number;
  /** Makes the number a link to more detail. */
  onClick?: () => void;
  title?: string;
}) {
  return (
    <div className="admin-stat">
      <span>{label}</span>
      <strong>
        {onClick ? (
          <button type="button" className="stat-link" onClick={onClick} title={title}
            aria-label={`${value} failed. Show files that failed to import`}>
            {value.toLocaleString()}
          </button>
        ) : value.toLocaleString()}
      </strong>
    </div>
  );
}


/** A bar where a number will be, while the server walks the folders. */
function Measuring() {
  return (
    <span
      className="skeleton-text"
      style={{ width: 48 }}
      aria-label="Measuring"
      role="img"
    />
  );
}

/**
 * Music roots management: add/pause/remove watched folders and drive the
 * full-library rescan with live progress.
 */
export function MusicRootsSection({
  roots,
  reloadRoots,
  onError,
}: {
  roots: MusicRoot[] | null;
  reloadRoots: () => Promise<void>;
  onError: (message: string) => void;
}) {
  const [path, setPath] = useState("");
  const [label, setLabel] = useState("");
  const [showForm, setShowForm] = useState(false);
  const [adding, setAdding] = useState(false);
  const [rescan, setRescan] = useState<RescanStatus | null>(null);
  // Whether a running scan is being followed. Polling gives up after a few
  // failed reads in a row, and the button stops saying "Scanning" with it.
  const [watching, setWatching] = useState(false);
  const watchRef = useRef<AbortController | null>(null);
  const mountedRef = useRef(false);

  // Sizes come from a walk of the folders on disk, so they load on their own
  // and the table shows up without waiting for them. The server caches the
  // walk for a few minutes; a finished rescan asks it to walk again.
  const refreshUsageRef = useRef(false);
  const {
    data: usage,
    error: usageError,
    reload: reloadUsage,
  } = useApiResource<MusicRootUsage>(
    (signal) => {
      const refresh = refreshUsageRef.current;
      refreshUsageRef.current = false;
      return api.musicRootUsage({ refresh }, { signal });
    },
    "Couldn't measure the folders.",
    { cacheKey: "admin:roots-usage" },
  );
  const usageByPath = new Map(usage?.roots.map((u) => [u.path, u]));

  const {
    data: ingestErrors,
    error: ingestErrorsError,
    reload: reloadErrors,
  } = useApiResource<IngestErrors>(
    (signal) => api.listIngestErrors({ signal }),
    "the request failed",
    { cacheKey: "admin:ingest-errors" },
  );
  const [showErrors, setShowErrors] = useState(false);
  const openErrors = () => {
    setShowErrors(true);
    // After the list is un-hidden, so there's something to scroll to.
    requestAnimationFrame(() => {
      document.getElementById(INGEST_ERRORS_ID)?.scrollIntoView({ block: "nearest" });
    });
  };

  // Stays set through the dialog's exit fade, so its text doesn't blank out.
  const [removeTarget, setRemoveTarget] = useState<MusicRoot | null>(null);
  const [removeOpen, setRemoveOpen] = useState(false);

  // Follows a scan known to be running until it finishes, reading every
  // second while the page is visible. Then the library, the folder sizes and
  // the import errors catch up with what it did.
  const watch = useCallback(async () => {
    // A rescan started just before leaving the page isn't followed.
    if (!mountedRef.current) return;
    watchRef.current?.abort();
    const controller = new AbortController();
    watchRef.current = controller;
    setWatching(true);
    const finished = await watchRescan({
      fetchStatus: (signal) => api.rescanStatus({ signal }),
      onStatus: setRescan,
      intervalMs: 1000,
      isPaused: () => document.hidden,
      signal: controller.signal,
    });
    if (controller.signal.aborted) return;
    watchRef.current = null;
    setWatching(false);
    if (!finished) {
      onError("Lost track of the rescan: the server stopped answering. It may still be running.");
      return;
    }
    if (rescanChangedLibrary(finished)) libraryChanged.emit();
    refreshUsageRef.current = true;
    void reloadUsage();
    void reloadErrors();
  }, [reloadUsage, reloadErrors, onError]);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      watchRef.current?.abort();
    };
  }, []);

  // An idle status still carries the last scan's counts, shown as such; only
  // a scan running now (another admin's, say) is followed.
  useEffect(() => {
    const controller = new AbortController();
    api.rescanStatus({ signal: controller.signal }).then(
      (status) => {
        // A rescan started meanwhile is followed already.
        if (watchRef.current) return;
        setRescan(status);
        if (status.running) void watch();
      },
      () => {},
    );
    return () => controller.abort();
  }, [watch]);

  const addInput = addMusicRootInput(path, label);
  const add = async (e: FormEvent) => {
    e.preventDefault();
    if (!addInput || adding) return;
    onError("");
    setAdding(true);
    try {
      await api.addMusicRoot(addInput);
      setPath("");
      setLabel("");
      setShowForm(false);
      await reloadRoots();
      void reloadUsage();
      // Import errors are listed for the folders being scanned, which just changed.
      void reloadErrors();
    } catch (err) {
      onError(errorMessage(err, "Failed to add root."));
    } finally {
      setAdding(false);
    }
  };

  const toggle = async (r: MusicRoot) => {
    onError("");
    try {
      await api.setMusicRootEnabled(r.id, !r.enabled);
      await reloadRoots();
      void reloadErrors();
    } catch (err) {
      onError(errorMessage(err, "Failed to update root."));
    }
  };

  const remove = (r: MusicRoot) => {
    onError("");
    setRemoveTarget(r);
    setRemoveOpen(true);
  };

  const onRemoved = async (result: { purged: boolean; deletedTracks: number }) => {
    setRemoveOpen(false);
    await reloadRoots();
    void reloadUsage();
    void reloadErrors();
    if (rootRemovalChangedLibrary(result)) libraryChanged.emit();
  };

  const startRescan = async () => {
    onError("");
    try {
      await api.startRescan();
    } catch (err) {
      onError(errorMessage(err, "Failed to start rescan."));
      return;
    }
    // Running until a status read says otherwise, which also counts a small
    // scan that finishes before any read sees it, so the sizes and errors
    // still refresh.
    setRescan({ running: true });
    await watch();
  };

  const progress = watching ? rescanProgress(rescan) : null;

  return (
    <>
      <section className="admin-folders" aria-labelledby="folder-title">
        <div className="admin-tools">
          <AdminSectionTitle id="folder-title">Music folders</AdminSectionTitle>
          <div className="admin-tools">
            <Button
              onClick={startRescan}
              disabled={progress !== null}
              leadingIcon={<ArrowPathIcon className="size-4" />}
            >
              {progress ? `Scanning ${progress.count}` : "Rescan all folders"}
            </Button>
            <Button
              variant={showForm ? "secondary" : "primary"}
              leadingIcon={showForm ? undefined : <FolderPlusIcon className="size-4" />}
              aria-expanded={showForm}
              aria-controls="add-root"
              disabled={adding}
              onClick={() => {
                if (showForm) {
                  setPath("");
                  setLabel("");
                }
                setShowForm(!showForm);
              }}
            >
              {showForm ? "Cancel" : "Add folder"}
            </Button>
          </div>
        </div>
        <p className="admin-hint">
          Lumen watches these folders for new music. Uploads go to the primary folder set by <code>MUSIC_PATH</code>.
        </p>
        <div id="add-root" hidden={!showForm}>
          <form onSubmit={add} className="surface admin-add-folder">
            <Field label="Server path">
              <TextInput
                name="path"
                value={path}
                onChange={(e) => setPath(e.target.value)}
                placeholder="Absolute path, e.g. /mnt/external/flac"
                required
              />
            </Field>
            <Field label="Label">
              <TextInput
                name="label"
                value={label}
                onChange={(e) => setLabel(e.target.value)}
                placeholder="Optional"
              />
            </Field>
            <Button type="submit" variant="primary" disabled={adding || !addInput}>
              {adding ? "Adding…" : "Add folder"}
            </Button>
          </form>
        </div>
        <table className="table table-static">
          <thead>
            <tr>
              <th>Folder</th>
              <th>Status</th>
              <th className="col-num">Files</th>
              <th className="col-num">Size</th>
              <th className="col-acts" />
            </tr>
          </thead>
          <tbody>
            {roots === null && (
              <tr>
                <td colSpan={5} className="mono" style={{ color: "var(--muted-foreground)" }}>
                  Loading…
                </td>
              </tr>
            )}
            {roots?.length === 0 && (
              <tr>
                <td colSpan={5} style={{ color: "var(--muted-foreground)" }}>
                  No folders yet. Choose Add folder to start watching one.
                </td>
              </tr>
            )}
            {roots?.map((r) => {
              const u = usageByPath.get(r.path);
              const measuring = !u && !usageError && r.exists;
              return (
                <tr key={musicRootKey(r)}>
                  <td>
                    <div className="track-title">{musicRootName(r)}</div>
                    <div className="track-sub font-mono" style={{ wordBreak: "break-all" }}>
                      {r.path}
                    </div>
                  </td>
                  <td data-label="Status">
                    <div className="row-name">
                      {r.exists && (r.primary || r.enabled) && (
                        <span className="admin-watching">Watching</span>
                      )}
                      {!r.primary && !r.enabled && <span className="badge">Paused</span>}
                      {!r.exists && (
                        <span className="row-warning" title="This directory does not exist on the server">
                          <ExclamationTriangleIcon className="size-3" aria-hidden="true" />
                          Missing
                        </span>
                      )}
                    </div>
                  </td>
                  <td className="col-num" data-label="Files">
                    {measuring ? <Measuring /> : u && r.exists ? u.files.toLocaleString() : "—"}
                  </td>
                  <td className="col-num" data-label="Size">
                    {measuring ? <Measuring /> : u && r.exists ? fmtBytes(u.bytes) : "—"}
                  </td>
                  <td className="col-acts">
                    {canManageMusicRoot(r) && (
                      <div className="admin-actions">
                        <Button
                          size="sm"
                          onClick={() => void toggle(r)}
                          aria-label={`${r.enabled ? "Pause" : "Resume"} ${r.path}`}
                          title={r.enabled ? "Pause watching" : "Resume watching"}
                        >
                          {r.enabled ? "Pause" : "Resume"}
                        </Button>
                        <button
                          type="button"
                          className="iconbtn iconbtn-danger"
                          onClick={() => remove(r)}
                          aria-label={`Remove ${r.path}`}
                          title="Remove folder"
                        >
                          <TrashIcon className="size-4" aria-hidden="true" />
                        </button>
                      </div>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
        {usageError && (
          <p style={{ fontSize: 12, color: "var(--muted-foreground)", margin: "8px 0 0" }}>
            {usageError}{" "}
            <button type="button" className="stat-link" onClick={() => void reloadUsage()}>
              Try again
            </button>
          </p>
        )}
        {/* Without this a failed load looks the same as having no failures. */}
        {ingestErrorsError && (
          <p style={{ fontSize: 12, color: "var(--muted-foreground)", margin: "8px 0 0" }}>
            Couldn&apos;t check for files that failed to import: {ingestErrorsError}{" "}
            <button type="button" className="stat-link" onClick={() => void reloadErrors()}>
              Try again
            </button>
          </p>
        )}
        {(ingestErrors?.total ?? 0) > 0 && (
          <div style={{ marginTop: 12 }}>
            <IngestErrorsList
              data={ingestErrors}
              open={showErrors}
              onOpenChange={setShowErrors}
            />
          </div>
        )}
      </section>

      {rescan && !rescan.running && ((rescan.processed ?? 0) > 0 || (rescan.pruned ?? 0) > 0) && (
        <section className="surface admin-scan">
          <AdminSectionTitle>Last scan</AdminSectionTitle>
          <div className="admin-stats">
            <Stat label="Processed" value={rescan.processed ?? 0} />
            <Stat label="Added" value={rescan.inserted ?? 0} />
            <Stat label="Duplicates" value={rescan.dedup ?? 0} />
            <Stat
              label="Failed"
              value={rescan.errored ?? 0}
              onClick={
                (rescan.errored ?? 0) > 0 && (ingestErrors?.total ?? 0) > 0
                  ? openErrors
                  : undefined
              }
              title="Show the files that failed"
            />
            <Stat label="Removed" value={rescan.pruned ?? 0} />
          </div>
        </section>
      )}

      <RemoveFolderDialog
        key={removeTarget?.id}
        root={removeTarget}
        open={removeOpen}
        onClose={() => setRemoveOpen(false)}
        onRemoved={onRemoved}
      />
    </>
  );
}
