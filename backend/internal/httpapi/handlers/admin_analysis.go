package handlers

import (
	"errors"
	"net/http"

	"github.com/githubesson/lumen/internal/analysis"
)

type AdminAnalysis struct {
	Worker *analysis.Worker
}

func (h *AdminAnalysis) Status(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.Worker == nil {
		http.Error(w, "analysis unavailable", http.StatusServiceUnavailable)
		return
	}
	status, err := h.Worker.Status(r.Context())
	if err != nil {
		http.Error(w, "could not load analysis status", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (h *AdminAnalysis) Control(w http.ResponseWriter, r *http.Request) {
	if h.Worker == nil {
		http.Error(w, "analysis unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	switch err := h.Worker.Control(r.Context(), req.Action); {
	case errors.Is(err, analysis.ErrAction):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, analysis.ErrConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, analysis.ErrUnavailable):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		http.Error(w, "could not update audio analysis", http.StatusInternalServerError)
	default:
		// The action has committed. A separate status read can fail independently.
		w.WriteHeader(http.StatusNoContent)
	}
}
