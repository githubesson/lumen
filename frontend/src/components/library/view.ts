import { isSearchType, type SearchType } from "../../api";

export const VIEW_LABELS = {
  tracks: "Tracks",
  albums: "Albums",
  artists: "Artists",
};
export type View = keyof typeof VIEW_LABELS;
export type SortKey = "recent" | "title" | "artist" | "album" | "duration";

export const VIEW_FOR_SEARCH_TYPE: Record<Exclude<SearchType, "all">, View> = {
  track: "tracks",
  album: "albums",
  artist: "artists",
};

/** A search link from the command palette may specify a type without a tab. */
export function libraryTab(params: URLSearchParams): View {
  const view = params.get("view");
  if (view === "tracks" || view === "albums" || view === "artists") return view;
  const type = params.get("type");
  return isSearchType(type) && type !== "all" ? VIEW_FOR_SEARCH_TYPE[type] : "tracks";
}
