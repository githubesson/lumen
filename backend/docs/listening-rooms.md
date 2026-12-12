# Listening rooms

In the web or desktop app, open **Listening room** in the top bar. On mobile,
choose **Listen together** on Home. Start a room and give the eight-character
code to another signed-in user on the same server. Guests enter the code to
join. The host can close the dialog and use the normal player to choose songs,
seek, pause and resume. Each guest can set their own volume, pause locally and
use **Catch up** to rejoin the host's current position.

A room lasts until the host leaves or loses their connection for 45 seconds.
A guest can leave and rejoin with the same code while the room is active.
Anyone signed in with the code can join, up to 64 connected devices including
the host. To retire a code, end the room and start a new one.

## Running the server

Proxy WebSocket upgrades for `/api/rooms/ws` as well as `/api/activity/ws`.
Both endpoints use session cookies. The room code and host reconnect secret
travel inside the WebSocket, so keep frame contents out of logs. Run rooms on
a single backend instance. A server restart clears active rooms.

Each guest streams the current track from Lumen under their own account.
The room shares a track ID and playback position. Personal uploads stay
private. The host's queue, volume and account details stay local to their
account. Guests with an unavailable track can retry or wait for the next one.
Clients correct drift as updates arrive. Network delay and audio buffering
can still cause a short difference between devices.

## WebSocket messages

Send a JSON object in each frame. Open with one of these messages.

| First message | Effect |
| --- | --- |
| `{"type":"create"}` | Create the room and become its host. |
| `{"type":"join","code":"LUMEN234"}` | Join as a listener. |
| `{"type":"restore","code":"LUMEN234","secret":"…"}` | Restore the host connection for the same signed-in account. |

The server sends the current state on connection and when membership or
playback changes. Only the host also receives the reconnect `secret`.

```json
{"type":"state","code":"LUMEN234","count":2,"hostOnline":true,"trackId":"tidal:123456","position":42.25,"playing":true}
```

The host sends `{"type":"update","trackId":"tidal:123456","position":42.25,"playing":true}`
on a track change, pause, resume or seek and every three seconds. Positions
are in seconds. An empty track ID means there is no shared track. Both roles
send `{"type":"leave"}` to leave intentionally. A host leaving ends the room
for everyone. The server reports `ended`, `unavailable` or `unauthorized` in
the final frame's `type` when the room closes, entry fails or a session expires.
