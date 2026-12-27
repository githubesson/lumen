import { useEffect, useState } from "react";
import { useOutletContext } from "react-router-dom";
import { api, errorMessage, type PendingInvite } from "../api";
import { Button } from "../components/Button";
import DataState from "../components/DataState";
import PageHeader from "../components/PageHeader";
import type { ApiResource } from "../lib/useApiResource";
import { fmtDate } from "../lib/format";
import { usePlaylists } from "../context/Playlists";

export default function PendingInvites() {
  const { reload: reloadPlaylists } = usePlaylists();
  const {
    data: rows,
    error: loadError,
    loading,
    reload,
    update,
  } = useOutletContext<ApiResource<PendingInvite[]>>();
  // Revalidate on visits, sharing any request already in flight in Shell.
  const [refreshOnMount] = useState(!loading);
  useEffect(() => {
    if (refreshOnMount) void reload();
  }, [refreshOnMount, reload]);
  const [actionError, setActionError] = useState<string | null>(null);
  const error = actionError ?? loadError;

  const respond = async (id: string, action: "accept" | "decline") => {
    setActionError(null);
    try {
      if (action === "accept") {
        await api.acceptInvite(id);
        void reloadPlaylists();
      } else {
        await api.declineInvite(id);
      }
      update((current) => current?.filter((row) => row.playlist_id !== id) ?? null);
      await reload();
    } catch (err) {
      setActionError(errorMessage(err, `Failed to ${action}.`));
    }
  };

  return (
    <div className="view">
      <PageHeader
        title="Playlist invites"
        count={rows ? `${rows.length} pending` : "—"}
      />

      <p style={{ color: "var(--muted-foreground)", fontSize: 14, marginTop: 8, maxWidth: "60ch" }}>
        Other users can invite you to their collaborative playlists. Accepted
        playlists show up in your sidebar; declined invites are dismissed silently.
      </p>

      <DataState
        data={rows}
        error={error}
        empty={(data) => data.length === 0}
        emptyState={
          <p style={{ marginTop: 20, color: "var(--muted-foreground)", fontSize: 14 }}>
            No pending invites.
          </p>
        }
        style={{ marginTop: 16 }}
      >
        {(invites) => (
          <div className="surface" style={{ marginTop: 20 }}>
            {invites.map((inv) => (
              <PendingInviteRow
                key={inv.playlist_id}
                invite={inv}
                onAccept={(id) => void respond(id, "accept")}
                onDecline={(id) => void respond(id, "decline")}
              />
            ))}
          </div>
        )}
      </DataState>
    </div>
  );
}

function PendingInviteRow({
  invite,
  onAccept,
  onDecline,
}: {
  invite: PendingInvite;
  onAccept: (id: string) => void;
  onDecline: (id: string) => void;
}) {
  return (
    <div
      style={{
        display: "flex",
        alignItems: "center",
        gap: 16,
        padding: "14px 18px",
        borderTop: "1px solid var(--border)",
        flexWrap: "wrap",
      }}
    >
      <div style={{ flex: 1, minWidth: 0 }}>
        <div style={{ fontSize: 14, fontWeight: 500, color: "var(--foreground)" }}>
          {invite.playlist_name}
        </div>
        <div
          className="mono"
          style={{ fontSize: 12, color: "var(--muted-foreground)" }}
        >
          {invite.owner_name} invited you as {invite.role} ·{" "}
          {fmtDate(invite.invited_at)}
        </div>
      </div>
      <div style={{ display: "flex", gap: 8 }}>
        <Button
          size="sm"
          variant="primary"
          onClick={() => void onAccept(invite.playlist_id)}
        >
          Accept
        </Button>
        <Button
          size="sm"
          variant="ghost"
          onClick={() => void onDecline(invite.playlist_id)}
        >
          Decline
        </Button>
      </div>
    </div>
  );
}
