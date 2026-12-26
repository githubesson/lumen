package handlers

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/playlists"
)

// Home needs the first few visible rows and a count for Play all. Keep this
// response distinct from the full list and its download state and validator.
func (h *Playlists) trackPreview(w http.ResponseWriter, r *http.Request, id, viewer uuid.UUID) {
	limit, _ := pageParams(r.URL.Query())
	if limit < 1 || limit > 100 {
		http.Error(w, "preview limit must be from 1 to 100", http.StatusBadRequest)
		return
	}
	var total int
	tracks, err := h.Store.TrackPage(r.Context(), id, viewer, limit, 0, &total)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writePlaylistPreview(w, r, tracks, total)
}

func writePlaylistPreview(w http.ResponseWriter, r *http.Request, tracks []playlists.TrackDetail, total int) {
	list := makeTracksResp(tracks, playlists.TIDALQueue{})
	preview := struct {
		Tracks []trackItem `json:"tracks"`
		Total  int         `json:"total"`
	}{list.Tracks, total}
	if writeTagged(w, r, preview) {
		list.warmCovers(r.Context(), tracks)
	}
}
