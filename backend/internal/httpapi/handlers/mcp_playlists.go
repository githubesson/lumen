package handlers

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/trackref"
)

type mcpPage struct {
	Offset int `json:"offset,omitempty" jsonschema:"Zero-based offset in visible results."`
	Limit  int `json:"limit,omitempty" jsonschema:"Page size from 1 to 100, default 50."`
}

func (p mcpPage) pageSize() (int, error) {
	if p.Offset < 0 || p.Limit < 0 || p.Limit > 100 {
		return 0, errors.New("use a nonnegative offset and a limit from 1 to 100")
	}
	if p.Limit == 0 {
		p.Limit = 50
	}
	return p.Limit, nil
}

func (h *MCP) listPlaylists(ctx context.Context, c *mcpCaller, in mcpPage) (any, error) {
	limit, err := in.pageSize()
	if err != nil {
		return nil, err
	}
	ps, err := h.Playlists.Store.ListForUser(ctx, c.user.ID, nil)
	if err != nil {
		return nil, mcpStoreError(err)
	}
	start := min(in.Offset, len(ps))
	end := min(start+limit, len(ps))
	out := make([]playlistResp, 0, end-start)
	for _, p := range ps[start:end] {
		row := toPlaylistResp(&p.Playlist, p.EffectiveRole)
		row.OwnerName = p.OwnerName
		out = append(out, row)
	}
	return map[string]any{"playlists": out, "total": len(ps)}, nil
}

type mcpPlaylist struct {
	PlaylistID string `json:"playlist_id"`
	mcpPage
}

func (h *MCP) getPlaylist(ctx context.Context, c *mcpCaller, in mcpPlaylist) (any, error) {
	id, err := uuid.Parse(in.PlaylistID)
	if err != nil {
		return nil, errors.New("invalid playlist ID")
	}
	p, err := h.Playlists.Store.GetForUser(ctx, id, c.user.ID)
	if err != nil {
		return nil, mcpStoreError(err)
	}
	limit, err := in.pageSize()
	if err != nil {
		return nil, err
	}
	rows, err := h.Playlists.Store.TrackPage(ctx, id, c.user.ID, limit+1, in.Offset, nil)
	if err != nil {
		return nil, mcpStoreError(err)
	}
	out := map[string]any{"playlist": toPlaylistResp(&p.Playlist, p.EffectiveRole)}
	if len(rows) > limit {
		out["next_offset"] = in.Offset + limit
		rows = rows[:limit]
	}
	tracks := make([]map[string]any, 0, len(rows))
	for _, t := range rows {
		tracks = append(tracks, map[string]any{
			"position": t.Position, "track_id": trackref.Canonical(t.Source, t.TrackID, t.ExternalID),
			"title": t.Title, "artist": t.Artist, "album_title": t.AlbumTitle, "duration_ms": t.DurationMS,
		})
	}
	out["tracks"] = tracks
	return out, nil
}

type mcpCreate struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

func (h *MCP) createPlaylist(ctx context.Context, c *mcpCaller, in mcpCreate) (any, error) {
	name := strings.TrimSpace(in.Name)
	if !dbtext.Valid(name) || !dbtext.Valid(in.Description) {
		return nil, errors.New("playlist name and description must be valid text without NUL characters")
	}
	if name == "" || len(name) > maxJSONStringBytes || len(in.Description) > maxJSONStringBytes {
		return nil, errors.New("provide a name and optional description up to 64 KiB each")
	}
	p, err := h.Playlists.Store.Create(ctx, c.user.ID, name, in.Description, playlists.VisibilityPrivate)
	if err != nil {
		return nil, mcpStoreError(err)
	}
	return toPlaylistResp(p, "owner"), nil
}

func (h *MCP) editablePlaylist(ctx context.Context, c *mcpCaller, raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.New("invalid playlist ID")
	}
	role, err := h.Playlists.Store.EffectiveRole(ctx, id, c.user.ID)
	if err != nil {
		return uuid.Nil, mcpStoreError(err)
	}
	switch role {
	case "owner", "editor":
		return id, nil
	case "":
		return uuid.Nil, mcpStoreError(playlists.ErrNotFound)
	default:
		return uuid.Nil, errors.New("playlist is read-only")
	}
}

type mcpTracks struct {
	PlaylistID string   `json:"playlist_id"`
	TrackIDs   []string `json:"track_ids" jsonschema:"For additions use search or get_playlist. For reordering use the exact track IDs from all pages of get_playlist, preserving duplicates."`
}

// Parse before resolving saved copies. An escaped NUL in a TIDAL ID must
// never be carried through to the entry's original remote ID.
func playlistRef(raw string) (trackref.Ref, error) {
	ref, err := trackref.Parse(raw)
	if err != nil || !dbtext.Valid(ref.ID) {
		return trackref.Ref{}, mcpStoreError(errBadTrackRef)
	}
	return ref, nil
}

func (h *MCP) addTracks(ctx context.Context, c *mcpCaller, in mcpTracks) (any, error) {
	if len(in.TrackIDs) == 0 || len(in.TrackIDs) > maxPlaylistTrackAddBatch {
		return nil, errors.New("provide 1–1000 track IDs")
	}
	id, err := h.editablePlaylist(ctx, c, in.PlaylistID)
	if err != nil {
		return nil, err
	}
	for _, raw := range in.TrackIDs {
		if _, err := playlistRef(raw); err != nil {
			return nil, err
		}
	}
	p := h.Playlists
	rows, err := resolveTrackEntries(ctx, p.Library, p.TIDAL, c.user.ID, in.TrackIDs, true)
	if err != nil {
		return nil, mcpStoreError(err)
	}
	if err := p.appendEntries(ctx, id, c.user.ID, rows); err != nil {
		return nil, mcpStoreError(err)
	}
	return map[string]int{"added": len(rows)}, nil
}

type mcpRemove struct {
	PlaylistID string `json:"playlist_id"`
	Position   int    `json:"position" jsonschema:"Exact zero-based position returned by get_playlist. Positions can have gaps."`
	TrackID    string `json:"track_id" jsonschema:"Track ID at this position, to guard against stale edits."`
}

func (h *MCP) removeTrack(ctx context.Context, c *mcpCaller, in mcpRemove) (any, error) {
	if in.Position < 0 || in.Position > math.MaxInt32 {
		return nil, errors.New("invalid position")
	}
	id, err := h.editablePlaylist(ctx, c, in.PlaylistID)
	if err != nil {
		return nil, err
	}
	ref, err := playlistRef(in.TrackID)
	if err != nil {
		return nil, err
	}
	store := h.Playlists.Store
	ids, err := store.EntryIDs(ctx, id, c.user.ID, []trackref.Ref{ref})
	if err == nil {
		err = store.RemoveMatchingTrack(ctx, id, in.Position, ids[0])
	}
	if errors.Is(err, playlists.ErrNotFound) {
		return nil, errors.New("entry no longer matches, refresh with get_playlist")
	}
	if err != nil {
		return nil, mcpStoreError(err)
	}
	return map[string]int{"removed_position": in.Position}, nil
}

func (h *MCP) reorder(ctx context.Context, c *mcpCaller, in mcpTracks) (any, error) {
	id, err := h.editablePlaylist(ctx, c, in.PlaylistID)
	if err != nil {
		return nil, err
	}
	refs := make([]trackref.Ref, len(in.TrackIDs))
	for i, raw := range in.TrackIDs {
		refs[i], err = playlistRef(raw)
		if err != nil {
			return nil, err
		}
	}
	store := h.Playlists.Store
	ids, err := store.EntryIDs(ctx, id, c.user.ID, refs)
	if err == nil {
		err = store.ReplaceOrder(ctx, id, c.user.ID, ids)
	}
	if errors.Is(err, playlists.ErrNotFound) || errors.Is(err, playlists.ErrInvalidOrder) {
		return nil, errors.New("track_ids must match every visible entry, refresh with get_playlist")
	}
	if err != nil {
		return nil, mcpStoreError(err)
	}
	return map[string]int{"ordered": len(ids)}, nil
}
