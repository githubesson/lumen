import { useContext, useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { Check, Copy, Headphones, UsersRound } from "lucide-react";
import type { ListeningRoom } from "@music-library/core/player/listening-room";
import { ListeningRoomContext } from "../context/ListeningRoom";
import { copyText } from "../lib/clipboard";
import { useCopiedFlag } from "../lib/useCopiedFlag";
import { Button } from "./Button";
import { DialogShell } from "./DialogShell";
import ErrorBanner from "./ErrorBanner";
import { Field, TextInput } from "./Field";

export default function ListeningRoomButton() {
  const room = useContext(ListeningRoomContext);
  const [open, setOpen] = useState(false);
  const content = useRef<HTMLDivElement>(null);
  useEffect(() => {
    // Creating or leaving replaces the button that had keyboard focus.
    if (open && document.activeElement === document.body) content.current?.focus();
  }, [open, room?.role]);
  if (!room) return null;
  const title = room.role === "host" ? "Hosting a listening room"
    : room.role === "guest" ? "In a listening room" : "Listening room";
  return (
    <>
      <button
        type="button"
        title={title}
        aria-label={title}
        aria-haspopup="dialog"
        aria-expanded={open}
        className={"iconbtn" + (room.role ? " active" : "")}
        onClick={() => setOpen(true)}
      >
        <UsersRound className="size-4" aria-hidden="true" />
      </button>
      {createPortal(
        <DialogShell open={open} title="Listening room" maxWidth={400} onClose={() => setOpen(false)}>
          <div ref={content} tabIndex={-1} className="grid gap-4 overflow-auto p-4 text-sm">
            {room.role ? <ActiveRoom room={room} /> : <JoinRoom room={room} />}
            {room.error && <ErrorBanner message={room.error} />}
          </div>
        </DialogShell>,
        document.body,
      )}
    </>
  );
}

function JoinRoom({ room }: { room: ListeningRoom }) {
  const [code, setCode] = useState("");
  return (
    <>
      <p className="text-muted-foreground">
        Play music together on this server. The host chooses each song and controls playback.
      </p>
      <Button variant="primary" leadingIcon={<Headphones className="size-4" />} onClick={room.create}>
        Start a room
      </Button>
      <form className="flex items-end gap-2" onSubmit={(event) => {
        event.preventDefault();
        room.join(code);
      }}>
        <div className="min-w-0 flex-1">
          <Field label="Room code">
            <TextInput
              className="font-mono"
              value={code}
              autoComplete="off"
              spellCheck={false}
              maxLength={12}
              placeholder="8 characters"
              onChange={(event) => setCode(event.target.value.toUpperCase())}
            />
          </Field>
        </div>
        <Button type="submit" disabled={!code.trim()}>Join</Button>
      </form>
    </>
  );
}

function ActiveRoom({ room }: { room: ListeningRoom }) {
  const host = room.role === "host";
  const { copied, flash } = useCopiedFlag(1800);
  const [copyFailed, setCopyFailed] = useState(false);
  const status = room.status === "connecting" ? "Connecting…"
    : room.status === "reconnecting" ? "Reconnecting…"
    : !room.hostOnline ? "Waiting for the host to reconnect…"
    : room.pausedLocally ? "Paused on this device"
    : (host ? "Hosting" : "Listening together") + " · " + room.count + (room.count === 1 ? " person" : " people");
  return (
    <>
      <div role="status" className="font-medium">{status}</div>
      {host && room.code && (
        <>
          <p className="text-muted-foreground">
            Share this code with people on your server. Use the player as usual. Personal uploads stay private.
          </p>
          <div className="flex items-center justify-between gap-2">
            <code className="select-all font-mono text-xl">{room.code}</code>
            <Button
              leadingIcon={copied ? <Check className="size-4" /> : <Copy className="size-4" />}
              onClick={async () => {
                const ok = await copyText(room.code);
                setCopyFailed(!ok);
                if (ok) flash();
              }}
            >
              {copied ? "Copied" : "Copy code"}
            </Button>
          </div>
          {copyFailed && <ErrorBanner message="Select the code to copy it manually." />}
        </>
      )}
      {!host && room.status === "connected" && (
        <p className="text-muted-foreground">
          The host controls playback. You can pause on this device and catch up when you’re ready.
        </p>
      )}
      <div className="flex justify-end gap-2">
        <Button onClick={room.leave}>
          {room.status === "connecting" ? "Cancel" : host && room.status === "reconnecting" ? "Stop reconnecting" : host ? "End room" : "Leave room"}
        </Button>
        {!host && room.hostOnline && <Button variant="primary" onClick={room.resync}>Catch up</Button>}
      </div>
    </>
  );
}
