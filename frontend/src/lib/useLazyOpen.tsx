import { useCallback, useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { Button } from "../components/Button";
import { DialogShell } from "../components/DialogShell";
import { openWhenLoaded, type LazyChunk } from "./lazyChunk";

/** Keep one pending open per chunk and report failures only while requested. */
export function useLazyOpen() {
  const pending = useRef(new Map<LazyChunk<unknown>, () => boolean>());
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    const opens = pending.current;
    return () => opens.forEach((cancel) => cancel());
  }, []);
  const cancel = useCallback((chunk: LazyChunk<unknown>) => pending.current.get(chunk)?.(), []);
  const open = useCallback((chunk: LazyChunk<unknown>, commit: () => void) => {
    cancel(chunk);
    pending.current.set(chunk, openWhenLoaded(chunk, commit, () => setFailed(true)));
  }, [cancel]);

  const errorDialog = failed && createPortal(
    <DialogShell open title="Could not load this feature" onClose={() => setFailed(false)}>
      <div className="grid gap-4 p-4">
        <p>Check your connection and try again. Reload to get the latest version.</p>
        <Button className="justify-self-end" onClick={() => window.location.reload()}>Reload</Button>
      </div>
    </DialogShell>,
    document.body,
  );
  return { open, cancel, errorDialog };
}
