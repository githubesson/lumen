import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, getBaseUrl, type TrackListItem } from "../api";
import type { AudioAdapter } from "./audio-adapter";
import type { PlayerControls, PlayerState } from "./player-core";

interface RoomPlayer {
  adapter: AudioAdapter;
  state: PlayerState;
  controls: PlayerControls;
  /** A live platform gate for socket handlers, timers and pending lookups. */
  isOffline?: () => boolean;
}

interface RoomStatus {
  role: "host" | "guest" | null;
  code: string;
  count: number;
  status: "idle" | "connecting" | "connected" | "reconnecting";
  error: string | null;
  hostOnline: boolean;
  pausedLocally: boolean;
}

export interface ListeningRoom extends RoomStatus {
  create(): void;
  join(code: string): void;
  leave(): void;
  resync(): void;
}

const idle: RoomStatus = {
  role: null, code: "", count: 0, status: "idle", error: null,
  hostOnline: false, pausedLocally: false,
};

interface Snapshot {
  type: "state";
  code: string;
  secret?: string;
  count: number;
  hostOnline: boolean;
  trackId: string;
  position: number;
  playing: boolean;
}

function roomURL() {
  const url = new URL(`${getBaseUrl()}/api/rooms/ws`, globalThis.location?.origin);
  url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
  return url.toString();
}

// One session owns all its I/O. Disconnects, stale metadata reads and events
// from a replaced socket must never start audio in a later session.
class Session {
  private socket?: WebSocket;
  private secret?: string;
  private view: RoomStatus;
  private snapshot?: Snapshot;
  private receivedAt = 0;
  private loaded?: TrackListItem;
  private awaitingMetadata?: string;
  private lookup?: AbortController;
  private listening = false;
  private retry?: ReturnType<typeof setTimeout>;
  private heartbeat?: ReturnType<typeof setInterval>;
  private seekTimer?: ReturnType<typeof setTimeout>;
  private attempts = 0;
  private suspended = false;
  private unsubscribe: (() => void)[] = [];

  constructor(
    private readonly player: () => RoomPlayer,
    private readonly render: (status: RoomStatus) => void,
    role: "host" | "guest",
    code: string,
  ) {
    this.view = { ...idle, role, code, status: "connecting" };
    this.render(this.view);
  }

  private show(changes: Partial<RoomStatus>) {
    if (this.view.status === "idle") return;
    this.view = { ...this.view, ...changes };
    this.render(this.view);
  }

  start() {
    const { adapter } = this.player();
    if (this.view.role === "host") {
      this.unsubscribe.push(adapter.on("seeked", () => {
        // Fast scrubbing can produce dozens of events per second.
        clearTimeout(this.seekTimer);
        this.seekTimer = setTimeout(() => this.publish(), 80);
      }));
    } else {
      this.unsubscribe.push(
        adapter.on("loadedmetadata", () => {
          if (this.awaitingMetadata && this.player().state.current?.id === this.awaitingMetadata) {
            this.awaitingMetadata = undefined;
            this.align(true);
          }
        }),
        adapter.on("play", () => {
          const { state, controls } = this.player();
          this.listening = !!this.loaded && state.current?.id === this.loaded.id;
          if (this.view.pausedLocally) {
            // Play can come from the normal transport or a headset while
            // the player still holds the song that was interrupted.
            if (!this.listening) controls.pause();
            this.resync();
          } else if (this.listening && this.view.error) {
            this.show({ error: null });
          }
        }),
        adapter.on("pause", () => {
          // Respect local pauses, including system interruptions and
          // headphone disconnects, until the listener explicitly catches up.
          const atEnd = adapter.duration() > 0 && adapter.currentTime() >= adapter.duration() - 0.1;
          if (this.listening && !atEnd && this.snapshot?.playing && this.view.status === "connected") {
            this.show({ pausedLocally: true });
          }
          this.listening = false;
        }),
      );
    }
    this.connectAndMonitor();
  }

  // Keep the room code and host secret through a transient connection loss.
  // Stop retry and heartbeat timers while waiting for session revalidation.
  setSuspended(offline: boolean) {
    if (this.view.status === "idle" || this.suspended === offline) return;
    this.suspended = offline;
    if (!offline) {
      this.connectAndMonitor();
      return;
    }
    const ws = this.detachSocket();
    ws?.close();
    this.snapshot = undefined;
    this.show({ status: "reconnecting", hostOnline: false });
    if (this.view.role === "guest") this.player().controls.pause();
  }

  private connectAndMonitor() {
    this.heartbeat = setInterval(() => {
      if (this.socket && Date.now() - this.receivedAt > 15_000 &&
          (this.view.status !== "connected" || this.view.hostOnline)) {
        this.socket.close();
      } else {
        this.publish();
      }
    }, 3_000);
    this.connect();
  }

  private connect() {
    if (this.player().isOffline?.()) return;
    let ws: WebSocket;
    try {
      ws = new WebSocket(roomURL());
    } catch {
      this.stop("Could not connect to the room.");
      return;
    }
    this.socket = ws;
    this.receivedAt = Date.now();
    ws.onopen = () => {
      if (this.socket !== ws || this.player().isOffline?.()) return;
      const { role, code } = this.view;
      const type = role === "guest" ? "join" : this.secret ? "restore" : "create";
      ws.send(JSON.stringify({ type, code, secret: this.secret }));
    };
    ws.onmessage = ({ data }) => {
      if (this.socket !== ws || this.player().isOffline?.()) return;
      let msg: Snapshot | { type: "ended" | "unavailable" | "unauthorized" };
      try {
        msg = JSON.parse(data);
      } catch {
        this.stop("Unexpected room response.");
        return;
      }
      if (msg.type !== "state") {
        this.stop(msg.type === "ended" ? "The host ended the room."
          : msg.type === "unauthorized" ? "Sign in again to listen together."
          : this.view.role === "guest" ? "Room unavailable. Check the code or ask the host for a new one."
          : this.secret ? "Couldn’t reconnect to your room. Start a new room to keep listening together."
          : "Couldn’t start a room. End another room or try again later.");
        return;
      }
      this.receivedAt = Date.now();
      this.attempts = 0;
      const first = this.view.status !== "connected";
      if (first || msg.count !== this.view.count || msg.hostOnline !== this.view.hostOnline) {
        this.show({ status: "connected", code: msg.code, count: msg.count, hostOnline: msg.hostOnline });
      }
      if (this.view.role === "host") {
        this.secret = msg.secret;
        if (first) this.publish();
      } else {
        if (first) this.player().controls.setFollowingRoom?.(true);
        this.receive(msg);
      }
    };
    ws.onclose = () => {
      if (this.socket !== ws) return;
      this.socket = undefined;
      if (this.view.status === "connecting" || this.attempts >= 8) {
        this.stop("Could not connect to the room.");
        return;
      }
      this.show({ status: "reconnecting", hostOnline: false });
      this.snapshot = undefined;
      this.lookup?.abort();
      if (this.view.role === "guest") this.player().controls.pause();
      this.retry = setTimeout(() => this.connect(), Math.min(500 * 2 ** this.attempts++, 8000));
    };
  }

  publish() {
    if (this.view.role !== "host" || this.view.status !== "connected" ||
        this.socket?.readyState !== WebSocket.OPEN || this.player().isOffline?.()) return;
    const { state, adapter } = this.player();
    const trackId = state.current?.owned ? "" : state.current?.id ?? "";
    this.socket.send(JSON.stringify({
      type: "update", trackId, playing: !!trackId && state.isPlaying,
      position: trackId ? Math.max(0, adapter.currentTime() || 0) : 0,
    }));
  }

  private receive(msg: Snapshot) {
    const changed = msg.trackId !== this.snapshot?.trackId;
    this.snapshot = msg;
    if (changed) {
      this.lookup?.abort();
      this.loaded = undefined;
      this.listening = false;
      this.player().controls.pause();
      this.show({ error: null });
      if (msg.trackId) this.load(msg.trackId);
    } else {
      this.align();
    }
  }

  private load(id: string) {
    if (this.player().isOffline?.()) return;
    this.lookup?.abort();
    const read = new AbortController();
    this.lookup = read;
    // The host never supplies a URL, cover or metadata. Resolve the ID
    // through the normal permission-checked endpoint on the guest's account.
    void api.getTrack(id, { signal: read.signal }).then((detail) => {
      if (read.signal.aborted || this.player().isOffline?.()) return;
      if (detail.unavailable) throw new Error();
      this.loaded = {
        ...detail,
        artist: detail.artists.filter((a) => a.role !== "composer").map((a) => a.name).join(", "),
      };
      this.align(true);
    }).catch(() => {
      if (!read.signal.aborted) this.show({ error: "This track is unavailable. Try catching up or wait for the next one." });
    });
  }

  private align(force = false) {
    const msg = this.snapshot;
    const { controls, state, adapter } = this.player();
    if (!msg || this.view.pausedLocally || !this.loaded || this.player().isOffline?.()) return;
    const sameTrack = state.current?.id === this.loaded.id;
    const failed = sameTrack && state.playbackError?.trackId === this.loaded.id;
    if (failed && !force) {
      this.show({ error: "Playback failed. Try catching up." });
      return;
    }
    const replaceQueue = !sameTrack || state.queue.length !== 1 || failed;
    if (replaceQueue) {
      // A new source must stay silent until it can seek. A heartbeat can
      // arrive while metadata is still loading, so remember that selection.
      if (controls.play(this.loaded, undefined, { paused: true }) === false) {
        this.show({ error: "This track cannot be played here." });
        return;
      }
      if (this.view.error) this.show({ error: null });
      if (!sameTrack || failed) {
        this.awaitingMetadata = this.loaded.id;
        return;
      }
    }
    // A queue-only change reuses the loaded source. No metadata follows.
    if (this.awaitingMetadata === this.loaded.id) return;
    const position = msg.position + (msg.playing ? (Date.now() - this.receivedAt) / 1000 : 0);
    if (force || Math.abs(adapter.currentTime() - position) > (msg.playing ? 0.6 : 0.1)) {
      controls.seek(Math.max(0, position));
    }
    // Calling play at the end can restart the song in the browser while
    // the host's next selection is still in flight.
    const duration = adapter.duration();
    const playing = msg.playing && !(duration > 0 && position >= duration);
    if (!playing && state.isPlaying) {
      // A projected host position can reach the end slightly before the
      // guest. The resulting pause is ours, not a local interruption.
      this.listening = false;
      controls.pause();
    }
    if (playing && (!state.isPlaying || replaceQueue)) controls.resume();
  }

  resync() {
    if (this.view.role !== "guest" || !this.snapshot?.trackId) return;
    this.show({ pausedLocally: false, error: null });
    if (this.loaded) this.align(true);
    else this.load(this.snapshot.trackId);
  }

  private detachSocket() {
    const ws = this.socket;
    this.socket = undefined;
    clearTimeout(this.retry);
    clearTimeout(this.seekTimer);
    clearInterval(this.heartbeat);
    this.lookup?.abort();
    return ws;
  }

  stop(error: string | null = null) {
    const ws = this.detachSocket();
    for (const off of this.unsubscribe) off();
    if (ws && ws.readyState === WebSocket.OPEN && !this.player().isOffline?.()) {
      ws.send(JSON.stringify({ type: "leave" }));
    }
    ws?.close();
    if (this.view.role === "guest") {
      const { controls } = this.player();
      controls.setFollowingRoom?.(false);
      if (this.view.status === "connected") controls.pause();
    } else if (!error && this.view.status === "reconnecting") {
      error = "Stopped reconnecting. The room closes 45 seconds after the server detects the disconnect.";
    }
    this.show({ ...idle, error });
  }
}

export function useListeningRoom({
  adapter, state, controls, enabled, isOffline,
}: RoomPlayer & { enabled: boolean }): ListeningRoom {
  const [view, setView] = useState(idle);
  const offline = isOffline?.() ?? false;
  const player = useRef({ adapter, state, controls, isOffline });
  const session = useRef<Session | null>(null);
  useEffect(() => {
    player.current = { adapter, state, controls, isOffline };
  }, [adapter, state, controls, isOffline]);
  useEffect(() => {
    session.current?.setSuspended(offline);
  }, [offline]);
  useEffect(() => {
    session.current?.publish();
  }, [state.current?.id, state.current?.owned, state.isPlaying]);

  const leave = useCallback(() => {
    session.current?.stop();
    session.current = null;
  }, []);
  useEffect(() => leave, [leave, enabled, adapter]);

  const start = useCallback((role: "host" | "guest", raw = "") => {
    leave();
    const code = raw.toUpperCase().replace(/[\s-]/g, "");
    if (isOffline?.()) {
      setView({ ...idle, error: "Go online to listen together." });
    } else if (!enabled) {
      setView({ ...idle, error: "Switch playback to this device first." });
    } else if (role === "guest" && !/^[A-Z2-7]{8}$/.test(code)) {
      setView({ ...idle, error: "Enter the 8-character room code." });
    } else {
      session.current = new Session(() => player.current, setView, role, code);
      session.current.start();
    }
  }, [enabled, isOffline, leave]);

  return useMemo(() => ({
    ...view,
    create: () => start("host"),
    join: (code: string) => start("guest", code),
    leave,
    resync: () => session.current?.resync(),
  }), [view, start, leave]);
}
