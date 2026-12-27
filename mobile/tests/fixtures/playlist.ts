import type { Playlist } from "@music-library/core";

export function playlist(id: string, name: string, extra: Partial<Playlist> = {}): Playlist {
  return {
    id,
    owner_id: "u1",
    name,
    visibility: "private",
    is_smart: false,
    effective_role: "owner",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...extra,
  };
}
