// Serves the Go backend's API from fixtures, so the UI lint run needs no
// server, database or music. Requests nothing here answers are logged (see
// `unmocked`) and get an empty response.
import { expect, type Page, type Route, type TestInfo } from "playwright/test";
import type { PlaybackActivity, Playlist, ReplayBucket } from "@music-library/core/api";
import * as data from "./fixtures";

type Reply =
  | { json: unknown; status?: number; headers?: Record<string, string> }
  | { body: string | Buffer; contentType: string; status?: number; headers?: Record<string, string> }
  | { status: number; text?: string };

type Handler = (match: RegExpMatchArray, url: URL, route: Route) => Reply | null;

export interface MockOptions {
  signedIn: boolean;
}

/** Calls the mock had no fixture for, per test. Checked by `expectAllMocked`. */
const unmockedByPage = new WeakMap<Page, string[]>();

export async function mockApi(page: Page, { signedIn }: MockOptions): Promise<void> {
  const unmocked: string[] = [];
  unmockedByPage.set(page, unmocked);
  const routes = apiRoutes(signedIn);

  await page.route(
    (url) => url.pathname.startsWith("/api/"),
    async (route) => {
      const request = route.request();
      const url = new URL(request.url());
      const method = request.method() === "HEAD" ? "GET" : request.method();
      for (const [verb, pattern, handler] of routes) {
        if (verb !== method) continue;
        const match = url.pathname.match(pattern);
        if (!match) continue;
        const reply = handler(match, url, route);
        if (reply) return fulfill(route, reply);
      }
      unmocked.push(`${request.method()} ${url.pathname}${url.search}`);
      // A sensible nothing: an empty list for reads, no content for writes.
      return fulfill(route, method === "GET" ? { json: [] } : { status: 204 });
    },
  );

  // Backend-rendered pages (share cards, embeds) are not part of this app.
  await page.route(
    (url) => url.pathname.startsWith("/share/") || url.pathname.startsWith("/embed/"),
    (route) => {
      unmocked.push(`${route.request().method()} ${new URL(route.request().url()).pathname}`);
      return route.fulfill({ status: 404, body: "not found" });
    },
  );

  // Keep the run offline: answer GitHub's release lookup, refuse the rest.
  await page.route(
    (url) => url.hostname !== "localhost" && url.protocol.startsWith("http"),
    (route) => {
      const url = new URL(route.request().url());
      if (url.hostname === "api.github.com" && url.pathname.endsWith("/releases/latest")) {
        return route.fulfill({
          json: { tag_name: "v0.1.14", html_url: "https://github.com/githubesson/lumen/releases/tag/v0.1.14", assets: [] },
        });
      }
      unmocked.push(`${route.request().method()} ${url.origin}${url.pathname}`);
      return route.abort("blockedbyclient");
    },
  );

  await page.routeWebSocket(/\/api\/rooms\/ws/, (ws) => {
    ws.onMessage((frame) => {
      const msg = JSON.parse(String(frame));
      if (msg.type !== "create" && msg.type !== "join") return;
      ws.send(JSON.stringify({
        type: "state", code: "LUMEN234", count: msg.type === "create" ? 1 : 2,
        hostOnline: true, trackId: data.tracks[1].id, playing: true, position: 40,
        secret: msg.type === "create" ? "mock" : undefined,
      }));
    });
  });

  // The player's device socket: answer the hello with this device alone, so
  // the device picker shows a settled list.
  await page.routeWebSocket(/\/api\/activity\/ws/, (ws) => {
    const deviceId = new URL(ws.url()).searchParams.get("device_id") ?? "web";
    ws.onMessage((message) => {
      let parsed: { type?: string; device_name?: string; capabilities?: string[]; control_enabled?: boolean };
      try {
        parsed = JSON.parse(String(message));
      } catch {
        return;
      }
      if (parsed.type !== "device.hello") return;
      ws.send(JSON.stringify({ type: "activity.snapshot", protocol: 1, activity: null }));
      ws.send(
        JSON.stringify({
          type: "devices.snapshot",
          protocol: 1,
          devices: [
            {
              device_id: deviceId,
              device_name: parsed.device_name ?? "Web",
              online: true,
              control_enabled: parsed.control_enabled ?? true,
              capabilities: parsed.capabilities ?? [],
              connected_at: new Date().toISOString(),
              activity: null,
            },
          ],
        }),
      );
    });
  });
}

/**
 * Fails the test, softly so lintapple still runs, for API calls no fixture
 * answered: the screen would show an empty or error state instead of the UI
 * under test.
 */
export function expectAllMocked(page: Page, testInfo: TestInfo): void {
  const calls = [...new Set(unmockedByPage.get(page) ?? [])];
  for (const call of calls) testInfo.annotations.push({ type: "unmocked", description: call });
  expect.soft(calls, "API calls without a fixture in tests/ui/mock-api.ts").toEqual([]);
}

function replayFor({ searchParams }: URL, now?: number) {
  return data.replay(
    (searchParams.get("bucket") ?? "day") as ReplayBucket,
    searchParams.get("from"),
    searchParams.get("to"),
    now,
  );
}

// Exercise a populated month even when the real month starts on a quiet day.
export async function fixReplayDate(page: Page) {
  const now = Date.UTC(2026, 9, 15, 12);
  await page.clock.setFixedTime(now);
  await page.route((url) => url.pathname === "/api/stats/replay", (route) =>
    route.fulfill({ json: replayFor(new URL(route.request().url()), now) }));
}

function fulfill(route: Route, reply: Reply) {
  if ("json" in reply) return route.fulfill({ status: reply.status ?? 200, json: reply.json, headers: reply.headers });
  if ("body" in reply) {
    return route.fulfill({
      status: reply.status ?? 200,
      body: reply.body,
      contentType: reply.contentType,
      headers: { "Cache-Control": "max-age=3600", ...reply.headers },
    });
  }
  return route.fulfill({ status: reply.status, body: reply.text ?? "", contentType: "text/plain" });
}

function paged<T>(items: T[], url: URL): Reply {
  const limit = Number(url.searchParams.get("limit") ?? 50);
  const offset = Number(url.searchParams.get("offset") ?? 0);
  return { json: items.slice(offset, offset + limit), headers: { "X-Total-Count": String(items.length) } };
}

const notFound: Reply = { status: 404, text: "not found" };
const noContent: Reply = { status: 204 };

export function apiRoutes(signedIn: boolean): [string, RegExp, Handler][] {
  const analysis = {
    ffmpeg: true, mode: "off", total: 22000, completed: 0, failed: 0,
    concurrency: 4, sample_limit: 16, sample_left: 0, estimate_seconds: 0,
  };
  const id = "([^/]+)";
  const track = (raw: string) => data.tracks.find((t) => t.id === decodeURIComponent(raw));
  const playlist = (raw: string): Playlist | undefined => data.playlists.find((p) => p.id === raw);
  const sortedTracks = (sort: string | null) => {
    const rows = data.tracks.map(data.listItem);
    const by = (key: (t: (typeof rows)[number]) => string | number) =>
      [...rows].sort((a, b) => (key(a) < key(b) ? -1 : key(a) > key(b) ? 1 : 0));
    switch (sort) {
      case "title": return by((t) => t.title);
      case "artist": return by((t) => t.artist ?? "");
      case "album": return by((t) => t.album_title ?? "");
      case "duration": return by((t) => t.duration_ms);
      default: return rows;
    }
  };

  return [
    // Auth
    ["GET", /^\/api\/auth\/me$/, () => (signedIn ? { json: data.me } : { status: 401, text: "unauthorized" })],
    ["GET", /^\/api\/auth\/invite$/, () => ({ json: { valid: true, target_role: "user" } })],
    ["POST", /^\/api\/auth\/logout$/, () => noContent],
    ["GET", /^\/api\/auth\/api-keys$/, () => ({ json: data.apiKeys })],
    ["POST", /^\/api\/auth\/api-keys$/, (_m, _url, route) => {
      const { name, expires_in_days: days } = route.request().postDataJSON() as { name: string; expires_in_days?: number };
      const key = "lumen_Wm3hT8rQ0yJ5nCkVb1sXe7uPa4dLg2fZoK9iR6wHq";
      return {
        status: 201,
        json: {
          id: "key-new", name, prefix: key.slice(0, 12), key,
          created_at: "2026-10-11T08:00:00Z", last_used_at: null,
          expires_at: days ? new Date(Date.parse("2026-10-11T08:00:00Z") + days * 86_400_000).toISOString() : null,
        },
      };
    }],
    ["DELETE", new RegExp(`^/api/auth/api-keys/${id}$`), () => noContent],

    ["GET", /^\/api\/discovery$/, () => ({
      json: {
        mixes: [1, 2, 3].map((n) => ({
          id: `daily-${n}`, title: `Daily Mix ${n}`, subtitle: "Songs from your library",
          tracks: data.recent.slice(n, n + 8),
        })),
        release_radar: { id: "release-radar", title: "Release Radar", subtitle: "New releases by artists you play", tracks: data.recent.slice(0, 8) },
      },
    })],
    ["GET", /^\/api\/discovery\/releases$/, () => ({
      json: { tracks: [data.recent[0], data.recent[9]], warnings: [] },
    })],
    ["GET", /^\/api\/discovery\/radio$/, (_m, url) => {
      const seed = track(url.searchParams.get("seed") ?? "");
      return seed ? { json: {
        id: "radio", title: seed.title, subtitle: "Based on this song",
        tracks: [seed, ...data.tracks.filter((t) => t.id !== seed.id).slice(0, 12)].map(data.listItem),
      } } : notFound;
    }],
    // Library
    ["GET", /^\/api\/tracks$/, (_m, url) => {
      const q = url.searchParams.get("q")?.trim().toLowerCase();
      const rows = sortedTracks(url.searchParams.get("sort"));
      return paged(q ? rows.filter((t) => t.title.toLowerCase().includes(q)) : rows, url);
    }],
    ["GET", new RegExp(`^/api/tracks/${id}/cover$`), (m) => cover(m[1])],
    ["GET", new RegExp(`^/api/tracks/${id}/stream$`), (m, _url, route) => {
      const t = track(m[1]);
      if (!t) return notFound;
      // Seekable like the real stream, including when joining a room mid-song.
      const body = silentWav(t.duration_ms / 1000);
      const range = route.request().headers().range?.match(/^bytes=(\d+)-(\d*)$/);
      const headers = { "Accept-Ranges": "bytes" };
      if (!range) return { body, contentType: "audio/wav", headers };
      const start = Number(range[1]);
      const end = Math.min(body.length - 1, range[2] ? Number(range[2]) : Infinity);
      if (start > end) return { status: 416 };
      return {
        body: body.subarray(start, end + 1), contentType: "audio/wav", status: 206,
        headers: { ...headers, "Content-Range": `bytes ${start}-${end}/${body.length}` },
      };
    }],
    ["GET", new RegExp(`^/api/tracks/${id}$`), (m) => {
      const t = track(m[1]);
      return t ? { json: data.trackDetail(t) } : notFound;
    }],
    ["POST", new RegExp(`^/api/tracks/${id}/(play|scrobble|now-playing|favorite)$`), () => noContent],
    ["DELETE", new RegExp(`^/api/tracks/${id}/favorite$`), () => noContent],
    ["POST", new RegExp(`^/api/tracks/${id}/share$`), (m, url) => ({
      json: {
        url: `${url.origin}/share/track/${m[1]}?t=${url.searchParams.get("t") ?? 0}&d=30&sig=4b1d9e`,
        start_sec: Number(url.searchParams.get("t") ?? 0),
        duration_sec: Number(url.searchParams.get("d") ?? 30),
      },
    })],
    ["GET", /^\/api\/albums$/, (_m, url) => paged(data.albums, url)],
    ["GET", new RegExp(`^/api/albums/${id}/cover$`), (m) => cover(m[1])],
    ["GET", new RegExp(`^/api/albums/${id}/tracks$`), (m) => ({ json: data.tracks.filter((t) => t.album_id === m[1]).map(data.listItem) })],
    ["GET", new RegExp(`^/api/albums/${id}$`), (m) => {
      const album = data.albums.find((a) => a.id === m[1]);
      // Every fixture album artist has library tracks, so a page.
      return album ? { json: { ...album, artist_has_page: true } } : notFound;
    }],
    ["GET", new RegExp(`^/api/tidal/albums/${id}$`), (m) => {
      const album = data.tidalAlbums.find((a) => a.id === m[1]);
      return album ? { json: album } : notFound;
    }],
    ["GET", new RegExp(`^/api/tidal/artists/${id}$`), (m) => (m[1] === data.tidalArtistId ? { json: data.tidalArtist } : notFound)],
    ["GET", /^\/api\/artists$/, (_m, url) => paged(data.artists, url)],
    ["GET", new RegExp(`^/api/artists/${id}/tracks$`), (m) => ({ json: data.artistTracks(m[1]).map(data.listItem) })],
    ["GET", new RegExp(`^/api/artists/${id}$`), (m) => {
      const artist = data.artists.find((a) => a.id === m[1]);
      return artist ? { json: artist } : notFound;
    }],
    ["GET", /^\/api\/search$/, (_m, url) => ({ json: data.search(url.searchParams.get("q") ?? "", url.searchParams.get("type") ?? "all", url.searchParams.get("sources") ?? undefined) })],
    ["GET", /^\/api\/covers\/remote$/, (_m, url) => cover(url.searchParams.get("url") ?? "remote")],
    ["GET", /^\/api\/covers\/sign$/, (_m, url) => ({
      json: { url: `${url.origin}/api/public/covers/album/${url.searchParams.get("album_id")}?sig=4b1d9e`, expires_at: 1_792_540_800 },
    })],
    ["GET", /^\/api\/lyrics$/, (_m, url) => {
      const t = data.tracks.find((row) => row.title === url.searchParams.get("track_name")) ?? data.tracks[0];
      return { json: url.searchParams.has("q") ? [data.lyrics(t)] : data.lyrics(t) };
    }],

    // Listening
    ["GET", /^\/api\/favorites\/summary$/, () => ({ json: { ids: data.favorites.map((t) => t.id), tracks: data.favorites.slice(0, 12) } })],
    ["GET", /^\/api\/favorites$/, (_m, url) => ({ json: Number(url.searchParams.get("offset") ?? 0) > 0 ? [] : data.favorites })],
    ["GET", /^\/api\/recent$/, (_m, url) => ({ json: data.recent.slice(0, Number(url.searchParams.get("limit") ?? 100)) })],
    ["GET", /^\/api\/stats\/replay$/, (_m, url) => ({
      json: replayFor(url),
    })],
    ["GET", /^\/api\/activity\/current$/, () => ({ json: { activity: null } })],
    ["PUT", /^\/api\/activity$/, (_m, _url, route) => ({
      json: { ...(route.request().postDataJSON() as PlaybackActivity), updated_at: new Date().toISOString() },
    })],
    ["DELETE", new RegExp(`^/api/activity/${id}$`), () => noContent],
    ["GET", /^\/api\/integrations\/lastfm$/, () => ({ json: data.lastfm })],

    // Import previews
    ["POST", /^\/api\/playlist-imports$/, () => ({ status: 202, json: { id: "job", state: "working", total: 0, done: 0 } })],
    ["GET", /^\/api\/playlist-imports\/job$/, () => {
      const song = { title: "Night Drive", artist: "The Ember Trio", album: "Night Drive", duration_ms: 185000 };
      return { json: { id: "job", state: "ready", total: 3, done: 3, preview: {
        name: "Midnight",
        rows: [
          { ...song, match: { ...song, id: "local:1" } },
          { ...song, title: "Morning", review: true, match: { ...song, title: "Morning", id: "tidal:1", duration_ms: 210000 } },
          { ...song, title: "Last stop" },
        ],
      } } };
    }],
    ["POST", /^\/api\/playlist-imports\/job\/keep-alive$/, () => noContent],
    ["DELETE", /^\/api\/playlist-imports\/job$/, () => noContent],
    ["POST", /^\/api\/playlist-imports\/job$/, () => ({ status: 201, json: data.playlists[0] })],
    // Playlists
    ["POST", new RegExp(`^/api/playlists/${id}/tidal-auto-download/check-quality$`), () => ({
      json: { total: 0, pending: 0, upgraded: 0, failed: 0 },
    })],
    ["GET", /^\/api\/playlists$/, () => ({ json: data.playlists })],
    ["GET", /^\/api\/playlists\/invites$/, () => ({ json: data.pendingInvites })],
    ["GET", new RegExp(`^/api/playlists/${id}/tracks$`), (m, url) => {
      if (!playlist(m[1])) return notFound;
      const tracks = data.playlistTracks(m[1]);
      if (url.searchParams.get("preview") === "1") {
        const limit = Number(url.searchParams.get("limit"));
        return { json: { tracks: tracks.slice(0, limit), total: tracks.length } };
      }
      return { json: { tracks, tidal_queued: 0 }, headers: { ETag: `"${m[1]}-v1"` } };
    }],
    ["GET", new RegExp(`^/api/playlists/${id}/collaborators$`), (m) => ({ json: data.collaborators[m[1]] ?? [] })],
    ["GET", new RegExp(`^/api/playlists/${id}/cover$`), (m) => cover(m[1])],
    ["GET", new RegExp(`^/api/playlists/${id}$`), (m) => {
      const p = playlist(m[1]);
      if (!p) return notFound;
      const { cover: _cover, ...detail } = p;
      return { json: detail };
    }],

    // Admin
    // Linking answers with the shown track; the fixtures keep one group.
    ["POST", new RegExp(`^/api/admin/tracks/${id}/links$`), (m) => {
      const t = track(m[1]);
      return t ? { json: data.trackDetail(t) } : notFound;
    }],
    ["DELETE", new RegExp(`^/api/admin/tracks/${id}/links$`), (m) => {
      const t = track(m[1].replace(/-wav$/, ""));
      return t ? { json: { ...data.trackDetail(t), linked: undefined } } : notFound;
    }],
    ["GET", /^\/api\/admin\/analysis$/, () => {
      // The first read observes a running sample. A subsequent poll finishes it.
      const current = { ...analysis };
      if (analysis.mode === "sample") {
        Object.assign(analysis, { mode: "off", sample_left: 0, completed: 16, estimate_seconds: 6780 });
      }
      return { json: current };
    }],
    ["POST", /^\/api\/admin\/analysis$/, (_, __, route) => {
      const { action } = route.request().postDataJSON();
      if (action === "sample") {
        analysis.mode = "sample";
        analysis.sample_left = 16;
      }
      if (action === "enable") analysis.mode = "running";
      if (action === "pause") analysis.mode = "paused";
      return { status: 204 };
    }],
    ["GET", /^\/api\/admin\/users$/, () => ({ json: data.adminUsers })],
    ["GET", /^\/api\/admin\/invites$/, () => ({ json: data.invites })],
    ["GET", /^\/api\/admin\/library\/roots$/, () => ({ json: data.musicRoots })],
    ["GET", /^\/api\/admin\/library\/roots\/usage$/, () => ({ json: data.musicRootUsage })],
    ["GET", /^\/api\/admin\/library\/errors$/, () => ({ json: data.ingestErrors })],
    ["GET", /^\/api\/admin\/library\/rescan$/, () => ({ json: data.rescanStatus })],
    ["GET", /^\/api\/admin\/library\/artistgrid\/pins$/, () => ({ json: data.artistGridPins })],
    ["GET", /^\/api\/admin\/library\/filen\/pins$/, () => ({ json: data.filenPins })],
    ["GET", /^\/api\/admin\/library\/api-trackers\/pins$/, () => ({ json: data.apiTrackerPins })],
    ["GET", /^\/api\/admin\/library\/(artistgrid|filen|api-trackers)\/pins\/[^/]+\/downloads$/, () => ({ json: [] })],
    ["GET", /^\/api\/admin\/tidal\/status$/, () => ({ json: data.tidalStatus })],
    ["GET", /^\/api\/admin\/tidal\/auto-download$/, () => ({ json: data.tidalAutoDownload })],

    // Public share page
    ["GET", new RegExp(`^/api/public/share/track/${id}$`), (m, url) => {
      const share = data.publicShare(url.origin, decodeURIComponent(m[1]), Number(url.searchParams.get("t") ?? 0));
      return share ? { json: share } : notFound;
    }],
    ["GET", new RegExp(`^/api/public/covers/album/${id}$`), (m) => cover(m[1])],
    // Preview media is rendered server-side with ffmpeg; the page copes without it.
    ["GET", /^\/api\/public\/(previews|preview-videos|preview-audio|stories|story-backgrounds)\//, () => notFound],
  ];
}

/** A distinct generated cover per id: two-tone gradient with a soft disc. */
function cover(key: string): Reply {
  // FNV-1a, so ids that share a prefix still get far-apart hues.
  let hash = 0x811c9dc5;
  for (const ch of key) hash = Math.imul(hash ^ ch.charCodeAt(0), 0x01000193) >>> 0;
  const hue = Math.round(((hash * 0.618_033_988_75) % 1) * 360);
  const hue2 = (hue + 40 + (hash % 80)) % 360;
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="512" height="512" viewBox="0 0 512 512">
<defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1">
<stop offset="0" stop-color="hsl(${hue} 55% 42%)"/><stop offset="1" stop-color="hsl(${hue2} 60% 22%)"/>
</linearGradient></defs>
<rect width="512" height="512" fill="url(#g)"/>
<circle cx="${180 + (hash % 160)}" cy="${170 + ((hash >> 8) % 170)}" r="${90 + (hash % 60)}" fill="hsl(${hue2} 70% 70% / 0.35)"/>
</svg>`;
  return { body: svg, contentType: "image/svg+xml" };
}

const wavCache = new Map<number, Buffer>();

/** Silence as 8 kHz 8-bit mono PCM, as long as the track, so the player bar
 *  shows the track's real length without any audio. */
function silentWav(seconds: number): Buffer {
  const rate = 8000;
  const samples = Math.max(1, Math.round(seconds * rate));
  const cached = wavCache.get(samples);
  if (cached) return cached;
  const wav = Buffer.alloc(44 + samples, 0x80);
  wav.write("RIFF", 0, "ascii");
  wav.writeUInt32LE(36 + samples, 4);
  wav.write("WAVEfmt ", 8, "ascii");
  wav.writeUInt32LE(16, 16);
  wav.writeUInt16LE(1, 20); // PCM
  wav.writeUInt16LE(1, 22); // mono
  wav.writeUInt32LE(rate, 24);
  wav.writeUInt32LE(rate, 28); // byte rate
  wav.writeUInt16LE(1, 32); // block align
  wav.writeUInt16LE(8, 34); // bits per sample
  wav.write("data", 36, "ascii");
  wav.writeUInt32LE(samples, 40);
  wavCache.set(samples, wav);
  return wav;
}
