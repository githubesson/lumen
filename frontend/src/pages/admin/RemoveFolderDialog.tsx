import {
  musicRootName,
  musicRootRemoval,
} from "@music-library/core/admin/music-roots";
import type { MusicRoot } from "../../api";
import { Button } from "../../components/Button";
import DialogFooter from "../../components/DialogFooter";
import { DialogShell } from "../../components/DialogShell";

/**
 * Removing a folder asks one question: what happens to its tracks. It replaces
 * two confirm boxes where the second one's "Cancel" meant "remove the folder
 * but keep its tracks".
 */
export function RemoveFolderDialog({
  root,
  open,
  onClose,
  onRemove,
}: {
  root: MusicRoot | null;
  open: boolean;
  onClose: () => void;
  onRemove: (root: MusicRoot, purge: boolean) => void;
}) {
  const { canPurge, coveredBy } = musicRootRemoval(root ?? {});
  const name = root ? musicRootName(root) : "";
  return (
    <DialogShell
      open={open}
      title={`Remove ${name}?`}
      onClose={onClose}
      footer={
        <DialogFooter>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          {root && canPurge && (
            <Button onClick={() => onRemove(root, false)}>Keep tracks</Button>
          )}
          {root && (
            <Button variant="danger" onClick={() => onRemove(root, canPurge)}>
              {canPurge ? "Remove tracks" : "Remove folder"}
            </Button>
          )}
        </DialogFooter>
      }
    >
      <div
        className="overflow-y-auto px-4 py-4"
        style={{ display: "grid", gap: 10, fontSize: 14 }}
      >
        <p style={{ margin: 0 }}>
          Lumen stops watching{" "}
          <span className="font-mono" style={{ wordBreak: "break-all" }}>
            {root?.path}
          </span>{" "}
          as its own folder. Nothing on disk is deleted.
        </p>
        {coveredBy ? (
          <p style={{ margin: 0, color: "var(--muted-foreground)" }}>
            It&apos;s inside{" "}
            <span className="font-mono" style={{ wordBreak: "break-all" }}>
              {coveredBy}
            </span>
            , which is still watched, so its tracks stay in your library.
          </p>
        ) : (
          <p style={{ margin: 0, color: "var(--muted-foreground)" }}>
            Should its tracks leave your library too? Kept tracks stay in
            playlists and play history but won&apos;t play until you add the
            folder back.
          </p>
        )}
      </div>
    </DialogShell>
  );
}
