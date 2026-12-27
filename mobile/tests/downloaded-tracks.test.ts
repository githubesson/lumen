import { describe, expect, it, vi } from "vitest";
import type { TrackListItem } from "@music-library/core";
import type { DownloadRecord } from "../lib/downloads/download-store";
import { DownloadCatalog } from "../lib/downloads/download-catalog";
import { downloadedTracksSnapshot } from "../lib/downloads/downloaded-tracks";

// The selector only reads the store; keep its native modules out of the test.
vi.mock("../lib/downloads/download-store", () => ({ downloadStore: {} }));

function track(id: string): TrackListItem {
  return { id, title: id, duration_ms: 1 };
}

function record(
  trackId: string,
  downloadedAt: number,
  extra: Partial<DownloadRecord> = {},
): DownloadRecord {
  return {
    trackId,
    filename: `${trackId}.mp3`,
    size: 1_000,
    downloadedAt,
    owners: ["playlist:p"],
    track: track(trackId),
    ...extra,
  };
}

function fakeStore(records: DownloadRecord[]) {
  const catalog = new DownloadCatalog();
  catalog.restore(records);
  return { catalog };
}

describe("downloadedTracksSnapshot", () => {
  it("lists the newest download first, whatever order the index holds", () => {
    const { tracks, unlisted } = downloadedTracksSnapshot(fakeStore([
      record("middle", 2),
      record("old", 1),
      record("new", 3),
    ]));
    expect(tracks.map((t) => t.id)).toEqual(["new", "middle", "old"]);
    expect(unlisted).toBe(0);
  });

  it("counts the downloads with no snapshot to draw a row from", () => {
    const { tracks, unlisted } = downloadedTracksSnapshot(fakeStore([
      record("listed", 2),
      record("legacy", 3, { track: undefined }),
    ]));
    expect(tracks.map((t) => t.id)).toEqual(["listed"]);
    expect(unlisted).toBe(1);
  });

  it("is empty with no downloads", () => {
    expect(downloadedTracksSnapshot(fakeStore([]))).toEqual({ tracks: [], unlisted: 0 });
  });

  it("returns the same list until the store changes", () => {
    const store = fakeStore([record("a", 1)]);
    const iterate = vi.spyOn(store.catalog, "newestFirst");
    const first = downloadedTracksSnapshot(store);
    expect(downloadedTracksSnapshot(store)).toBe(first);
    expect(iterate).toHaveBeenCalledOnce();
  });

  it("recomputes when a download lands", () => {
    const store = fakeStore([record("a", 1)]);
    const before = downloadedTracksSnapshot(store);
    store.catalog.add(record("b", 2));
    const after = downloadedTracksSnapshot(store);
    expect(after).not.toBe(before);
    expect(after.tracks.map((t) => t.id)).toEqual(["b", "a"]);
  });
});
