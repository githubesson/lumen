package handlers

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
)

const playlistBase = "X-Lumen-Playlist-Base"

// writePlaylistUpdate consumes a fresh list. Unchanged reads need only the
// canonical ETag, the same one used for ordinary GETs and removal receipts.
func writePlaylistUpdate(w http.ResponseWriter, r *http.Request, list tracksResp, user, playlist uuid.UUID, role string) {
	data, tag, err := contentTag(list)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if notModified(w, r, tag) {
		return
	}

	// Hash the actual response with only play_count zeroed. This includes
	// order, gaps, duplicate entries, queue state and future response fields.
	counts := make([]int, len(list.Tracks))
	for i := range list.Tracks {
		counts[i], list.Tracks[i].PlayCount = list.Tracks[i].PlayCount, 0
	}
	// Encode straight into the hash to avoid retaining a second JSON copy.
	h := sha256.New()
	err = json.NewEncoder(h).Encode(struct {
		User, Playlist uuid.UUID
		Role           string
		List           tracksResp
	}{user, playlist, role, list})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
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
		return
	}
	writeJSONBytes(w, data)
}
