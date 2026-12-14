import type { DownloadRecord } from "./download-store";

/** Oldest first so ordinary completions append. On timestamp ties, scanning
 * backwards preserves the original stable (insertion) order. */
export class DownloadCatalog {
  private ordered: DownloadRecord[] = [];
  private removed = new Set<DownloadRecord>();
  private bytes = 0;
  private version = 0;
  private tracksVersion = 0;

  getVersion = () => this.version;
  getTracksVersion = () => this.tracksVersion;

  restore(records: Iterable<DownloadRecord>) {
    this.removed.clear();
    this.ordered = [...records].sort((a, b) => b.downloadedAt - a.downloadedAt).reverse();
    this.bytes = this.ordered.reduce((sum, item) => sum + validBytes(item), 0);
    this.changed();
  }

  add(record: DownloadRecord) {
    let at = this.ordered.length;
    while (at > 0 && this.ordered[at - 1].downloadedAt >= record.downloadedAt) at--;
    this.ordered.splice(at, 0, record);
    this.bytes += validBytes(record);
    this.changed();
  }

  remove(record: DownloadRecord) {
    // Removing a whole playlist must not shift the remaining array for every
    // record. Compact once after a batch, or when a quarter are tombstones.
    this.removed.add(record);
    if (this.removed.size * 4 >= this.ordered.length) this.compact();
    this.bytes -= validBytes(record);
    this.changed();
  }

  private compact() {
    this.ordered = this.ordered.filter((record) => !this.removed.has(record));
    this.removed.clear();
  }

  changed(artworkOnly = false) {
    this.version++;
    if (!artworkOnly) this.tracksVersion++;
  }

  get totalBytes() { return this.bytes; }

  get count() { return this.ordered.length - this.removed.size; }

  *newestFirst() {
    if (this.removed.size) this.compact();
    for (let i = this.ordered.length - 1; i >= 0; i--) yield this.ordered[i];
  }
}

function validBytes(record: DownloadRecord) {
  return Number.isFinite(record.size) && record.size > 0 ? record.size : 0;
}
