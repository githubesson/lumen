package handlers

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
)

const playlistBase = "X-Lumen-Playlist-Base"

// Only an opted-in reader can receive a play-count update in place of
// the full JSON response. Both use the canonical ETag checked by writeTagged.
type playlistCountWriter struct {
	http.ResponseWriter
	user, playlist uuid.UUID
	role           string
}

// writeUpdate reports whether it answered the request. Otherwise writeTagged
// sends its already encoded list, along with the new marker.
func (w *playlistCountWriter) writeUpdate(r *http.Request, v any, tag string) bool {
	list, ok := v.(tracksResp)
	if !ok {
		return false
	}
	// Hash the actual response with only play_count zeroed. This includes
	// order, gaps, duplicate entries, queue state and future response fields.
	counts := make([]int, len(list.Tracks))
	for i := range list.Tracks {
		counts[i], list.Tracks[i].PlayCount = list.Tracks[i].PlayCount, 0
	}
	// Encode straight into the hash to avoid retaining a second JSON copy.
	h := sha256.New()
	err := json.NewEncoder(h).Encode(struct {
		User, Playlist uuid.UUID
		Role           string
		List           tracksResp
	}{w.user, w.playlist, w.role, list})
	for i := range list.Tracks {
		list.Tracks[i].PlayCount = counts[i]
	}
	if err != nil {
		return false
	}
	// A marker belongs to one viewer, playlist, role and full ETag. Pairing
	// it with a different snapshot (e.g. after an edit) forces a full answer.
	metadata := string(h.Sum(nil))
	base := func(etag string) string { return digest([]byte(metadata + etag)) }
	w.Header().Set(playlistBase, base(tag))
	w.Header().Set("Cache-Control", "private, no-store")
	old := strongTag(r.Header.Get("If-None-Match"))
	if from := r.Header.Get(playlistBase); old != "" && from == base(old) {
		// The vector is never a cacheable representation of the list. Its
		// reconstructed ETag goes in the body, not on the partial response.
		w.Header().Del("ETag")
		writeJSON(w, http.StatusOK, struct {
			Base   string `json:"base"`
			ETag   string `json:"etag"`
			Counts []int  `json:"counts"`
		}{from, tag, counts})
		return true
	}
	return false
}
