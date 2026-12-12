import { describe, expect, it } from "vitest";
import { additionalReleases, mixArtwork } from "../src/player/discovery";

const song = (id: string, album: string) => ({
  id, title: id, duration_ms: 1000, source_album_id: album, album_id: album,
});

describe("discovery", () => {
  it("uses four distinct covers or a single cover", () => {
    const songs = [song("a", "1"), song("b", "1"), song("c", "2"), song("d", "3")];
    expect(mixArtwork(songs)).toEqual([songs[0]]);
    const last = song("e", "4");
    expect(mixArtwork([...songs, last])).toEqual([songs[0], songs[2], songs[3], last]);
    expect(mixArtwork([])).toEqual([]);
  });

  it("keeps local releases and adds only new playable albums", () => {
    const local = [song("a", "1")];
    const fresh = song("b", "2");
    expect(additionalReleases(local, [
      song("a", "3"), song("c", "1"), fresh, song("d", "2"), { ...song("e", "4"), unavailable: true },
    ])).toEqual([fresh]);
  });
});
