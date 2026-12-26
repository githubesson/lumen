package handlers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/trackref"
)

// Browse serves server-aggregated lists of albums and artists. This replaces
// client-side grouping over the tracks list, which couldn't see past the
// current pagination window.
type Browse struct {
	Library *library.Store
}

type albumListResp struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	ArtistID      string `json:"artist_id,omitempty"`
	ArtistName    string `json:"artist_name,omitempty"`
	IsCompilation bool   `json:"is_compilation"`
	ReleaseYear   int    `json:"release_year,omitempty"`
	TrackCount    int    `json:"track_count"`
	DurationMS    int64  `json:"duration_ms"`
	HasCover      bool   `json:"has_cover"`

	// Single-album responses only: true when GET /api/artists/{artist_id}
	// finds the album artist for this viewer, so the page can link it.
	// Omitted otherwise (no album artist, or one with no library track).
	ArtistHasPage bool `json:"artist_has_page,omitempty"`

	// Set on a single album that copies a TIDAL release: its page lists the
	// whole release, with SavedCount of the tracks served from the library.
	TIDALAlbumID string   `json:"tidal_album_id,omitempty"`
	SavedCount   int      `json:"saved_count,omitempty"`
	QueuedCount  int      `json:"queued_count,omitempty"` // tracks waiting for an album download
	ArtistNames  []string `json:"artist_names,omitempty"` // every main artist of the release
	// The release's full date and copyright line, for the page's footer.
	ReleaseDate string `json:"release_date,omitempty"`
	Copyright   string `json:"copyright,omitempty"`
}

type artistListResp struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	TrackCount int    `json:"track_count"`
	AlbumCount int    `json:"album_count"`
}

func (h *Browse) ListAlbums(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, offset := pageParams(q)
	query := strings.TrimSpace(q.Get("q"))

	items, err := h.Library.ListAlbums(r.Context(), u.ID, limit, offset, query)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	total, err := h.Library.CountAlbums(r.Context(), u.ID, query)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]albumListResp, 0, len(items))
	for _, a := range items {
		row := albumListResp{
			ID:            a.ID.String(),
			Title:         a.Title,
			ArtistName:    a.ArtistName,
			IsCompilation: a.IsCompilation,
			ReleaseYear:   a.ReleaseYear,
			TrackCount:    a.TrackCount,
			DurationMS:    a.DurationMS,
			HasCover:      a.HasCover,
		}
		if a.ArtistID != nil {
			row.ArtistID = a.ArtistID.String()
		}
		out = append(out, row)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

// makeAlbumResp shapes an AlbumDetail into the wire response used by every
// endpoint that returns a single album (get / patch / cover change).
func makeAlbumResp(a *library.AlbumDetail) albumListResp {
	row := albumListResp{
		ID:            a.ID.String(),
		Title:         a.Title,
		ArtistName:    a.ArtistName,
		ArtistHasPage: a.ArtistHasPage,
		IsCompilation: a.IsCompilation,
		ReleaseYear:   a.ReleaseYear,
		TrackCount:    a.TrackCount,
		DurationMS:    a.DurationMS,
		HasCover:      a.HasCover,
	}
	if a.ArtistID != nil {
		row.ArtistID = a.ArtistID.String()
	}
	return row
}

func (h *Browse) GetAlbum(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	a, err := h.Library.GetAlbum(r.Context(), id, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	out, err := albumDetailResp(r.Context(), h.Library, a, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// albumDetailResp is a single album as its page shows it: for an album that
// copies a TIDAL release, with the whole release's counts, the release's
// artists, and queued downloads. Every endpoint returning the album the page
// displays (get, edit, cover changes) uses it, so an edit doesn't drop them.
func albumDetailResp(ctx context.Context, lib *library.Store, a *library.AlbumDetail, viewerID uuid.UUID) (albumListResp, error) {
	out := makeAlbumResp(a)
	merged, release, ok, err := libraryAlbumMerge(ctx, lib, a, viewerID)
	if err != nil || !ok {
		return out, err
	}
	out.TIDALAlbumID = a.TIDALAlbumID
	out.TrackCount = len(merged.Tracks)
	out.SavedCount = merged.SavedCount
	out.DurationMS = merged.DurationMS
	if n, err := lib.TIDALAlbumQueued(ctx, a.TIDALAlbumID); err == nil {
		out.QueuedCount = n
	}
	if len(release.Artists) > 0 {
		out.ArtistNames = release.Artists
	}
	if out.ReleaseYear == 0 {
		out.ReleaseYear = release.ReleaseYear
	}
	// The release's date only when the album's year is the release's: an
	// album whose year was set otherwise would contradict its own footer.
	if out.ReleaseYear == release.ReleaseYear {
		out.ReleaseDate = release.ReleaseDate
	}
	out.Copyright = release.Copyright
	return out, nil
}

func (h *Browse) ListAlbumTracks(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	// An album copying a TIDAL release lists the whole release, with the
	// library's copies swapped in.
	if a, err := h.Library.GetAlbum(r.Context(), id, u.ID); err == nil {
		merged, _, ok, err := libraryAlbumMerge(r.Context(), h.Library, a, u.ID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if ok {
			writeJSON(w, http.StatusOK, merged.Tracks)
			return
		}
	} else if !errors.Is(err, library.ErrNotFound) {
		writeStoreError(w, err)
		return
	}
	items, err := h.Library.ListAlbumTracks(r.Context(), id, u.ID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// Not discarded: on error every `_, ok := favs[id]` is false, so every
	// track would serialize favorited:false with a 200 and the user's next
	// click would toggle against stale state, unfavoriting a real favorite.
	favs, err := h.Library.FavoriteIDs(r.Context(), u.ID, trackListIDs(items))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, trackListItems(items, favs))
}

type albumPatchReq struct {
	Title         *string `json:"title,omitempty"`
	AlbumArtist   *string `json:"album_artist,omitempty"` // "" = compilation (null album_artist_id)
	ReleaseYear   *int    `json:"release_year,omitempty"`
	IsCompilation *bool   `json:"is_compilation,omitempty"`
}

// PatchAlbum updates album metadata. Admin only.
func (h *Browse) PatchAlbum(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	var req albumPatchReq
	if !decodeJSON(w, r, &req) {
		return
	}
	err := h.Library.UpdateAlbum(r.Context(), id, library.AlbumPatch{
		Title:         req.Title,
		AlbumArtist:   req.AlbumArtist,
		ReleaseYear:   req.ReleaseYear,
		IsCompilation: req.IsCompilation,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	a, err := h.Library.GetAlbum(r.Context(), id, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	out, err := albumDetailResp(r.Context(), h.Library, a, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Browse) ListArtists(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, offset := pageParams(q)
	query := strings.TrimSpace(q.Get("q"))

	items, err := h.Library.ListArtists(r.Context(), u.ID, limit, offset, query)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	total, err := h.Library.CountArtists(r.Context(), u.ID, query)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]artistListResp, 0, len(items))
	for _, a := range items {
		out = append(out, artistListResp{
			ID:         a.ID.String(),
			Name:       a.Name,
			TrackCount: a.TrackCount,
			AlbumCount: a.AlbumCount,
		})
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

func (h *Browse) GetArtist(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	a, err := h.Library.GetArtist(r.Context(), id, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, artistListResp{
		ID:         a.ID.String(),
		Name:       a.Name,
		TrackCount: a.TrackCount,
		AlbumCount: a.AlbumCount,
	})
}

func (h *Browse) ListArtistTracks(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	if r.URL.Query().Get("release_preview") == "1" {
		items, err := h.Library.ArtistReleasePreview(r.Context(), id, u.ID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		type release struct {
			ID         uuid.UUID `json:"id"`
			Title      string    `json:"title"`
			TrackCount int       `json:"track_count"`
			CoverURL   string    `json:"cover_url,omitempty"`
		}
		out := make([]release, len(items))
		for i, item := range items {
			out[i] = release{
				ID: item.ID, Title: item.Title, TrackCount: item.TrackCount,
				CoverURL: proxyRemoteCoverURL(item.CoverURL, remoteCoverWarmRow),
			}
		}
		// An object distinguishes even an empty preview from an older
		// server's track array when it ignores the query parameter.
		writeJSON(w, http.StatusOK, map[string][]release{"releases": out})
		return
	}
	items, err := h.Library.ListArtistTracks(r.Context(), id, u.ID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// Not discarded: on error every `_, ok := favs[id]` is false, so every
	// track would serialize favorited:false with a 200 and the user's next
	// click would toggle against stale state, unfavoriting a real favorite.
	favs, err := h.Library.FavoriteIDs(r.Context(), u.ID, trackListIDs(items))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, trackListItems(items, favs))
}

// Browse queries select live tracks with both album_id and external_meta.cover_url.
// TrackCover needs one of these for a local file, even for personal art.
// Other callers of makeTrackListItemResp can have partial metadata, and a
// remote ID can resolve to a saved copy with its own artwork.
func trackListItems(items []library.TrackListItem, favs map[uuid.UUID]struct{}) []trackListItemResp {
	out := make([]trackListItemResp, 0, len(items))
	for _, it := range items {
		_, favorited := favs[it.ID]
		row := makeTrackListItemResp(it, favorited, false)
		// The same row can outlive an artwork edit in the playback queue.
		row.SkipListCover = it.Source == trackref.SourceLocal && it.AlbumID == nil && it.CoverURL == ""
		out = append(out, row)
	}
	return out
}

// trackListIDs scopes favorite lookups to the tracks being returned.
func trackListIDs(items []library.TrackListItem) []uuid.UUID {
	ids := make([]uuid.UUID, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}
