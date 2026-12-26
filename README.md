# Lumen

![Lumen showcase](docs/SHOWCASE.png)

Self-hosted, invite-only music library with web, desktop, and mobile clients.

Point it at folders of audio files; it scans and indexes them, then serves them
to every client — streaming with scrubbing, playlists, favorites, play history,
a yearly Replay, public share/embed links with link previews, and an admin
surface for invites and library management.

<details>
<summary><strong>Full feature list</strong></summary>

### Library & playback

- Multiple music roots, scanned and indexed with a filesystem watcher; manual rescan from the admin UI
- Metadata and cover-art extraction, album/artist/track browsing, search (with a command palette on web)
- Range-request audio streaming — instant scrubbing, no full-file buffering
- Persistent player with queue, mini player, and now-playing view
- Play history (recently played) and per-user play stats
- Daily Mixes, Release Radar and Song Radio with optional local [audio analysis](#discovery-and-audio-analysis)
- [Listening rooms](backend/docs/listening-rooms.md) with a host, an invite code and synchronized playback
- Optional per-user Last.fm now-playing and scrobble integration
- Uploads from the web and mobile apps
- Track and album metadata editing
- Downloads come tagged with the library's metadata and album cover, for local files as for TIDAL tracks

### Playlists, favorites & Replay

- Playlists with create/edit, add-tracks flow, and local sorting (title, length, plays)
- Import public playlists from Spotify, Apple Music, TIDAL, Deezer or YouTube with Lab86 on web and desktop
- Playlist collaborators — invite others to a shared playlist
- TIDAL auto-download: admins opt a playlist in, and its TIDAL tracks are saved into the library as tagged files that the playlist then plays
- Favorites across all clients
- Yearly **Replay**: listening recap with activity chart, animated stats, and a shareable top-songs image

### Sharing

- Public share pages with Open Graph tags — links unfurl with cover, title, and a playable preview in Discord and chat apps; in Discord the card is a component embed with Open, Download video, and Download audio buttons
- Embeddable players advertised in the link-preview metadata
- Server-rendered preview images/videos for shares
- HMAC-signed cover/share/preview URLs — public links need no session, but can't be forged

### Accounts & admin

- Invite-only registration: admins mint tokens with role, max uses, and expiry; pending-invite overview
- Argon2id password hashing, HTTP-only cookie sessions, forced password reset for the seeded admin
- Admin surface: user management, music roots, library maintenance, and import pins

### Importers

- Pull new files into the library from external sources on a poll interval: Filen share links, ArtistGrid, Lastshare, and tracker-API pins with per-pin destination folders

### Desktop app (Electron, Windows / macOS / Linux)

- Windows portable build + NSIS installer, universal macOS DMG, and Linux
  AppImage + Debian package
- Discord Rich Presence ("Listening to Lumen" with cover art)
- Local read-only now-playing API (JSON, cover and live events) for stream overlays such as OBS
- First-run server-setup window, always-on-top toggle, custom window controls

### Mobile app (Expo, iOS / Android)

- Background playback with lock-screen / now-playing controls (custom native module)
- Live cross-device playback activity and remote controls over WebSockets, including queue, shuffle, and repeat sync
- AirPlay output picker on iOS
- Instagram story sharing for Replay and tracks
- Full library, playlists (incl. collaborators), favorites, uploads, metadata editing, and admin screens on the go
- Liquid-glass UI with haptics, deep-link scheme for share links

</details>

## Components

| Directory | What it is |
| --- | --- |
| [`backend/`](backend/) | Go HTTP API — auth, invites, library scanning/ingest, streaming, playlists, sharing, previews. Postgres-backed. |
| [`frontend/`](frontend/) | React + Vite + TypeScript web app, also packaged for Windows, macOS, and Linux via Electron. |
| [`mobile/`](mobile/) | Expo Router / React Native app for iOS and Android. |
| [`landing/`](landing/) | Marketing site for [lumen.rocks](https://lumen.rocks), React + Vite, deployed to Cloudflare Workers. |
| [`core/`](core/) | Shared TypeScript package (`@music-library/core`) — API client, player state, auth, favorites — consumed by the web and mobile clients. |

Deployment lives at the repo root: [docker-compose.yml](docker-compose.yml)
runs Postgres + hifi-api + backend + frontend, with the app images built
straight from this repo.

## Run it

```sh
cp .env.example .env
# edit .env — at minimum set POSTGRES_PASSWORD, COVER_SIGN_KEY and PUBLIC_HOSTS
docker compose up -d --build
```

That starts:

- **postgres** — Postgres 16, data in `./pgdata`, bound to `127.0.0.1:${POSTGRES_PORT}`
- **hifi-api** - internal TIDAL search/playback proxy, with token data in `./tidal-hifi`
- **backend** — Go API on `127.0.0.1:${BACKEND_PORT}` (default 8080)
- **frontend** — SPA behind nginx on `127.0.0.1:${FRONTEND_PORT}` (default 8081)

Your music lives wherever `MUSIC_HOST_PATH` points (default `/mnt/music`).
It's bind-mounted at **`/mnt/music` inside the backend container**. Add music
roots using container paths: for `MUSIC_HOST_PATH=/srv/music`, the host folder
`/srv/music/artist` is `/mnt/music/artist` in the admin UI.

On first run the backend seeds an `admin` user; if you didn't set
`ADMIN_PASSWORD` in `.env`, the generated one is written (mode 0600, not to
the logs) to `/mnt/music/.initial-admin-password` inside the container:

```sh
docker compose exec backend cat /mnt/music/.initial-admin-password
```

Delete that file once you've logged in and set a new password.

The admin must set a new password on first login. In the web and desktop
clients, use **Admin → Folders** to add music folders and **Admin → Invites**
to create sign-up links. Registration is invite-only.

The **TIDAL**, **Imports** and **Users** tabs manage streaming accounts,
import sources and user access. Each tab has a URL you can bookmark.

Re-run `docker compose up -d --build` any time you pull new source.

## Discovery and audio analysis

Open **Discover** on web or desktop, or **Made for you** on mobile Home.
Recommendations work immediately using the music you can access, your play
history and favorites. A new account gets a rotating selection from the
library until it has a listening history.

- **Daily Mixes** group songs around different artists, alternating familiar
  and unplayed music when possible. Each listener gets up to three mixes of
  up to 25 songs each. The server saves the day's selection so playing a
  song won't reorder the mix on another device. Mixes refresh at midnight UTC.
- **Release Radar** picks one track per release from the past 28 days by
  artists you play or favorite. Lumen uses full dates from cached TIDAL
  albums. If none qualify, it can show a labeled selection of recently added
  local music tagged with the current year. Choose **Check TIDAL** to search
  the configured catalog for up to five of your top artists and add tracks
  from their latest releases to this view. This sends artist names to the
  catalog and leaves your library unchanged.
- **Song Radio** starts with a song you choose. Open its menu, select **Go
  to song radio**, then **Start radio**. The playback device adds more songs
  when five or fewer remain. Lumen saves the order for your eight most
  recent stations so analysis or library changes won't reshuffle songs
  during playback. Older stations continue using the current catalog.
  Lumen checks access again before sending each page.
  For remote playback, update both devices to continue past the first page.

Audio analysis starts **off**. In the web or desktop app, go to **Admin →
Folders → Audio analysis**. Choose **Test sample** to process up to 16 files
and see an estimate for the rest. The test stops automatically. **Enable
analysis** covers the existing library and watches for new or changed files.
Pause and resume at any time. The server keeps results across restarts,
including failed attempts, which you can requeue separately. If a folder is
offline, its tracks stay pending until it comes back. Continuous analysis
retries timed-out reads on later passes. After three timeouts for the same
recording, use **Requeue failed** to try again. A test sample can finish
early if it can't reach the files.

By default Lumen analyzes up to four local tracks at once. Each FFmpeg
process reads up to 30 seconds of audio. The server waits 250 ms between
batches. To adjust CPU and disk use, set `AUDIO_ANALYSIS_CONCURRENCY` to
a value from 1 to 8 in `.env` and recreate the backend container. Existing
results are preserved. Results include energy, brightness
and an estimated tempo when there's a clear beat. Recommendations use these
values as they become available. Lumen only stores measurements in PostgreSQL
and leaves the original audio and tags unchanged.

To listen with others, open **Listening room** in the top bar or **Listen
together** on mobile Home. Share the eight-character code with another
signed-in listener on the same server. The host controls playback. Guests can
pause locally and catch up. If you run a reverse proxy, enable WebSocket
upgrades on `/api/rooms/ws`. See [listening rooms](backend/docs/listening-rooms.md)
for connection limits and reconnect behavior.

## Importing a playlist

On web or desktop, choose **Playlists → Import playlist**. Paste the full
HTTPS link to a public Spotify, Apple Music, TIDAL, Deezer or YouTube playlist
of up to 1,000 tracks. Private playlists and shortened links are unsupported.

**Preview playlist** sends the public playlist identifier and storefront to
[Lab86 Music](https://music.lab86.io/privacy). Lab86 stores a copy including
the track list and potentially the owner's display name. Anyone with its share
link can open the copy for 48 hours. The stored copy may remain after the link
expires. Only submit playlists you have permission to share. Cancelling in
Lumen discards your preview but cannot recall a copy already sent to Lab86.

Lumen checks the recordings you can access, first by ISRC and then by song
metadata. Enable **Search TIDAL for missing tracks** to send unresolved titles
and artists to the server's TIDAL search. You can rename the playlist, check
skipped tracks and change matches before importing. Confirming creates a new
private playlist in the order shown, including repeats. It copies no audio and
doesn't sync future changes. Tracks Lab86 omits (for example unavailable items)
cannot appear in the preview.

If the client loses contact for two minutes during matching, Lumen stops
searching TIDAL and keeps the matches it found. You can review those results
when the connection returns.

Previews stay in memory while the review page is open. They expire after
30 minutes without a check-in. When space is limited, a new import can replace
one of your inactive previews or abandoned matching jobs. A server restart
discards pending previews.
The backend needs outbound HTTPS access to `music.lab86.io`.

## TIDAL proxy passthrough

TIDAL integration is handled by the internal `hifi-api` sidecar. The frontend
and mobile clients still talk only to Lumen's backend; the backend calls
`hifi-api`, rewrites the returned stream manifests, and proxies the audio
segments back through `/api`. TIDAL credentials and media URLs are never exposed
to clients, and no TIDAL audio is downloaded into the local library unless an
admin opts a playlist in (see [Saving playlist TIDAL tracks](#saving-playlist-tidal-tracks)).

This is intentionally a passthrough setup:

- Local files stay in the normal Postgres-backed library.
- TIDAL is searched live through the unified search endpoint.
- Artist details use the Lumen proxy extension (`/lumen/artist?id=…`) to fetch
  albums, singles/EPs, and 15 top songs. The proxy returns `failed_sections` for
  partial failures and HTTP 502 when all sections fail. The public
  `/api/tidal/artists/{id}` response includes user-facing `warnings` alongside
  available albums and tracks; web, desktop, and mobile offer a retry. The
  artist's name and picture come from a fourth lookup that is optional: if it
  fails, the response simply omits `artist` rather than adding a warning.
  Deploy the updated `hifi-api/lumen_hifi.py` extension and restart `hifi-api`
  when upgrading, including on independently hosted proxy deployments; the
  upstream service alone does not provide `/lumen/artist`.
- When TIDAL refuses a request with HTTP 403 (content restricted for the
  server's region or accounts, or the accounts themselves turned away), the
  `hifi-api/lumen_hifi.py` extension passes on TIDAL's own reason instead of
  upstream's generic "Upstream API error". Lumen answers 502 with "TIDAL
  refused …: <reason>": the players show it in place of the track's artist,
  and album, artist, track info and search views show it as their error or
  warning. A
  refused stream is remembered for a minute, so retries and preloads don't keep
  asking TIDAL, and refusals don't fall back to lower qualities. Restart
  `hifi-api` after deploying; without the updated extension the reason is
  missing but the rest still works.
- Playlists can contain both local tracks and TIDAL tracks.
- TIDAL playlist entries store track metadata plus the remote TIDAL id, not an
  audio file.
- Audio that was played recently stays in a cache of limited size, outside the
  library (see [Cache of played TIDAL audio](#cache-of-played-tidal-audio)).
- One or more subscribed TIDAL accounts power playback for all invite-only users.

No TIDAL developer app, OAuth client id, client secret, redirect URL, or scopes
are required for this path. The only TIDAL auth state is the device-token set
that `hifi-api` writes to `./tidal-hifi/token.json`.

Configure the TIDAL values in the root `.env`. Use the country for the
subscribed account, for example `PL`:

```env
HIFI_API_PORT=8000
HIFI_API_UID=1000
HIFI_API_GID=1000
TIDAL_COUNTRY_CODE=PL
TIDAL_QUALITY=LOSSLESS
TIDAL_HIFI_USE_PROXIES=False
TIDAL_HIFI_ROTATE_PROXIES_ON_REFRESH=False
TIDAL_HIFI_MAX_RETRIES=2
TIDAL_HIFI_FALLBACK_TO_DIRECT_CONNECTION=False
TIDAL_HIFI_DEV_MODE=False
```

`HIFI_API_PORT` belongs next to the other port values. It is not published to
the host; Compose uses it for the private `hifi-api` service and derives the
backend URL as `http://hifi-api:${HIFI_API_PORT}` internally. Do not set
`TIDAL_HIFI_API_URL` in `.env` for the Docker setup.

`HIFI_API_UID` and `HIFI_API_GID` must match the owner of `./tidal-hifi` on the
host. The `1000:1000` defaults match a typical first Linux user. Prepare the
directory before starting the stack:

```sh
mkdir -p tidal-hifi
chown -R 1000:1000 tidal-hifi
chmod 700 tidal-hifi
```

If your deployment user has different IDs, use the values printed by `id -u`
and `id -g` in both `.env` and the `chown` command.

Start (or recreate) the stack:

```sh
docker compose up -d --build
```

Then link a subscribed account from **Admin → TIDAL → Linked accounts** in the
web/desktop client, or **Settings → Admin → TIDAL** in the mobile client. Lumen
opens TIDAL's device sign-in page and updates the panel as soon as approval
finishes. Accounts can be added, replaced, or unlinked there without restarting
the stack. Tokens remain in `./tidal-hifi/token.json`; that directory is local
runtime state and is gitignored.

Each linked account makes one playback request at a time, because TIDAL has
been banning accounts that request playback in parallel. When more tracks
start at once than there are accounts, the extra ones wait briefly in
`hifi-api`'s queue; linking more accounts raises the limit. To keep search and
browsing traffic off the playback accounts, add `"role": "catalog"` to one
entry in `token.json` (that account needs no subscription) and restart
`hifi-api`. It still shows in the accounts list and can be unlinked there.

The original command-line device flow remains available as a recovery path:

```sh
docker compose run --rm hifi-api python tidal_auth/tidal_auth.py
docker compose restart hifi-api
```

Once an account is linked, normal search and playback use the same UI as local
tracks. If playback fails, check both logs:

```sh
docker compose logs backend hifi-api
```

Common checks:

- `tidal proxy is not configured` means the backend cannot see the generated
  internal URL; run `docker compose config` and verify `TIDAL_HIFI_API_URL`
  resolves to `http://hifi-api:8000` or your chosen `HIFI_API_PORT`.
- Preview-only or low-quality playback usually means the token was generated
  with an account or country that TIDAL is not granting full playback for.
- Relink an account from either admin client when its authorization or
  subscription changes. `TIDAL_COUNTRY_CODE` still requires recreating the
  containers because it is server configuration rather than account state.

### Saving playlist TIDAL tracks

An admin can turn on **Save TIDAL tracks to the library** in playlist settings (web/desktop)
or **Save TIDAL to Server** from its menu (mobile). A background worker then
downloads the playlist's TIDAL tracks, plus any added later, into the library:

- Files are tagged with ffmpeg (title, artists, album, track number, ISRC, and
  cover) and written to `<music folder>/<subfolder>/Artist/Album/NN - Title.ext`.
  The default is `MUSIC_PATH/TIDAL`; change it under **Admin → TIDAL**.
- A track whose ISRC already matches a library track is linked to that track
  instead of being downloaded again.
- Once a track is saved, every playlist entry, favorite, play count, and play
  history row that pointed at the TIDAL version moves to the library copy. Any
  later reference to that TIDAL track, like adding it from search, resolves to
  the library copy too.
- Failures retry with backoff, from 5 minutes up to a day. The admin panel lists
  recent results and has a **Retry failed** button.

With auto-download on, use **Playlist settings → Downloads → Check for upgrades**
or **Check for TIDAL upgrades** in the mobile playlist menu. This retries failed
downloads for that playlist and checks the files Lumen saved. Files matched by
ISRC stay untouched. An upgrade keeps the track ID, so every playlist using
the same library copy gets the upgrade. The check runs in the background and
reports progress, upgrades and failures.

Checks respect `TIDAL_QUALITY`, which defaults to `LOSSLESS`. To request 24-bit
audio where available, set `TIDAL_QUALITY=HI_RES_LOSSLESS` and recreate the
backend before checking. Lumen may need to download a candidate to compare
its actual codec, bit depth and sample rate with the saved audio.

`TIDAL_DOWNLOAD_POLL_INTERVAL` (default `5m`) sets the fallback poll interval;
adding tracks to an opted-in playlist wakes the worker right away.
`TIDAL_DOWNLOAD_FILE_TIMEOUT` (default `30m`) limits each download.
`TIDAL_DOWNLOAD_MIN_FREE_MB` (default `5120`) pauses downloads while the
destination volume has less free space than that. Anyone who can edit an
opted-in playlist can add tracks to it, so only opt in playlists whose editors
you trust with library space.

### Cache of played TIDAL audio

The server keeps copies of the TIDAL audio it streamed recently, also of songs
that were only played and never saved. Playing a song again, seeking back or a
second listener then doesn't fetch it from TIDAL again. The copies are pieces
of songs in `tidal-audio` inside the transcode cache, not in a music folder:
they aren't part of the library, and downloads don't use them.

- `TIDAL_CACHE_MAX_MB` (default `5120`) is the most space they take. `0` turns
  the cache off and deletes them at the next start.
- A song goes after 7 days without a play, and after 30 days in any case.
  When space runs out, the one that wasn't played for longest goes first.
- One user's plays take at most a quarter of the space, and write at most half
  of it per day. Past that, a user's new songs push out their own older ones or
  aren't kept, and play as they would without the cache.
- Nothing is written while the volume has less than
  `TIDAL_DOWNLOAD_MIN_FREE_MB` free, and the oldest songs go if it runs low.
- TIDAL is still asked for the song's playlist each time it's played. A song it
  refuses doesn't play from the cache.

Deleting the folder is safe at any time, also while the server runs.

### Tagged downloads

Saving a track (web/desktop **Download**, playlist export, **Download file** in
the app) asks for `GET /api/tracks/{id}/stream?download=1`. For a local file
the server returns a copy tagged with what the library shows: title, artists,
album, album artist, year, track and disc number, genre, composer, comment,
ISRC, and the album cover (the file's own art stays when the album has none).
ffmpeg copies the audio as is (no re-encode) in the file's own container, and
keeps the file's other tags. The file on disk is never changed, and playback
streams it as stored.

- Retagged: FLAC, MP3, M4A/MP4, Ogg Vorbis and Opus. Ogg can't hold cover art,
  so Ogg and Opus copies get tags only, and an Ogg file that already has art is
  served as stored rather than lose it.
- WAV, raw AAC and WebM, a server without ffmpeg, or a failed remux: the file
  is served as stored.
- At most four downloads are retagged at a time; others wait their turn.
- Songs the mobile app keeps for offline playback use `?download=raw`, since
  the app never reads the tags: a local file is served as stored, without
  ffmpeg. For a TIDAL track the server still builds a single file, untagged.
- An interrupted download can resume with `Range` and its `ETag` in `If-Range`.
  If the file changed in the meantime, it starts over. A raw download also
  starts over without the `ETag`.

## Putting it on the internet

Both app ports bind to loopback only — put a reverse proxy in front. Copy
[docs/nginx.conf.example](docs/nginx.conf.example) into your nginx config and
edit the hostname + TLS setup. It routes `/api/*`, `/share/*`, and `/embed/*`
to the backend port and everything else to the frontend port, with buffering
and timeouts tuned for audio streaming. Keep `TRUSTED_PROXIES=172.16.0.0/12`
in `.env` (default Docker bridge range) so the backend sees real client IPs,
and set `PUBLIC_HOSTS` to the hostname users reach Lumen at, which share
links are built from. Behind Cloudflare, also restore the client address in
nginx (the commented `real_ip` block in the example) or add Cloudflare's
ranges to `TRUSTED_PROXIES`; otherwise every per-address limit applies to a
Cloudflare edge shared by many users.

If you already run a host proxy, update its WebSocket rule to cover both
`/api/activity/ws` and `/api/rooms/ws`. The bundled frontend proxy cannot
restore upgrade headers stripped by a proxy in front of it. After reloading
the proxy, start a listening room and check that a second client can join.

Serving over HTTPS? Keep `COOKIE_SECURE=true`. Plain HTTP (local only)? Set
`COOKIE_SECURE=false`, or the browser drops the session cookie.

## Backups

Two artifacts matter — your music directory (`MUSIC_HOST_PATH`) and Postgres
(all metadata, users, playlists, play history):

```sh
docker compose exec postgres pg_dump -U $POSTGRES_USER $POSTGRES_DB \
  | gzip > backup-$(date +%F).sql.gz

rsync -a /mnt/music/ backups-host:/path/to/music/
```

## Development

Each project is self-contained with its own README, but the usual loop is:

```sh
# 1. Postgres + backend
docker run --rm -e POSTGRES_PASSWORD=mlib -e POSTGRES_USER=mlib -e POSTGRES_DB=mlib -p 5432:5432 postgres:16
cd backend
DATABASE_URL=postgres://mlib:mlib@localhost:5432/mlib?sslmode=disable COOKIE_SECURE=false go run ./cmd/server

# 2. Web app (proxies /api to localhost:8080)
cd frontend
npm install
npm run dev

# 3. Mobile app
cd mobile
npm install   # postinstall syncs core/ into packages/
npm run start
```

Shared client logic lives in [`core/`](core/). The web app imports it directly
from source; the mobile app uses a synced copy under
`mobile/packages/music-library-core` — run `npm run sync:core` in `mobile/`
after changing core.

## Repository layout

```
docker-compose.yml   Postgres + hifi-api + backend + frontend
.env.example         all deployment knobs, copy to .env
docs/                nginx site-config example for host-level proxying
backend/             Go API server (own Dockerfile)
core/                shared TypeScript core package
frontend/            web + Electron client (Dockerfile builds with repo root as context)
mobile/              Expo app
```

Runtime data (`./pgdata`, `./tidal-hifi`) is created next to the compose file
and gitignored. The transcode/preview cache lives in the `transcode-cache`
named Docker volume (a bind mount would inherit host ownership, which the
container's non-root user can't write to).

CI ([.github/workflows/ci.yml](.github/workflows/ci.yml)) runs on pull requests
targeting `main` and on pushes to `main`: backend `gofmt`/`vet`/`build`/`test`,
`core` lint + typecheck + vitest, `frontend` lint + typecheck + build, and
`mobile` vitest plus a check that the vendored core copy matches `core/`.
Docker images are published to GHCR only on pushes to `main` and on version
tags.
