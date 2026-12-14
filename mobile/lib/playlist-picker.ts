import { canAddToPlaylist, type Playlist } from "@music-library/core";

/** How many recently used playlists move to the top of the picker. */
export const RECENT_PLAYLISTS_SHOWN = 3;

export type PlaylistPickerRow =
  | { type: "new"; id: "new"; name: string }
  | { type: "playlist"; id: string; playlist: Playlist };

/**
 * The add-to-playlist picker's one list: the playlists the user can add to,
 * the few they added to last first, then the rest by when they last changed,
 * each once. A search narrows it in that order, and offers to make a playlist
 * of that name first unless one already has it.
 */
export function orderPlaylistPicker(
  playlists: readonly Playlist[],
  recentIds: readonly string[],
) {
  const editable = playlists.filter(canAddToPlaylist);
  const byId = new Map(editable.map((playlist) => [playlist.id, playlist]));
  const recent = [...new Set(recentIds)]
    .map((id) => byId.get(id))
    .filter((playlist): playlist is Playlist => playlist !== undefined)
    .slice(0, RECENT_PLAYLISTS_SHOWN);
  const recentSet = new Set(recent);
  const rest = editable
    .filter((playlist) => !recentSet.has(playlist))
    .map((playlist) => ({ playlist, time: dateValue(playlist.updated_at) }))
    .sort((a, b) => b.time - a.time);
  return [...recent, ...rest.map(({ playlist }) => playlist)].map((playlist) => ({
    row: { type: "playlist" as const, id: playlist.id, playlist },
    name: playlist.name.toLocaleLowerCase(),
  }));
}

export function filterPlaylistPicker(
  ordered: ReturnType<typeof orderPlaylistPicker>,
  search: string,
): PlaylistPickerRow[] {
  const name = search.trim();
  const query = name.toLocaleLowerCase();
  const rows: PlaylistPickerRow[] = [];
  let taken = false;
  for (const item of ordered) {
    if (query && !item.name.includes(query)) continue;
    if (query && item.name.trim() === query) taken = true;
    rows.push(item.row);
  }
  if (query && !taken) rows.unshift({ type: "new", id: "new", name });
  return rows;
}

function dateValue(value?: string) {
  if (!value) return 0;
  const ms = Date.parse(value);
  return Number.isFinite(ms) ? ms : 0;
}
