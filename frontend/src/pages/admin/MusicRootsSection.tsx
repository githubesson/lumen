import {
  addMusicRootInput,
  canManageMusicRoot,
  musicRootKey,
  musicRootName,
  rescanKeptLines,
  rescanProgress,
} from "@music-library/core/admin/music-roots";
import { FormEvent, useCallback, useState } from "react";
import {
  RefreshCw as ArrowPathIcon,
  TriangleAlert as ExclamationTriangleIcon,
  FolderPlus as FolderPlusIcon,
  Trash2 as TrashIcon,
} from "lucide-react";
import { api, errorMessage, type MusicRoot } from "../../api";
import { Button } from "../../components/Button";
import { Field, TextInput } from "../../components/Field";
import ErrorBanner from "../../components/ErrorBanner";
import { fmtBytes } from "../../lib/format";
import { useFolderRemovals } from "./useFolderRemovals";
import type { useAdminRescan } from "./useAdminRescan";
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
          <button
            type="button"
            className="stat-link"
            onClick={onClick}
            title={title}
            aria-label={[`${value.toLocaleString()} ${label.toLowerCase()}`, title].filter(Boolean).join(". ")}
          >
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
  loadingRoots,
  scan,
  reloadRoots,
  forgetRoot,
  onError,
}: {
  roots: MusicRoot[] | null;
  loadingRoots: boolean;
  scan: ReturnType<typeof useAdminRescan>;
  reloadRoots: () => Promise<void>;
  forgetRoot: (id: string) => void;
  onError: (message: string) => void;
}) {
  const [path, setPath] = useState("");
  const [label, setLabel] = useState("");
  const [showForm, setShowForm] = useState(false);
  const [adding, setAdding] = useState(false);
  const { rescan, watching, starting } = scan;
  const { data: usage, error: usageError, reload: reloadUsage } = scan.usage;
  const { data: ingestErrors, error: ingestErrorsError, reload: reloadErrors } = scan.errors;
  const usageByPath = new Map(usage?.roots.map((u) => [u.path, u]));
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

  const onRemoved = useCallback((id: string) => {
    forgetRoot(id);
    void reloadUsage();
    void reloadErrors();
    void reloadRoots();
  }, [forgetRoot, reloadRoots, reloadUsage, reloadErrors]);
  const { pending, start, notices } = useFolderRemovals(onRemoved);

  const progress = watching ? rescanProgress(rescan) : null;
  const keptLines = rescanKeptLines(rescan);

  return (
    <>
      <section className="admin-folders" aria-labelledby="folder-title">
        <div className="admin-tools">
          <AdminSectionTitle id="folder-title">Music folders</AdminSectionTitle>
          <div className="admin-tools">
            <Button
              onClick={() => {
                onError("");
                void scan.start();
              }}
              disabled={starting || progress !== null}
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
          Enabled folders are included in library scans. Uploads go to the primary folder set by <code>MUSIC_PATH</code>.
        </p>
        <div id="add-root" hidden={!showForm}>
          <form onSubmit={add} className="surface admin-add-folder">
            <Field label="Server path">
              <TextInput
                name="path"
                value={path}
                disabled={adding}
                onChange={(e) => setPath(e.target.value)}
                placeholder="Absolute path, e.g. /mnt/external/flac"
                required
              />
            </Field>
            <Field label="Label">
              <TextInput
                name="label"
                value={label}
                disabled={adding}
                onChange={(e) => setLabel(e.target.value)}
                placeholder="Optional"
              />
            </Field>
            <Button type="submit" variant="primary" disabled={adding || !addInput}>
              {adding ? "Adding…" : "Add folder"}
            </Button>
          </form>
        </div>
        {Array.from(notices, ([id, result]) => "error" in result ? (
          <ErrorBanner key={id} message={result.error} />
        ) : (
          <p key={id} role="status" className="admin-hint">Removed {result.removed} from watched folders.</p>
        ))}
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
            {roots === null && loadingRoots && (
              <tr>
                <td colSpan={5} className="mono" style={{ color: "var(--muted-foreground)" }}>
                  Loading…
                </td>
              </tr>
            )}
            {roots?.length === 0 && (
              <tr>
                <td colSpan={5} style={{ color: "var(--muted-foreground)" }}>
                  No folders yet. Choose Add folder to include one in your library.
                </td>
              </tr>
            )}
            {roots?.map((r) => {
              const removing = pending.has(r.id);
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
                    {removing ? <span role="status">Removing…</span> : (
                      <div className="row-name">
                        {r.exists && (r.primary || r.enabled) && (
                          <span className="admin-enabled">Enabled</span>
                        )}
                        {!r.primary && !r.enabled && <span className="badge">Paused</span>}
                        {!r.exists && (
                          <span className="row-warning" title="This directory does not exist on the server">
                            <ExclamationTriangleIcon className="size-3" aria-hidden="true" />
                            Missing
                          </span>
                        )}
                      </div>
                    )}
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
                          disabled={removing}
                          onClick={() => void toggle(r)}
                          aria-label={`${r.enabled ? "Pause" : "Resume"} ${r.path}`}
                          title={r.enabled ? "Pause folder scans" : "Resume folder scans"}
                        >
                          {r.enabled ? "Pause" : "Resume"}
                        </Button>
                        <button
                          type="button"
                          className="iconbtn iconbtn-danger"
                          disabled={removing}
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
        {ingestErrors && ingestErrors.total > 0 && (
          <div style={{ marginTop: 12 }}>
            <IngestErrorsList
              data={ingestErrors}
              open={showErrors}
              onOpenChange={setShowErrors}
            />
          </div>
        )}
      </section>

      {rescan && !rescan.running && ((rescan.processed ?? 0) > 0 || (rescan.pruned ?? 0) > 0 || keptLines.length > 0) && (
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
          {keptLines.map((line) => (
            <p key={line} className="admin-hint" style={{ overflowWrap: "anywhere" }}>
              {line}
            </p>
          ))}
        </section>
      )}

      <RemoveFolderDialog
        key={removeTarget?.id}
        root={removeTarget}
        open={removeOpen}
        onClose={() => setRemoveOpen(false)}
        onRemove={(root, purge) => {
          setRemoveOpen(false);
          start(root, purge);
        }}
      />
    </>
  );
}
