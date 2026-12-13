# Connect an MCP client to Lumen

Open **Settings → Connections** and copy the **MCP server** URL. Create
an [API key](api-keys.md) for the client or use an existing key. Set the
client's transport to **Streamable HTTP**, paste the URL and put the key
in the bearer token field. For clients that take custom headers, use
`Authorization: Bearer <key>` on every request.

The URL looks like `https://music.example.com/api/mcp`. Keep the key out
of the URL and prompts. Use HTTPS outside localhost. A client with the key
can also call the regular API with your permissions, including admin access
if you're an admin. Use a separate key per client so you can revoke it
independently. The server checks the key on every request and ignores
session cookies for MCP.

The endpoint runs inside the existing Go backend. Reverse proxies should
forward `/api/mcp` and preserve Host, Authorization, Accept and MCP headers.
If the proxy connects over loopback, list the exact public Host in
`PUBLIC_HOSTS`, including the port if the proxy sends it.

The server replies to POST with JSON and has no standalone event stream. A
browser GET won't open a setup page. Clients must support a bearer key
or custom headers. There is no OAuth sign-in flow. Send one JSON-RPC
message per POST. Batches are rejected, including for discovery. Use
a desktop or server-side client, since Lumen refuses
cross-origin requests from web pages.

## Tools

| Tool | Arguments and behavior |
| --- | --- |
| `search` | `query`, optional `type` (track, album, artist, all) and `source` (local, tidal, all). Defaults to local tracks. Each type and source gets up to `limit` hits (default 10, maximum 50), starting at `offset` (default 0). |
| `list_playlists` | Lists owned and shared playlists with the caller's role and a total. |
| `get_playlist` | Takes `playlist_id` and returns visible tracks in order. Pass `next_offset` as `offset` until it disappears. Both playlist reads accept `offset` and `limit` (default 50, maximum 100). |
| `create_playlist` | Creates a private playlist with `name` and an optional `description`. |
| `add_to_playlist` | Takes `playlist_id` and appends `track_ids` in order, up to 1,000 per call. Repeating a call appends another copy. |
| `remove_from_playlist` | Takes `playlist_id`, `position` and `track_id` from the same playlist row. Refresh after each removal because positions shift. |
| `reorder_playlist` | Takes `playlist_id` and the complete ordered `track_ids` from all visible pages. Preserve duplicates. A missing or extra ID fails the whole edit. |
| `get_lyrics` | Takes `title`, `artist` and optionally `album` and `duration_ms`. Returns the provider and its lyrics, including synced text when available. |
| `get_file` | Takes `track_id` and returns an authenticated download path. Local files also support byte reads. |
| `upload_file` | Imports audio into your personal library and returns a track ID. |
| `cancel_upload` | Discards an unfinished transfer by `upload_id` using the key that started it. Imported tracks stay in the library. |

Use the `id` of a track from search or the `track_id` of a playlist row,
including a `local:` or `tidal:` prefix when present. Only owners and
editors can change playlist tracks. Positions start at zero and can have
gaps because other people's personal uploads stay hidden. Removing a
playlist entry leaves the library file intact.

## Transfer audio

For local audio, call `get_file` with `max_bytes` between 1 and 524288.
Decode each `data_base64` separately. Repeat with `offset` set to the
returned `next_offset` until `complete` is true. Pass the original
`file_version` on each subsequent read so Lumen can reject the request
if the playback file changes. Omit `max_bytes` to get metadata without
reading audio into the conversation.

For whole files, resolve `download_path` on the same Lumen server and send
the same bearer header in a GET request. This uses the app's tagged
download and also works for TIDAL tracks when configured. For the original
local bytes, use `stream_path` with optional HTTP Range headers. The
`file_size` and `file_version` describe these original bytes. Tagging can
change the download size.

For uploads, send `filename` and `data_base64`. Each call accepts up to
512 KiB of decoded audio. For larger files, include `total_bytes` from the
first call. Without it, Lumen treats the first chunk as the entire file.
Use a new UUID as `upload_id` to make the first chunk retryable,
or omit it to let Lumen generate one. On subsequent calls, repeat the
filename, total size and returned `upload_id`, and set `offset` to the
returned `next_offset`. Encode each chunk independently. The last call
returns `complete: true` and `track_id`. Files are limited to 512 MiB and
the account's normal upload quota.

If a response is lost, resend the last chunk with the same ID, offset
and bytes. This also works for a single call if you supply a UUID.
Lumen keeps the last 128 successful results with upload IDs for up to
ten minutes. If an import is interrupted, retry the same final chunk
to import the staged audio again. Starting an upload or retrying a failed
import counts against the upload rate limit. Repeating an acknowledged
chunk refreshes the idle timer without consuming another upload.
Use `cancel_upload` to free an unfinished transfer's slot immediately.

Use the same API key and backend instance throughout a transfer. Incomplete
uploads expire after ten idle minutes, one hour total or a restart.
The server allows two pending uploads per user and eight overall. If a
transfer expires, start again from byte zero. Clients with direct file
access can also use the
[API's multipart upload](api-keys.md#routes) to avoid base64 overhead.

Lumen stages pending files in the server's temporary directory. Allow up
to 4 GiB for eight simultaneous transfers. On Linux, set `TMPDIR` to a
disk-backed directory if the default temporary filesystem is small.
