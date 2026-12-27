import type { ReplayData } from "../src/api";

// January gives this month and this year the same start, but different ends.
export const january = new Date("2027-01-15T12:00:00.000Z");

export const emptyReplay: ReplayData = {
  summary: { total_plays: 0, total_ms: 0, unique_tracks: 0, unique_artists: 0 },
  top_tracks: [], top_artists: [], top_albums: [], top_genres: [], activity: [], bucket: "day", available_years: [],
};
