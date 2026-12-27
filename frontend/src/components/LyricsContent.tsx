import type { TrackListItem } from "../api";
import { usePlayerTime } from "../context/Player";
import { lyricsDurationSeconds, useTrackLyrics } from "../lib/useTrackLyrics";
import PlayerLyricsLine from "./PlayerLyricsLine";

export default function LyricsContent({ track }: { track: TrackListItem }) {
  const clock = usePlayerTime();
  const { lyrics, loading, error } = useTrackLyrics(track, true);
  return (
    <PlayerLyricsLine
      lyrics={lyrics}
      loading={loading}
      error={error}
      clock={clock}
      durationSeconds={lyricsDurationSeconds(track, clock.duration)}
    />
  );
}
