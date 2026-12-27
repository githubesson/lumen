import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { exportTracksAsFiles } from "./download";
import { isLocalTrack } from "./track";
import { useKey } from "./keybindings";
import type { TrackListItem } from "../api";

interface UseTrackSelectionOptions<T> {
  items: T[];
  getId: (item: T) => string;
  /** Convert selected items into the queue/track shape needed for export. */
  toExportItems: (items: T[]) => TrackListItem[];
  /** Disable keyboard shortcuts (e.g. when a modal is open). */
  disabled?: boolean;
  /** Fetches the complete list while `items` is only the start of it, for Select all. */
  loadAll?: () => Promise<T[]>;
}

interface UseTrackSelectionResult<T> {
  selectionMode: boolean;
  setSelectionMode: (value: boolean) => void;
  selectedIds: Set<string>;
  selectedItems: T[];
  allSelected: boolean;
  someSelected: boolean;
  exporting: boolean;
  exportDisabledReason?: string;
  exportLabel?: string;
  exportNotice: string | null;
  toggleSelection: (item: T, index: number, range: boolean) => void;
  selectAll: () => void;
  clearSelection: () => void;
  exportSelected: () => Promise<void>;
}

/**
 * Shared selection controller for track tables. Manages selection mode,
 * individual/range selection, select-all, export lifecycle, and the
 * keyboard shortcuts used in TrackList and PlaylistDetail.
 */
export function useTrackSelection<T>({
  items,
  getId,
  toExportItems,
  disabled = false,
  loadAll,
}: UseTrackSelectionOptions<T>): UseTrackSelectionResult<T> {
  const [selectionMode, setSelectionMode] = useState(false);
  const [selectedIds, setSelectedIds] = useState<Set<string>>(new Set());
  const [exporting, setExporting] = useState(false);
  const [exportNotice, setExportNotice] = useState<string | null>(null);
  const lastSelectedIndexRef = useRef<number | null>(null);
  // The Select all waiting for the rest of the list, until the selection is
  // changed some other way.
  const selectingAllRef = useRef<object | null>(null);

  const itemIds = useMemo(
    () => new Set(items.map(getId)),
    [items, getId],
  );

  const selectedItems = useMemo(
    () => items.filter((item) => selectedIds.has(getId(item))),
    [items, selectedIds, getId],
  );

  const exportableItems = useMemo(
    () => toExportItems(selectedItems).filter(isLocalTrack),
    [selectedItems, toExportItems],
  );

  const exportCount = exportableItems.length;
  const exportLabel = exportCount > 0 && exportCount < selectedItems.length
    ? `Export ${exportCount} local file${exportCount === 1 ? "" : "s"}`
    : undefined;
  const allSelected = itemIds.size > 0 && selectedIds.size === itemIds.size && !loadAll;
  const someSelected = selectedIds.size > 0;

  // Drop selections that no longer exist in the current item list.
  useEffect(() => {
    // Selection is a local mirror constrained by the externally supplied rows.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setSelectedIds((prev) => {
      let changed = false;
      const next = new Set<string>();
      for (const id of prev) {
        if (itemIds.has(id)) {
          next.add(id);
        } else {
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  }, [itemIds]);

  useEffect(() => {
    if (selectedIds.size === 0) lastSelectedIndexRef.current = null;
  }, [selectedIds.size]);

  useKey(
    "v",
    (e) => {
      e.preventDefault();
      setSelectionMode((value) => !value);
      setExportNotice(null);
    },
    { id: "selection:toggle-mode", enabled: !disabled },
  );

  useKey(
    "esc",
    (e) => {
      e.preventDefault();
      selectingAllRef.current = null;
      setSelectionMode(false);
      setSelectedIds(new Set());
      setExportNotice(null);
    },
    {
      id: "selection:clear",
      enabled: selectionMode && !disabled,
      priority: 5,
    },
  );

  const selectEvery = useCallback(async () => {
    setExportNotice(null);
    if (!loadAll) {
      setSelectedIds(itemIds);
      return;
    }
    const request = (selectingAllRef.current = {});
    setExportNotice("Loading every track…");
    try {
      const all = await loadAll();
      if (selectingAllRef.current !== request) return;
      setSelectedIds(new Set(all.map(getId)));
      setExportNotice(null);
    } catch {
      if (selectingAllRef.current === request) setExportNotice("Could not load every track.");
    }
  }, [itemIds, getId, loadAll]);

  useKey(
    "mod+a",
    (e) => {
      e.preventDefault();
      void selectEvery();
    },
    {
      id: "selection:all",
      enabled: selectionMode && !disabled,
    },
  );

  const toggleSelection = useCallback(
    (item: T, index: number, range: boolean) => {
      selectingAllRef.current = null;
      setSelectionMode(true);
      setExportNotice(null);
      const anchor = lastSelectedIndexRef.current;
      setSelectedIds((prev) => {
        const next = new Set(prev);
        const id = getId(item);
        if (range && anchor !== null) {
          const from = Math.min(anchor, index);
          const to = Math.max(anchor, index);
          for (let pos = from; pos <= to; pos += 1) {
            const rangeItem = items[pos];
            if (rangeItem) next.add(getId(rangeItem));
          }
        } else if (next.has(id)) {
          next.delete(id);
        } else {
          next.add(id);
        }
        return next;
      });
      lastSelectedIndexRef.current = index;
    },
    [items, getId],
  );

  const selectAll = useCallback(() => {
    if (!allSelected) {
      setSelectionMode(true);
      void selectEvery();
      return;
    }
    setSelectedIds(new Set());
    setExportNotice(null);
  }, [allSelected, selectEvery]);

  const clearSelection = useCallback(() => {
    selectingAllRef.current = null;
    setSelectedIds(new Set());
    setExportNotice(null);
  }, []);

  const exportSelected = useCallback(async () => {
    if (exporting || exportableItems.length === 0) return;
    setExporting(true);
    setExportNotice(null);
    try {
      const result = await exportTracksAsFiles(exportableItems);
      if (result.canceled) {
        setExportNotice("Export canceled.");
        return;
      }
      const reason = result.errors[0] ? ` ${result.errors[0]}` : "";
      if (result.failed && !result.exported) {
        setExportNotice(`Export failed.${reason}`);
        return;
      }
      const action = result.usedFolderPicker ? "Exported" : "Export started for";
      const count = `${result.exported} file${result.exported === 1 ? "" : "s"}`;
      const suffix = result.failed ? `, ${result.failed} failed.${reason}` : ".";
      setExportNotice(`${action} ${count}${suffix}`);
    } catch (e) {
      setExportNotice((e as Error).message || "Export failed.");
    } finally {
      setExporting(false);
    }
  }, [exporting, exportableItems]);

  return {
    selectionMode,
    setSelectionMode,
    selectedIds,
    selectedItems,
    allSelected,
    someSelected,
    exporting,
    exportLabel,
    exportDisabledReason: exportCount ? undefined : "Selected streaming tracks cannot be exported as files.",
    exportNotice,
    toggleSelection,
    selectAll,
    clearSelection,
    exportSelected,
  };
}
