# Playback WebSocket protocol

Playback across one account’s devices uses the following endpoint. For shared playback across accounts, see [Listening rooms](listening-rooms.md).

```text
GET /api/activity/ws?device_id=<stable-device-id>
protocol: 1
```

The session cookie authenticates the connection. Every message is scoped to
that session's user, and a device can only address another online device for
the same user. Existing activity-only clients remain compatible: server
message types they do not recognize are safe to ignore.

Every client message carries a monotonically increasing `revision` for that
connection. Replayed or out-of-order revisions are ignored.

Two optional query parameters opt a client into newer behavior. Servers that
do not know them ignore them.

- `queue_delta=1`: [send each queue once](#queues) instead of in every
  snapshot.
- `page_id=<id>`: this client is a [browser tab](#browser-tabs), and other tabs
  may use the same device ID.

### Browser tabs

The tabs of one browser share a stored device ID, but each has its own player,
so each is a device of its own. A tab sends a `page_id` that is unique to the
loaded page and stays the same across its reconnects:

- The first tab keeps the stored ID.
- A tab that connects while another holds the ID is closed with code `4001`.
  The close reason is an unused ID, such as `<device-id>~2`. The tab reconnects
  with it right away and keeps it until the page is reloaded, without storing
  it. Tabs opened together may be offered the same ID; the later one is offered
  the next.
- The same page reconnecting replaces its previous connection, which may not
  have timed out yet.
- When a tab closes, its ID is free again at once. After an unclean disconnect
  it is freed by the ping timeout, within about 35 seconds. The other tabs keep
  the IDs they have.

Without `page_id` (the apps, and web pages loaded before it existed) the newest
connection always takes over the device ID. If it takes over from a tab that
did send one, that tab gets the `4001` close and moves to a free ID.

## Activity messages

Existing clients publish playback state with `activity.update` and remove it
with `activity.clear`. The server sends a personalized `activity.snapshot`
that excludes the receiving device.

```json
{
  "type": "activity.update",
  "protocol": 1,
  "revision": 1,
  "activity": {
    "device_id": "desktop-id",
    "device_name": "Desktop",
    "track_id": "track-id",
    "title": "Track title",
    "position_sec": 12,
    "is_playing": true,
    "volume": 0.65,
    "muted": false
  }
}
```

`volume` and `muted` are optional for older publishers. Updated clients send
them on connection and whenever output volume changes, allowing controllers to
reconcile their controls with the target's authoritative state.

## Device registration

Updated clients opt into device discovery and remote control after connecting:

```json
{
  "type": "device.hello",
  "protocol": 1,
  "revision": 1,
  "device_name": "Desktop",
  "capabilities": ["playback", "seek", "volume", "queue"],
  "control_enabled": true
}
```

Supported capabilities are:

- `playback`: `play_track`, `set_playing`, `next`, and `previous`
- `seek`: `seek`
- `volume`: `set_volume` and `set_muted`
- `queue`: `set_shuffle` and `set_repeat`

Only connections that sent `device.hello` appear in `devices.snapshot`.
Activity-only clients continue to work but are not remotely controllable.

```json
{
  "type": "devices.snapshot",
  "protocol": 1,
  "devices": [
    {
      "device_id": "desktop-id",
      "device_name": "Desktop",
      "online": true,
      "control_enabled": true,
      "capabilities": ["playback", "queue", "seek", "volume"],
      "connected_at": "2026-07-11T10:00:00Z",
      "activity": null
    }
  ]
}
```

### Queues

A device may add a `queue` to `activity.update`: up to 50 tracks around the
current one, resent only when it changes. An omitted queue means it is
unchanged. `devices.snapshot` then carries it in that device's entry:

- A client's own entry never has a `queue`.
- With `queue_delta=1`, a queue is sent once per connection and again whenever
  it changes. In between, the entry has `"queue_unchanged": true` and the client
  keeps the queue it has. An entry with neither field has no queue.
- Without `queue_delta=1`, every snapshot has every other device's full queue,
  because older clients read a missing queue as an empty one.

The snapshot is refreshed when devices connect, announce, disconnect, or
publish activity. Online presence is intentionally ephemeral and in-memory;
playback activity remains durable in PostgreSQL.

Socket writers share a recent-activity database snapshot for each connected
user. Activity updates and clears invalidate it before notifying clients;
concurrent readers share the next load. The cache expires after five seconds
and is removed when the user's last connection closes. Each response still
filters expired activity and excludes its receiving device where appropriate.
The existing periodic session checks and database refreshes remain in place.

## Commands

The controller sends a UUID command ID, target device ID, action, and strictly
validated arguments:

```json
{
  "type": "playback.command",
  "protocol": 1,
  "revision": 2,
  "command_id": "5f1d8534-5f14-4ef3-ae47-a91fa6107cb8",
  "target_device_id": "desktop-id",
  "action": "set_playing",
  "args": { "playing": false }
}
```

The target receives the authoritative source and target IDs:

```json
{
  "type": "playback.command",
  "protocol": 1,
  "command_id": "5f1d8534-5f14-4ef3-ae47-a91fa6107cb8",
  "source_device_id": "phone-id",
  "target_device_id": "desktop-id",
  "action": "set_playing",
  "args": { "playing": false }
}
```

Supported actions and arguments:

| Action | Arguments |
| --- | --- |
| `play_track` | `{ "track": TrackListItem, "queue": TrackListItem[1..50] }` |
| `set_playing` | `{ "playing": boolean }` |
| `next` | `{}` |
| `previous` | `{}` |
| `seek` | `{ "position_sec": 0..86400 }` |
| `set_volume` | `{ "volume": 0..1 }` |
| `set_muted` | `{ "muted": boolean }` |
| `set_shuffle` | `{ "shuffle": boolean }` |
| `set_repeat` | `{ "repeat": "off" | "all" | "one" }` |

For Song Radio, `play_track` can also include `"radio": { "seed": "tidal:9", "next_page": 1 }`.
The seed is the original station track even if a different row was selected.
The target starts in order and fetches subsequent pages from the discovery API
as its queue runs low. Older players only play the initial window.

After executing the command, the target acknowledges it:

```json
{
  "type": "playback.command_result",
  "protocol": 1,
  "revision": 3,
  "command_id": "5f1d8534-5f14-4ef3-ae47-a91fa6107cb8",
  "status": "applied"
}
```

Targets may return `applied`, `rejected`, or `unsupported`. The server may
return `offline`, `busy`, `pending`, or `timeout`. Results sent to the
controller include both source and target device IDs plus an optional `error`.

Command IDs are deduplicated for two minutes. Commands are never persisted or
replayed to offline devices. An online target has ten seconds to acknowledge a
command before the controller receives `timeout`. A source connection may send
at most 30 commands per second.

## Deployment constraint

Device routing is currently held in the backend process. Run one backend
replica. Before horizontally scaling, move presence and command delivery to a
shared transport such as Redis Pub/Sub or Postgres `LISTEN/NOTIFY`.
