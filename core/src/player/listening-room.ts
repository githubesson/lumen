import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, getBaseUrl, type TrackListItem } from "../api";
import type { AudioAdapter } from "./audio-adapter";
import type { PlayerControls, PlayerState } from "./player-core";

interface RoomPlayer {
  adapter: AudioAdapter;
  state: PlayerState;
  controls: PlayerControls;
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
  const url = new URL("/api/rooms/ws", getBaseUrl() || globalThis.location?.origin);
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
  private lookup?: AbortController;
  private listening = false;
  private retry?: ReturnType<typeof setTimeout>;
  private heartbeat?: ReturnType<typeof setInterval>;
  private seekTimer?: ReturnType<typeof setTimeout>;
  private attempts = 0;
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
        adapter.on("loadedmetadata", () => this.align()),
        adapter.on("play", () => {
          if (this.loaded && this.player().state.current?.id === this.loaded.id) {
            this.listening = true;
            if (this.view.pausedLocally) this.resync();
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
      if (this.socket !== ws) return;
      const { role, code } = this.view;
      const type = role === "guest" ? "join" : this.secret ? "restore" : "create";
      ws.send(JSON.stringify({ type, code, secret: this.secret }));
    };
    ws.onmessage = ({ data }) => {
      if (this.socket !== ws) return;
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
        this.socket?.readyState !== WebSocket.OPEN) return;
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
    this.lookup?.abort();
    const read = new AbortController();
    this.lookup = read;
    // The host never supplies a URL, cover or metadata. Resolve the ID
    // through the normal permission-checked endpoint on the guest's account.
    void api.getTrack(id, { signal: read.signal }).then((detail) => {
      if (read.signal.aborted) return;
      if (detail.unavailable) throw new Error();
      this.loaded = {
        ...detail,
        artist: detail.artists.filter((a) => a.role !== "composer").map((a) => a.name).join(", "),
      };
      this.align();
    }).catch(() => {
      if (!read.signal.aborted) this.show({ error: "This track is unavailable. Try catching up or wait for the next one." });
    });
  }

  private align(force = false) {
    const msg = this.snapshot;
    const { controls, state, adapter } = this.player();
    if (!msg || this.view.pausedLocally || !this.loaded) return;
    const sameTrack = state.current?.id === this.loaded.id;
    const replaceQueue = !sameTrack || state.queue.length !== 1;
    if (replaceQueue) {
      // Replace the guest's old queue, even when it contains the same song.
      if (controls.play(this.loaded, undefined, { paused: !msg.playing }) === false) {
        this.show({ error: "This track cannot be played here." });
        return;
      }
      // A new source aligns when its metadata arrives. The player reuses
      // an already loaded source, so no event will follow a queue-only change.
      if (!sameTrack) return;
    }
    const position = msg.position + (msg.playing ? (Date.now() - this.receivedAt) / 1000 : 0);
    if (force || Math.abs(adapter.currentTime() - position) > (msg.playing ? 0.6 : 0.1)) {
      controls.seek(Math.max(0, position));
    }
    if (replaceQueue) return; // play() already set the requested transport state.
    if (!msg.playing && state.isPlaying) controls.pause();
    if (msg.playing && !state.isPlaying) {
      if (state.playbackError && !force) {
        this.show({ error: "Playback failed. Try catching up." });
      } else {
        controls.resume();
      }
    }
  }

  resync() {
    if (this.view.role !== "guest" || !this.snapshot?.trackId) return;
    this.show({ pausedLocally: false, error: null });
    if (this.loaded) this.align(true);
    else this.load(this.snapshot.trackId);
  }

  stop(error: string | null = null) {
    const ws = this.socket;
    this.socket = undefined;
    clearTimeout(this.retry);
    clearTimeout(this.seekTimer);
    clearInterval(this.heartbeat);
    this.lookup?.abort();
    for (const off of this.unsubscribe) off();
    if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "leave" }));
    ws?.close();
    if (this.view.role === "guest" && this.view.status === "connected") this.player().controls.pause();
    this.show({ ...idle, error });
  }
}

export function useListeningRoom({
  adapter, state, controls, enabled,
}: RoomPlayer & { enabled: boolean }): ListeningRoom {
  const [view, setView] = useState(idle);
  const player = useRef({ adapter, state, controls });
  const session = useRef<Session | null>(null);
  useEffect(() => {
    player.current = { adapter, state, controls };
  }, [adapter, state, controls]);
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
    if (!enabled) {
      setView({ ...idle, error: "Switch playback to this device first." });
    } else if (role === "guest" && !/^[A-Z2-7]{8}$/.test(code)) {
      setView({ ...idle, error: "Enter the 8-character room code." });
    } else {
      session.current = new Session(() => player.current, setView, role, code);
      session.current.start();
    }
  }, [enabled, leave]);

  return useMemo(() => ({
    ...view,
    create: () => start("host"),
    join: (code: string) => start("guest", code),
    leave,
    resync: () => session.current?.resync(),
  }), [view, start, leave]);
}
