import {
  api,
  displayArtists,
  displayText,
  toQueueItem,
  watchSession,
  type Album,
  type Artist,
  type Playlist,
  type TrackListItem,
} from "@music-library/core";

import type { QueryClient, QueryKey } from "@tanstack/react-query";

import type {
  SiriMediaItem,
  SiriMediaKind,
  SiriPlayMediaRequest,
} from "../modules/siri-media";
import { listTag, tagList } from "./list-tags";
import { fetchPlaylistSnapshot, playlistPreview, type PlaylistSnapshot } from "./playlist-tracks-query";
import { qk, watchPlaylistEdits } from "./query-keys";
import { isRefusal } from "./query-policy";

type SiriCatalogApi = Pick<
  typeof api,
  | "getTrack"
  | "listAlbumsPage"
  | "listAlbumTracks"
  | "listArtistsPage"
  | "listArtistTracks"
  | "listPlaylists"
  | "listPlaylistTracks"
  | "listRecent"
  | "searchTracks"
>;

/** How long a read waits for the server before the cached copy stands in. A
 *  request can take two reads, and SiriKit gives up on the app after 25 s. */
const CACHED_AFTER_MS = 1_000;

/**
 * Siri's catalog reads for a signed-in user, the way CarPlay reads its lists:
 * from the server when online, falling back to the query cache the screens
 * fill under the same keys when offline or the server is slow or unreachable.
 * For playback, a playlist preview can stand in for older or missing rows.
 * Successful reads go into that cache, late ones included; a refusal (see
 * `isRefusal`) drops the cached copy instead. When the session ends, reads
 * fail: the cache isn't the next account's.
 * That's what lets "play <playlist>" reach its downloaded tracks with no
 * network. Name searches have nothing cached to read and still fail.
 */
export function cachedSiriCatalog(
  queryClient: QueryClient,
  userId: string | undefined,
  isOffline: () => boolean,
  client: SiriCatalogApi & Pick<typeof api, "playlistTracksUpdate"> = api,
): SiriCatalogApi {
  const sessionEnded = watchSession();
  const read = async <T>(
    queryKey: QueryKey,
    fetch: (current: () => T | undefined) => Promise<T>,
    preview?: () => T | undefined,
  ): Promise<T> => {
    if (sessionEnded()) throw new Error("The session has ended");
    const current = () => queryClient.getQueryData<T>(queryKey);
    // Only confirmed query data can supply a validator or guard a cache write.
    const playable = () => preview?.() ?? current();
    const initial = queryClient.getQueryState<T>(queryKey);
    const cached = initial?.data;
    if (isOffline()) {
      const available = playable();
      if (available === undefined) throw new Error("Not available offline");
      return available;
    }
    const edited = preview && watchPlaylistEdits(queryClient, queryKey);
    const answer = fetch(current).then(
      (data) => {
        if (sessionEnded()) throw new Error("The session has ended");
        // A playlist edit can leave even the query state unchanged.
        const idle = !initial || initial.fetchStatus === "idle";
        if (idle && !edited?.() && queryClient.getQueryState(queryKey) === initial) {
          // A Siri-only query can use default structural sharing, which
          // assembles a new object from the response and unchanged rows.
          tagList(queryClient.setQueryData(queryKey, data), listTag(data));
        }
        return data;
      },
      (error: unknown) => {
        if (isRefusal(error)) {
          if (current() === cached) queryClient.removeQueries({ queryKey, exact: true });
          throw error;
        }
        if (sessionEnded()) throw error;
        const fallback = playable();
        if (fallback === undefined) throw error;
        return fallback;
      },
    );
    if (cached === undefined && !preview) return answer;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const standIn = new Promise<T>((resolve, reject) => {
      timer = setTimeout(() => {
        if (sessionEnded()) return reject(new Error("The session has ended"));
        // Gone if another read has since been refused: wait for the server.
        const latest = playable();
        if (latest !== undefined) resolve(latest);
      }, CACHED_AFTER_MS);
    });
    return Promise.race([answer, standIn]).finally(() => clearTimeout(timer));
  };
  return {
    ...client,
    getTrack: (id, options) =>
      read(qk.track(userId, id), () => client.getTrack(id, options)),
    listAlbumTracks: (id, options) =>
      read(qk.albumTracks(userId, id), () => client.listAlbumTracks(id, options)),
    listArtistTracks: (id, options) =>
      read(qk.artistTracks(userId, id), () => client.listArtistTracks(id, options)),
    listPlaylists: (options) =>
      read(qk.playlists(userId), () => client.listPlaylists(options)),
    listPlaylistTracks: (id, options) => {
      const key = qk.playlistTracks(userId, id);
      return read<PlaylistSnapshot>(
        key,
        (current) => fetchPlaylistSnapshot(userId, id, current, options, client),
        () => playlistPreview(queryClient, key)?.current(),
      );
    },
    listRecent: (limit, options) =>
      read(qk.recent(userId), () => client.listRecent(limit, options)),
  };
}

const ENTITY_PREFIX = "lumen";
const MAX_SIRI_RESULTS = 5;

export type LumenSiriEntity = SiriMediaItem & {
  lumenId: string;
  type: Exclude<SiriMediaKind, "music" | "unknown">;
};

export function siriMediaIdentifier(
  type: LumenSiriEntity["type"],
  id: string,
) {
  return `${ENTITY_PREFIX}:${type}:${encodeURIComponent(id)}`;
}

export function decodeSiriMediaIdentifier(
  identifier: string | undefined,
): Pick<LumenSiriEntity, "lumenId" | "type"> | null {
  if (!identifier) return null;
  const match = /^lumen:(album|artist|playlist|song):(.+)$/.exec(identifier);
  if (!match) return null;
  try {
    return {
      type: match[1] as LumenSiriEntity["type"],
      lumenId: decodeURIComponent(match[2]),
    };
  } catch {
    return null;
  }
}

function normalizeName(value: string) {
  return value
    .normalize("NFKD")
    .replace(/[\u0300-\u036f]/g, "")
    .toLocaleLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .trim();
}

/** Rank spoken names deterministically while excluding unrelated catalog rows. */
export function rankNamedSiriItems<T>(
  items: T[],
  query: string,
  nameFor: (item: T) => string,
  limit = MAX_SIRI_RESULTS,
): T[] {
  const needle = normalizeName(query);
  if (!needle) return [];
  const needleWords = needle.split(" ");

  return items
    .map((item, index) => {
      const name = normalizeName(nameFor(item));
      let score = Number.POSITIVE_INFINITY;
      if (name === needle) score = 0;
      else if (name.startsWith(needle)) score = 1;
      else if (name.includes(needle)) score = 2;
      else if (needleWords.every((word) => name.split(" ").includes(word))) {
        score = 3;
      }
      return { item, index, score };
    })
    .filter(({ score }) => Number.isFinite(score))
    .sort((a, b) => a.score - b.score || a.index - b.index)
    .slice(0, limit)
    .map(({ item }) => item);
}

function requestName(request: SiriPlayMediaRequest) {
  return (
    request.mediaName ??
    request.mediaContainer?.title ??
    request.mediaItems[0]?.title ??
    ""
  );
}

function entityFromMediaItem(item: SiriMediaItem): LumenSiriEntity | null {
  const decoded = decodeSiriMediaIdentifier(item.identifier);
  if (!decoded) return null;
  return {
    ...item,
    ...decoded,
  };
}

function playlistEntity(playlist: Playlist): LumenSiriEntity {
  return {
    identifier: siriMediaIdentifier("playlist", playlist.id),
    lumenId: playlist.id,
    title: playlist.name,
    type: "playlist",
  };
}

function albumEntity(album: Album): LumenSiriEntity {
  return {
    identifier: siriMediaIdentifier("album", album.id),
    lumenId: album.id,
    title: displayText(album.title),
    type: "album",
    artist: displayText(album.artist_name) || undefined,
  };
}

function artistEntity(artist: Artist): LumenSiriEntity {
  return {
    identifier: siriMediaIdentifier("artist", artist.id),
    lumenId: artist.id,
    title: displayText(artist.name),
    type: "artist",
  };
}

function songEntity(track: TrackListItem): LumenSiriEntity {
  return {
    identifier: siriMediaIdentifier("song", track.id),
    lumenId: track.id,
    title: displayText(track.title),
    type: "song",
    artist: displayText(track.artist) || undefined,
  };
}

/** Resolve Siri's structured media search into stable, app-owned identifiers. */
export async function resolveSiriMediaRequest(
  request: SiriPlayMediaRequest,
  signal?: AbortSignal,
  client: SiriCatalogApi = api,
): Promise<LumenSiriEntity[]> {
  const donatedItems = request.mediaItems
    .map(entityFromMediaItem)
    .filter((item): item is LumenSiriEntity => item !== null);
  if (donatedItems.length) return donatedItems.slice(0, MAX_SIRI_RESULTS);

  const donatedContainer = request.mediaContainer
    ? entityFromMediaItem(request.mediaContainer)
    : null;
  if (donatedContainer) return [donatedContainer];

  const donatedIdentifier = decodeSiriMediaIdentifier(request.mediaIdentifier);
  if (donatedIdentifier) {
    return [
      {
        ...donatedIdentifier,
        identifier: request.mediaIdentifier!,
        title: requestName(request),
      },
    ];
  }

  const name = requestName(request);
  if (!name) return [];

  switch (request.mediaType) {
    case "playlist": {
      const playlists = await client.listPlaylists({ signal });
      return rankNamedSiriItems(playlists, name, (item) => item.name).map(
        playlistEntity,
      );
    }
    case "album": {
      const { items } = await client.listAlbumsPage({
        q: name,
        limit: MAX_SIRI_RESULTS,
        signal,
      });
      return rankNamedSiriItems(items, name, (item) => item.title).map(
        albumEntity,
      );
    }
    case "artist": {
      const { items } = await client.listArtistsPage({
        q: name,
        limit: MAX_SIRI_RESULTS,
        signal,
      });
      return rankNamedSiriItems(items, name, (item) => item.name).map(
        artistEntity,
      );
    }
    default: {
      const query = [name, request.artistName, request.albumName]
        .filter(Boolean)
        .join(" ");
      const result = await client.searchTracks({
        q: query,
        limit: MAX_SIRI_RESULTS,
        sources: ["local", "tidal"],
        signal,
      });
      return result.tracks.slice(0, MAX_SIRI_RESULTS).map(songEntity);
    }
  }
}

/** Load the queue represented by a resolved Siri entity. */
export async function loadSiriMediaQueue(
  entity: LumenSiriEntity,
  signal?: AbortSignal,
  client: SiriCatalogApi = api,
): Promise<TrackListItem[]> {
  switch (entity.type) {
    case "playlist": {
      const response = await client.listPlaylistTracks(entity.lumenId, {
        signal,
      });
      return response.tracks.map(toQueueItem);
    }
    case "album":
      return client.listAlbumTracks(entity.lumenId, { signal });
    case "artist":
      return client.listArtistTracks(entity.lumenId, { signal });
    case "song": {
      const track = await client.getTrack(entity.lumenId, { signal });
      return [
        {
          id: track.id,
          db_track_id: track.db_track_id,
          source: track.source,
          source_id: track.source_id,
          source_album_id: track.source_album_id,
          title: track.title,
          album_id: track.album_id,
          album_title: track.album_title,
          track_no: track.track_no,
          duration_ms: track.duration_ms,
          artist: displayArtists(track),
          has_cover: track.has_cover,
          cover_url: track.cover_url,
          favorited: track.favorited,
        },
      ];
    }
  }
}

export function trackSiriMediaItem(track: TrackListItem): SiriMediaItem {
  return songEntity(track);
}
