import AsyncStorage from "@react-native-async-storage/async-storage";
import { Directory, File } from "expo-file-system";
import { writeAsStringAsync } from "expo-file-system/legacy";
import type { TrackListItem } from "@music-library/core";
import { describeError, diagnosticsLog } from "../diagnostics/log";
import type { DownloadRecord } from "./download-store";

const INDEX = "index.v3.jsonl";
const BACKUP = INDEX + ".previous";
const MIN_COMPACTION_ROWS = 256;
let stageId = 0;

/** One replacement per changed id. An empty owner list is an explicit
 * cancellation, distinct from a missing entry when reattaching a native task. */
type Change = [string, DownloadRecord] | [string, null, string[], TrackListItem?] | [string, null];
export type RestoredIndex = {
  records: Map<string, DownloadRecord>;
  pending: Map<string, string[]>;
  queued: Map<string, TrackListItem>;
  needsCheckpoint?: boolean;
};

function validChange(item: unknown): item is Change {
  if (!Array.isArray(item)) return false;
  const [id, record, owners, track] = item;
  if (typeof id !== "string" || !id) return false;
  if (record !== null) return record?.trackId === id && typeof record.filename === "string";
  return (owners === undefined || (Array.isArray(owners) && owners.every((owner) => typeof owner === "string"))) &&
    (track === undefined || track?.id === id);
}

function apply(index: RestoredIndex, [id, record, owners, track]: Change) {
  if (record) index.records.set(id, record);
  else index.records.delete(id);
  if (owners) index.pending.set(id, owners);
  else index.pending.delete(id);
  if (track?.id === id) index.queued.set(id, track);
  else index.queued.delete(id);
}

/** Account-local journal. Each newline commits a whole owner/record change.
 * A staged compaction becomes authoritative only after its rename succeeds.
 * Before that, a crash leaves either the old file or its backup intact. */
export class DownloadIndex {
  private journal?: File;
  private recoveredBackup = false;
  private sinceCheckpoint = 0;
  private legacyKey?: string;
  private dirty = new Set<string>();

  mark(trackId: string) {
    this.dirty.add(trackId);
  }

  async load(dir: Directory, legacyKey: string): Promise<RestoredIndex> {
    const index: RestoredIndex = { records: new Map(), pending: new Map(), queued: new Map() };
    const file = new File(dir, INDEX);
    const previous = new File(dir, BACKUP);
    if (!file.exists && !previous.exists) {
      // Keep the v2 snapshot untouched until the first committed checkpoint.
      const raw = await AsyncStorage.getItem(legacyKey);
      if (raw !== null) {
        this.legacyKey = legacyKey;
        let legacy: { records?: DownloadRecord[]; pendingOwners?: [string, string[]][] };
        try {
          legacy = JSON.parse(raw);
        } catch (error) {
          // A malformed legacy value cannot be recovered. A native read error,
          // on the other hand, propagates above and disables all writes.
          diagnosticsLog.append({
            scope: "store", level: "error", event: "index-corrupt",
            message: `Discarding an unparseable download index: ${describeError(error)}`,
          });
          return index;
        }
        for (const record of legacy.records ?? []) {
          if (record?.trackId) index.records.set(record.trackId, record);
        }
        index.pending = new Map(legacy.pendingOwners);
      }
      return index;
    }

    const current = file.exists;
    const replay = async (source: File, backup?: File) => {
      // I/O failures must propagate. Only repair files we actually read.
      const lines = (await source.text()).split("\n");
      const torn = lines.pop();
      if (torn) index.needsCheckpoint = true;
      for (let i = 0; i < Math.max(1, lines.length); i++) {
        try {
          const changes: unknown = JSON.parse(lines[i]);
          if (!Array.isArray(changes) || !changes.every(validChange)) throw new Error("Invalid download changes");
          for (const change of changes) apply(index, change);
          if (i > 0) this.sinceCheckpoint += changes.length;
        } catch (error) {
          // Each later change is a complete replacement for its track, so
          // retain those too. A damaged checkpoint can use the last backup.
          index.needsCheckpoint = true;
          diagnosticsLog.append({
            scope: "store", level: "error", event: "index-corrupt",
            message: `Skipping damaged download journal line ${i + 1}: ${describeError(error)}`,
          });
          if (i === 0 && backup?.exists) {
            await replay(backup);
            this.recoveredBackup = true;
          }
        }
        if (i % 128 === 127) await yieldToUI();
      }
    };
    if (current) await replay(file, previous);
    else await replay(previous);
    if (current && !index.needsCheckpoint) this.journal = file;
    return index;
  }

  async save(
    dir: Directory,
    records: Map<string, DownloadRecord>,
    pending: Map<string, Set<string>>,
    queued: Map<string, TrackListItem>,
    enabled: () => boolean,
  ): Promise<void> {
    const ids = this.dirty;
    this.dirty = new Set();
    const change = (id: string): Change => {
      const record = records.get(id);
      if (record) return [id, record];
      const owners = pending.get(id);
      const track = queued.get(id);
      if (!owners) return [id, null];
      return track ? [id, null, [...owners], track] : [id, null, [...owners]];
    };
    try {
      if (this.journal && this.sinceCheckpoint < Math.max(MIN_COMPACTION_ROWS, records.size + pending.size)) {
        if (ids.size) {
          this.journal.write(JSON.stringify([...ids].map(change)) + "\n", { append: true });
          this.sinceCheckpoint += ids.size;
        }
        return;
      }

      if (!dir.exists) dir.create({ intermediates: true, idempotent: true });
      const stage = new File(dir, INDEX + ".tmp-" + ++stageId);
      const data = [...new Set([...records.keys(), ...pending.keys()])].map(change);
      await writeAsStringAsync(stage.uri, JSON.stringify(data) + "\n");
      if (!enabled()) {
        stage.delete();
        return;
      }
      const current = new File(dir, INDEX);
      const previous = new File(dir, BACKUP);
      if (current.exists && this.recoveredBackup) {
        // Keep the readable backup until the replacement checkpoint lands.
        current.delete();
      } else if (current.exists) {
        if (previous.exists) previous.delete();
        current.moveSync(previous);
      }
      stage.moveSync(new File(dir, INDEX));
      this.recoveredBackup = false;
      this.journal = new File(dir, INDEX);
      this.sinceCheckpoint = 0;
      // The rename already committed the checkpoint. A stale backup is safe
      // to leave behind and must not hold up background acknowledgements.
      try {
        if (previous.exists) previous.delete();
      } catch {
        // The next compaction will retry removal before rotating.
      }
      if (this.legacyKey) {
        void AsyncStorage.removeItem(this.legacyKey).catch(() => {});
        this.legacyKey = undefined;
      }
    } catch (error) {
      // A partial append must never be followed by another append.
      this.journal = undefined;
      throw error;
    }
  }
}

export function yieldToUI() {
  return new Promise<void>((resolve) => setTimeout(resolve, 0));
}
