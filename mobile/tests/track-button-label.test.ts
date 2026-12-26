import { describe, expect, it } from "vitest";
import { trackButtonLabel } from "../lib/track-button-label";

describe("trackButtonLabel", () => {
  it("names the track, with its artist when there is one", () => {
    expect(trackButtonLabel("Song", "Artist", null)).toBe("Song by Artist. Tap to open full player.");
    expect(trackButtonLabel("Song", "", null)).toBe("Song. Tap to open full player.");
  });

  it("ends a playback error with one full stop", () => {
    expect(trackButtonLabel("Song", "Artist", "Couldn't play this track.")).toBe(
      "Song. Couldn't play this track. Tap to open full player.",
    );
    expect(trackButtonLabel("Song", "Artist", "TIDAL refused to stream this track")).toBe(
      "Song. TIDAL refused to stream this track. Tap to open full player.",
    );
  });
});
