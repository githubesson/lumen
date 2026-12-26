package handlers

import (
	"context"
	"errors"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/models"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/users"
)

type Playlists struct {
	Store   *playlists.Store
	Users   *users.Store
	Library *library.Store
	TIDAL   *tidal.Client
	// AutoDownload is woken when TIDAL tracks may have joined an opted-in
	// playlist. Nil disables the wake-up; the worker still polls.
	AutoDownload interface{ Kick() }
	// Covers stores and serves uploaded playlist covers the way album art
	// is. Nil disables the cover endpoints.
	Covers *Tracks
}

type playlistResp struct {
	ID          string `json:"id"`
	OwnerID     string `json:"owner_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Visibility  string `json:"visibility"`
	IsSmart     bool   `json:"is_smart"`
	// TIDALAutoDownload is true when the playlist's TIDAL tracks are being
	// saved into the library.
	TIDALAutoDownload bool   `json:"tidal_auto_download"`
	EffectiveRole     string `json:"effective_role,omitempty"`
	// CustomCover is set when the owner uploaded a cover. It changes with
	// the image, so clients put it in the cover URL to skip stale caches.
	CustomCover string `json:"custom_cover,omitempty"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	// Cover is only filled in on the list, for the sidebar and cards.
	Cover *playlistCoverResp `json:"cover,omitempty"`
	// OwnerName is the owner's username, also only on the list: the track
	// menu names the owner of a playlist someone else shared.
	OwnerName string `json:"owner_name,omitempty"`
	// ContainsTrack is only on a list asked about a track (?track_id=):
	// whether the playlist already holds it, so the add-to-playlist picker
	// can mark those.
	ContainsTrack *bool `json:"contains_track,omitempty"`
}

type playlistCoverResp struct {
	TrackID  string `json:"track_id"`
	AlbumID  string `json:"album_id,omitempty"`
	CoverURL string `json:"cover_url,omitempty"`
}

func toPlaylistCoverResp(c *playlists.PlaylistCover) *playlistCoverResp {
	if c == nil {
		return nil
	}
	out := &playlistCoverResp{TrackID: c.TrackID.String(), CoverURL: proxyRemoteCoverURL(c.CoverURL, remoteCoverWarmRow)}
	if c.AlbumID != nil {
		out.AlbumID = c.AlbumID.String()
	}
	return out
}

func toPlaylistResp(p *playlists.Playlist, role string) playlistResp {
	return playlistResp{
		ID:                p.ID.String(),
		OwnerID:           p.OwnerID.String(),
		Name:              p.Name,
		Description:       p.Description,
		Visibility:        string(p.Visibility),
		IsSmart:           p.IsSmart,
		TIDALAutoDownload: p.TIDALAutoDownload,
		EffectiveRole:     role,
		CustomCover:       coverVersion(p.CoverArtPath),
		CreatedAt:         p.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:         p.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

type createPlaylistReq struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Visibility  string `json:"visibility,omitempty"`
}

func (h *Playlists) Create(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req createPlaylistReq
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}
	vis := playlists.Visibility(req.Visibility)
	if vis != "" && vis != playlists.VisibilityPrivate && vis != playlists.VisibilityCollaborative {
		http.Error(w, "invalid visibility", http.StatusBadRequest)
		return
	}
	p, err := h.Store.Create(r.Context(), u.ID, req.Name, req.Description, vis)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, toPlaylistResp(p, "owner"))
}

func (h *Playlists) List(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	containing, ok := h.listedTrack(w, r, u.ID)
	if !ok {
		return
	}
	ps, err := h.Store.ListForUser(r.Context(), u.ID, containing)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]playlistResp, 0, len(ps))
	for _, p := range ps {
		resp := toPlaylistResp(&p.Playlist, p.EffectiveRole)
		resp.Cover = toPlaylistCoverResp(p.Cover)
		resp.OwnerName = p.OwnerName
		if containing != nil {
			resp.ContainsTrack = &p.ContainsTrack
		}
		out = append(out, resp)
	}
	writeJSON(w, http.StatusOK, out)
}

// listedTrack reads the list's optional track_id: the track row whose
// playlists the response marks with contains_track, or nil when none was
// asked about. It resolves the id the way AddTracks does, without creating a
// row for a TIDAL track: one that isn't in the library yet, like a track the
// viewer can't see, is in no playlist, so it resolves to uuid.Nil.
func (h *Playlists) listedTrack(w http.ResponseWriter, r *http.Request, viewer uuid.UUID) (*uuid.UUID, bool) {
	raw := r.URL.Query().Get("track_id")
	if raw == "" {
		return nil, true
	}
	id, err := resolveSongRowID(r.Context(), h.Library, h.TIDAL, viewer, raw, false)
	if errors.Is(err, library.ErrNotFound) {
		id, err = uuid.Nil, nil
	}
	if err != nil {
		writeTrackResolveError(w, err)
		return nil, false
	}
	return &id, true
}

func (h *Playlists) visiblePlaylist(w http.ResponseWriter, r *http.Request) (*playlists.PlaylistForUser, bool) {
	u, ok := requireUser(w, r)
	if !ok {
		return nil, false
	}
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return nil, false
	}
	p, err := h.Store.GetForUser(r.Context(), pid, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return nil, false
	}
	return p, true
}

func (h *Playlists) Get(w http.ResponseWriter, r *http.Request) {
	p, ok := h.visiblePlaylist(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, toPlaylistResp(&p.Playlist, p.EffectiveRole))
}

type updatePlaylistReq struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Visibility  string `json:"visibility"`
}

func (h *Playlists) Update(w http.ResponseWriter, r *http.Request) {
	_, pid, ok := h.requireOwner(w, r)
	if !ok {
		return
	}
	var req updatePlaylistReq
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}
	vis := playlists.Visibility(req.Visibility)
	if vis != playlists.VisibilityPrivate && vis != playlists.VisibilityCollaborative {
		http.Error(w, "invalid visibility", http.StatusBadRequest)
		return
	}
	if err := h.Store.Update(r.Context(), pid, req.Name, req.Description, vis); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Playlists) Delete(w http.ResponseWriter, r *http.Request) {
	_, pid, ok := h.requireOwner(w, r)
	if !ok {
		return
	}
	if err := h.Store.Delete(r.Context(), pid); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Cover ---

// coverVersion names an uploaded cover without exposing its storage key.
// Keys are covers/<sha256 of the image>.jpg, so the hash already changes
// with the image.
func coverVersion(key string) string {
	if key == "" {
		return ""
	}
	v := strings.TrimSuffix(path.Base(key), path.Ext(key))
	if len(v) > 16 {
		v = v[:16]
	}
	return v
}

// Cover serves the owner's uploaded cover to anyone who can see the
// playlist. Playlists without one 404; clients use the first track's art.
func (h *Playlists) Cover(w http.ResponseWriter, r *http.Request) {
	if h.Covers == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	p, ok := h.visiblePlaylist(w, r)
	if !ok {
		return
	}
	if p.CoverArtPath == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	h.Covers.serveStorageObject(w, r, p.CoverArtPath, parseCoverMaxSize(r))
}

// PutCover replaces the playlist's cover with an uploaded image (a
// multipart form with one `file` part), normalized and stored like album
// art. Owner-only. Returns the updated playlist.
func (h *Playlists) PutCover(w http.ResponseWriter, r *http.Request) {
	u, pid, ok := h.requireOwner(w, r)
	if !ok {
		return
	}
	if h.Covers == nil || h.Covers.Ingest == nil {
		http.Error(w, "covers not available", http.StatusServiceUnavailable)
		return
	}
	data, contentType, ok := readCoverUpload(w, r)
	if !ok {
		return
	}
	key, err := h.Covers.Ingest.StoreCoverImage(r.Context(), data, contentType)
	if err != nil || key == "" {
		h.Covers.log().Error("playlist cover: storing the uploaded image failed",
			"playlist", pid, "user", u.ID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// The replaced image, if nothing else uses it, goes in the orphan sweep.
	if err := h.Store.SetCover(r.Context(), pid, key); err != nil {
		writeStoreError(w, err)
		return
	}
	h.writePlaylist(w, r, pid)
}

// DeleteCover goes back to the first track's art. Owner-only. Returns the
// updated playlist.
func (h *Playlists) DeleteCover(w http.ResponseWriter, r *http.Request) {
	_, pid, ok := h.requireOwner(w, r)
	if !ok {
		return
	}
	if err := h.Store.SetCover(r.Context(), pid, ""); err != nil {
		writeStoreError(w, err)
		return
	}
	h.writePlaylist(w, r, pid)
}

// requireRole resolves the {id} playlist and checks the caller's role on it
// is one of allowed (any role when none are given), writing the error
// response when it isn't: 404 to anyone who can't see the playlist at all,
// 403 to someone who can but lacks the role, and 500 when the lookup fails.
func (h *Playlists) requireRole(w http.ResponseWriter, r *http.Request, allowed ...string) (*models.User, uuid.UUID, bool) {
	u, pid, role := h.playlistRole(w, r, allowed...)
	return u, pid, role != ""
}

func (h *Playlists) playlistRole(w http.ResponseWriter, r *http.Request, allowed ...string) (*models.User, uuid.UUID, string) {
	u, ok := requireUser(w, r)
	if !ok {
		return nil, uuid.Nil, ""
	}
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return nil, uuid.Nil, ""
	}
	role, err := h.Store.EffectiveRole(r.Context(), pid, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return nil, uuid.Nil, ""
	}
	if role == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, uuid.Nil, ""
	}
	if len(allowed) > 0 && !slices.Contains(allowed, role) {
		msg := "forbidden"
		if len(allowed) == 1 && allowed[0] == "owner" {
			msg = "owner-only"
		}
		http.Error(w, msg, http.StatusForbidden)
		return nil, uuid.Nil, ""
	}
	return u, pid, role
}

// requireOwner is requireRole for changes only the owner may make.
func (h *Playlists) requireOwner(w http.ResponseWriter, r *http.Request) (*models.User, uuid.UUID, bool) {
	return h.requireRole(w, r, "owner")
}

func (h *Playlists) writePlaylist(w http.ResponseWriter, r *http.Request, pid uuid.UUID) {
	p, err := h.Store.Get(r.Context(), pid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toPlaylistResp(p, "owner"))
}

// --- Tracks ---

type tracksResp struct {
	TIDALQuality *playlists.QualityCheck `json:"tidal_quality_check,omitempty"`
	Tracks       []trackItem             `json:"tracks"`
	// TIDALQueued is how many TIDAL entries auto-download will save next
	// (failed ones only once their retry is due). Always sent, so clients can
	// tell an older server, which lacks it, from zero.
	TIDALQueued int `json:"tidal_queued"`
	// TIDALRetryAt is when the next failed entry is retried, so a client
	// that stopped polling knows when to look again.
	TIDALRetryAt string `json:"tidal_retry_at,omitempty"`
}

type trackItem struct {
	Position      int    `json:"position"`
	TrackID       string `json:"track_id"`
	DBTrackID     string `json:"db_track_id,omitempty"`
	TIDALOrigin   string `json:"tidal_origin,omitempty"`
	Source        string `json:"source,omitempty"`
	SourceID      string `json:"source_id,omitempty"`
	SourceAlbumID string `json:"source_album_id,omitempty"`
	Title         string `json:"title"`
	AlbumID       string `json:"album_id,omitempty"`
	AlbumTitle    string `json:"album_title,omitempty"`
	TrackNo       int    `json:"track_no,omitempty"`
	DurationMS    int    `json:"duration_ms"`
	Artist        string `json:"artist,omitempty"`
	AddedByID     string `json:"added_by_id,omitempty"`
	AddedByName   string `json:"added_by,omitempty"`
	AddedAt       string `json:"added_at"`
	PlayCount     int    `json:"play_count"`
	CoverURL      string `json:"cover_url,omitempty"`
}

func (h *Playlists) trackListRequest(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *models.User, uuid.UUID) {
	u, pid, role := h.playlistRole(w, r)
	if role == "" {
		return nil, nil, uuid.Nil
	}
	if r.URL.Query().Get("play_counts") == "1" {
		w.Header().Add("Vary", "X-Lumen-Playlist-User, X-Lumen-Playlist-Base")
		// If a proxy stripped the opt-in headers, serve the ordinary list.
		if viewer := r.Header.Get("X-Lumen-Playlist-User"); viewer != "" {
			if viewer != u.ID.String() {
				http.Error(w, "session changed", http.StatusForbidden)
				return nil, nil, uuid.Nil
			}
			w = &playlistCountWriter{w, u.ID, pid, role}
		}
	}
	return w, u, pid
}

func (h *Playlists) ListTracks(w http.ResponseWriter, r *http.Request) {
	w, u, pid := h.trackListRequest(w, r)
	if u == nil {
		return
	}
	if r.URL.Query().Get("preview") == "1" {
		h.trackPreview(w, r, pid, u.ID)
		return
	}
	tracks, queue, err := h.Store.TracksWithQueue(r.Context(), pid, u.ID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writePlaylistTracks(w, r, tracks, queue)
}

func writePlaylistTracks(w http.ResponseWriter, r *http.Request, tracks []playlists.TrackDetail, queue playlists.TIDALQueue) {
	// The tag covers visible track metadata: auto-downloads and edits can
	// change rows without changing the playlist's own updated_at timestamp.
	list := makeTracksResp(tracks, queue)
	if writeTagged(w, r, list) {
		list.warmCovers(r.Context(), tracks)
	}
}

// Only warm covers for rows sent to the client. Revalidations and removal
// receipts also build a response to hash, but send no tracks.
func (list tracksResp) warmCovers(ctx context.Context, tracks []playlists.TrackDetail) {
	for i := range tracks {
		if ctx.Err() != nil {
			return
		}
		raw := tracks[i].CoverURL
		if raw != list.Tracks[i].CoverURL && !coverCache.warm(raw, remoteCoverWarmRow) {
			return
		}
	}
}

func makeTracksResp(tracks []playlists.TrackDetail, queue playlists.TIDALQueue) tracksResp {
	out := tracksResp{Tracks: make([]trackItem, 0, len(tracks))}
	for _, t := range tracks {
		source := sourceOrLocal(t.Source)
		id, dbID, sourceID := trackResponseIDs(source, t.TrackID, t.ExternalID, true)
		ti := trackItem{
			Position:      t.Position,
			TrackID:       id,
			DBTrackID:     dbID,
			TIDALOrigin:   t.TIDALOrigin,
			Source:        source,
			SourceID:      sourceID,
			SourceAlbumID: t.ExternalAlbumID,
			Title:         t.Title,
			AlbumTitle:    t.AlbumTitle,
			TrackNo:       t.TrackNo,
			DurationMS:    t.DurationMS,
			Artist:        t.Artist,
			AddedByName:   t.AddedByName,
			AddedAt:       t.AddedAt.Format("2006-01-02T15:04:05Z07:00"),
			PlayCount:     t.PlayCount,
			CoverURL:      remoteCoverProxyPath(t.CoverURL),
		}
		if t.AlbumID != nil {
			ti.AlbumID = t.AlbumID.String()
		}
		if t.AddedBy != nil {
			ti.AddedByID = t.AddedBy.String()
		}
		out.Tracks = append(out.Tracks, ti)
	}
	out.TIDALQueued = queue.Queued
	if queue.Quality.Total > 0 {
		out.TIDALQuality = &queue.Quality
	}
	if queue.RetryAt != nil {
		out.TIDALRetryAt = queue.RetryAt.UTC().Format(time.RFC3339)
	}
	return out
}

type addTracksReq struct {
	TrackIDs []string `json:"track_ids"`
}

const maxPlaylistTrackAddBatch = 1000

func (h *Playlists) AddTracks(w http.ResponseWriter, r *http.Request) {
	u, pid, ok := h.requireRole(w, r, "owner", "editor")
	if !ok {
		return
	}
	var req addTracksReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.TrackIDs) > maxPlaylistTrackAddBatch {
		http.Error(w, "too many track_ids in one request", http.StatusBadRequest)
		return
	}
	rows, err := resolveTrackEntries(r.Context(), h.Library, h.TIDAL, u.ID, req.TrackIDs, true)
	if err != nil {
		writeTrackResolveError(w, err)
		return
	}
	if err := h.appendEntries(r.Context(), pid, u.ID, rows); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Playlists) appendEntries(ctx context.Context, pid, viewer uuid.UUID, rows []library.TrackRow) error {
	ids := make([]uuid.UUID, len(rows))
	var origins []string
	for i, row := range rows {
		ids[i] = row.ShownID
		if row.TIDALID != "" {
			if origins == nil {
				origins = make([]string, len(rows))
			}
			origins[i] = row.TIDALID
		}
	}
	if err := h.Store.AddEntries(ctx, pid, ids, origins, viewer); err != nil {
		return err
	}
	if origins != nil && h.AutoDownload != nil {
		h.AutoDownload.Kick()
	}
	return nil
}

type tidalAutoDownloadReq struct {
	Enabled *bool `json:"enabled"`
}

// SetTIDALAutoDownload turns TIDAL auto-download on or off for a playlist.
// Mounted on the admin router: downloads land in the shared library, so only
// admins may opt a playlist in, whoever owns it.
func (h *Playlists) SetTIDALAutoDownload(w http.ResponseWriter, r *http.Request) {
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	var req tidalAutoDownloadReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Enabled == nil {
		http.Error(w, "enabled required", http.StatusBadRequest)
		return
	}
	if err := h.Store.SetTIDALAutoDownload(r.Context(), pid, *req.Enabled); err != nil {
		writeStoreError(w, err)
		return
	}
	if *req.Enabled && h.AutoDownload != nil {
		h.AutoDownload.Kick()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Playlists) CheckTIDALQuality(w http.ResponseWriter, r *http.Request) {
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	check, err := h.Store.CheckTIDALQuality(r.Context(), pid)
	if errors.Is(err, playlists.ErrAutoDownloadDisabled) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if h.AutoDownload != nil {
		h.AutoDownload.Kick()
	}
	writeJSON(w, http.StatusAccepted, check)
}

// RemoveTrack answers 204, or for a client that names the list it removed the
// entry from (`base`, the ETag it was sent with) and still has the current
// one, with the ETag of what's left: the client's own copy, less that entry.
// It refuses to remove any other track than the one the client says is there
// (`track`, its db_track_id): the entries may have moved since it looked.
func (h *Playlists) RemoveTrack(w http.ResponseWriter, r *http.Request) {
	u, pid, ok := h.requireRole(w, r, "owner", "editor")
	if !ok {
		return
	}
	pos, err := strconv.Atoi(chi.URLParam(r, "pos"))
	if err != nil {
		http.Error(w, "bad position", http.StatusBadRequest)
		return
	}
	var track *uuid.UUID
	if value := r.URL.Query().Get("track"); value != "" {
		id, err := uuid.Parse(value)
		if err != nil {
			http.Error(w, "bad track", http.StatusBadRequest)
			return
		}
		track = &id
	}
	base := strongTag(r.URL.Query().Get("base"))
	var tracks []playlists.TrackDetail
	var queue, left playlists.TIDALQueue
	switch {
	case base != "":
		tracks, queue, left, err = h.Store.RemoveTrackFrom(r.Context(), pid, u.ID, pos, track)
	case track != nil:
		err = h.Store.RemoveMatchingTrack(r.Context(), pid, pos, *track)
	default:
		err = h.Store.RemoveTrackAt(r.Context(), pid, pos)
	}
	if track != nil && errors.Is(err, playlists.ErrNotFound) {
		http.Error(w, "This playlist has changed. Check it and try again.", http.StatusConflict)
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if base == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	list := makeTracksResp(tracks, queue)
	// The client's copy keeps the queue it came with.
	if _, tag, err := contentTag(list); err == nil && tag == base && reflect.DeepEqual(queue, left) && list.remove(pos) {
		if _, tag, err = contentTag(list); err == nil {
			writeJSON(w, http.StatusOK, listReceipt{ETag: tag})
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// listReceipt confirms an edit made to a known version of a list: the client
// made the same one, so its copy is now what ETag stands for.
type listReceipt struct {
	ETag   string              `json:"etag"`
	Tracks []trackListItemResp `json:"tracks,omitempty"`
}

// remove is what clients do to their copy of the list: it drops the entry at
// position and moves later ones up. False if no listed entry is there.
func (l *tracksResp) remove(position int) bool {
	at := slices.IndexFunc(l.Tracks, func(t trackItem) bool { return t.Position == position })
	if at < 0 {
		return false
	}
	l.Tracks = slices.Delete(l.Tracks, at, at+1)
	for i := at; i < len(l.Tracks); i++ {
		l.Tracks[i].Position--
	}
	return true
}

type reorderReq struct {
	TrackIDs []string `json:"track_ids"`
}

func (h *Playlists) Reorder(w http.ResponseWriter, r *http.Request) {
	u, pid, ok := h.requireRole(w, r, "owner", "editor")
	if !ok {
		return
	}
	var req reorderReq
	if !decodeJSON(w, r, &req) {
		return
	}
	// Reordering matches existing rows and must never create remote tracks.
	rows, err := resolveTrackEntries(r.Context(), h.Library, h.TIDAL, u.ID, req.TrackIDs, false)
	if err != nil {
		writeTrackResolveError(w, err)
		return
	}
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	if err := h.Store.ReplaceOrder(r.Context(), pid, u.ID, ids); err != nil {
		if errors.Is(err, playlists.ErrInvalidOrder) {
			http.Error(w, "track_ids must contain every current playlist entry exactly once", http.StatusBadRequest)
			return
		}
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Collaborators ---

type collaboratorResp struct {
	UserID     string `json:"user_id"`
	Username   string `json:"username"`
	Role       string `json:"role"`
	Status     string `json:"status"`
	InvitedAt  string `json:"invited_at"`
	AcceptedAt string `json:"accepted_at,omitempty"`
}

func toCollabResp(c playlists.Collaborator) collaboratorResp {
	cr := collaboratorResp{
		UserID:    c.UserID.String(),
		Username:  c.Username,
		Role:      string(c.Role),
		Status:    string(c.Status),
		InvitedAt: c.InvitedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
	if c.AcceptedAt != nil {
		cr.AcceptedAt = c.AcceptedAt.Format("2006-01-02T15:04:05Z07:00")
	}
	return cr
}

func (h *Playlists) ListCollaborators(w http.ResponseWriter, r *http.Request) {
	_, pid, ok := h.requireRole(w, r)
	if !ok {
		return
	}
	cs, err := h.Store.ListCollaborators(r.Context(), pid)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]collaboratorResp, 0, len(cs))
	for _, c := range cs {
		out = append(out, toCollabResp(c))
	}
	writeJSON(w, http.StatusOK, out)
}

type inviteCollabReq struct {
	Username string `json:"username"`
	Role     string `json:"role"` // "viewer" | "editor"
}

func (h *Playlists) InviteCollaborator(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireUser(w, r)
	if !ok {
		return
	}
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	p, err := h.Store.Get(r.Context(), pid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if p.OwnerID != actor.ID {
		http.Error(w, "owner-only", http.StatusForbidden)
		return
	}
	if p.Visibility != playlists.VisibilityCollaborative {
		http.Error(w, "playlist is not collaborative", http.StatusBadRequest)
		return
	}

	var req inviteCollabReq
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	role := playlists.CollaboratorRole(req.Role)
	if role != playlists.RoleViewer && role != playlists.RoleEditor {
		http.Error(w, "role must be viewer or editor", http.StatusBadRequest)
		return
	}
	target, err := h.Users.ByUsername(r.Context(), req.Username)
	if err != nil {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}
	if target.ID == actor.ID {
		http.Error(w, "cannot invite yourself", http.StatusBadRequest)
		return
	}
	if err := h.Store.InviteCollaborator(r.Context(), pid, target.ID, role); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (h *Playlists) RemoveCollaborator(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireUser(w, r)
	if !ok {
		return
	}
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	uid, ok := pathUUID(w, r, "user_id")
	if !ok {
		return
	}
	p, err := h.Store.Get(r.Context(), pid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if p.OwnerID != actor.ID && actor.ID != uid {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := h.Store.RemoveCollaborator(r.Context(), pid, uid); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type setRoleReq struct {
	Role string `json:"role"`
}

func (h *Playlists) SetCollaboratorRole(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireUser(w, r)
	if !ok {
		return
	}
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	uid, ok := pathUUID(w, r, "user_id")
	if !ok {
		return
	}
	p, err := h.Store.Get(r.Context(), pid)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if p.OwnerID != actor.ID {
		http.Error(w, "owner-only", http.StatusForbidden)
		return
	}
	var req setRoleReq
	if !decodeJSON(w, r, &req) {
		return
	}
	role := playlists.CollaboratorRole(req.Role)
	if role != playlists.RoleViewer && role != playlists.RoleEditor {
		http.Error(w, "role must be viewer or editor", http.StatusBadRequest)
		return
	}
	if err := h.Store.SetCollaboratorRole(r.Context(), pid, uid, role); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Pending invites (per current user) ---

type pendingInviteResp struct {
	PlaylistID   string `json:"playlist_id"`
	PlaylistName string `json:"playlist_name"`
	OwnerID      string `json:"owner_id"`
	OwnerName    string `json:"owner_name"`
	Role         string `json:"role"`
	InvitedAt    string `json:"invited_at"`
}

func (h *Playlists) PendingInvites(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	cs, err := h.Store.PendingInvitesDetailed(r.Context(), u.ID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]pendingInviteResp, 0, len(cs))
	for _, c := range cs {
		out = append(out, pendingInviteResp{
			PlaylistID:   c.PlaylistID.String(),
			PlaylistName: c.PlaylistName,
			OwnerID:      c.OwnerID.String(),
			OwnerName:    c.OwnerName,
			Role:         string(c.Role),
			InvitedAt:    c.InvitedAt.Format("2006-01-02T15:04:05Z07:00"),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Playlists) AcceptInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	if err := h.Store.SetCollaboratorStatus(r.Context(), pid, u.ID, playlists.StatusAccepted); err != nil {
		if errors.Is(err, playlists.ErrNotFound) {
			http.Error(w, "invite not found", http.StatusNotFound)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Playlists) DeclineInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	pid, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	if err := h.Store.RemoveCollaborator(r.Context(), pid, u.ID); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
