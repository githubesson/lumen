import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { downloadLiveActivity as activity } from "../lib/downloads/live-activity";

const mock = vi.hoisted(() => ({
  update: vi.fn(async () => {}),
  end: vi.fn(async () => {}),
  app: { currentState: "active" },
}));
vi.mock("react-native", () => ({ Platform: { OS: "ios" }, AppState: mock.app }));
vi.mock("expo-widgets", () => ({ after: (date: Date) => date }));
vi.mock("../widgets/download-live-activity", () => ({
  DownloadActivity: { start: () => mock, getInstances: () => [] },
}));

const tracks = Array.from({ length: 1_000 }, (_, i) => ({ id: String(i), title: "Song " + i, duration_ms: 5 }));

describe("download activity", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.clearAllMocks();
    mock.app.currentState = "active";
    activity.begin("Test", tracks);
  });

  afterEach(() => {
    activity.cancel();
    vi.useRealTimers();
  });

  it("merges foreground bursts, then delivers the final summary immediately", () => {
    for (const track of tracks) activity.noteDone(track.id);
    vi.advanceTimersByTime(2_000);
    expect(mock.update).not.toHaveBeenCalled();
    expect(mock.end).toHaveBeenCalledWith(expect.any(Date), expect.objectContaining({ completedTracks: 1000, phase: "done" }));
  });

  it("publishes the latest count and title, bypassing throttling for background wakes", () => {
    activity.noteDone("1");
    activity.noteProgress("2", 5, 10);
    vi.advanceTimersByTime(1_000);
    expect(mock.update).toHaveBeenCalledWith(expect.objectContaining({ completedTracks: 1, currentTrackTitle: "Song 2" }));
    activity.noteDone("2");
    mock.app.currentState = "background";
    activity.noteDone("3");
    activity.noteFailed("4");
    expect(mock.update).toHaveBeenCalledTimes(3);
    vi.advanceTimersByTime(1_000);
    expect(mock.update).toHaveBeenCalledTimes(3);
  });
});
