package handlers

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/artistgrid"
	"github.com/githubesson/lumen/internal/musicroots"
)

type AdminArtistGrid struct {
	Store       *artistgrid.Store
	MusicRoots  *musicroots.Store
	Scanner     *artistgrid.Scanner
	PrimaryRoot string
	Background  context.Context
}

type artistGridPinResp struct {
	pinFields
	TrackerID     string `json:"tracker_id"`
	TrackerURL    string `json:"tracker_url"`
	Tab           string `json:"tab"`
	PrimaryArtist string `json:"primary_artist"`
}

type addArtistGridPinReq struct {
	pinDestinationReq
	Tracker             string `json:"tracker"`
	TrackerID           string `json:"tracker_id"`
	TrackerURL          string `json:"tracker_url"`
	Tab                 string `json:"tab"`
	Label               string `json:"label"`
	PrimaryArtist       string `json:"primary_artist"`
	Enabled             *bool  `json:"enabled"`
	ScanIntervalSeconds int    `json:"scan_interval_seconds"`
}

func (h *AdminArtistGrid) List(w http.ResponseWriter, r *http.Request) {
	listPins(w, r, h.Store.ListPins, h.pinResp)
}

func (h *AdminArtistGrid) Add(w http.ResponseWriter, r *http.Request) {
	var req addArtistGridPinReq
	if !decodeJSON(w, r, &req) {
		return
	}
	rootID, rootPath, subdir, ok := req.resolveDestination(w, r, h.MusicRoots, h.PrimaryRoot)
	if !ok {
		return
	}
	trackerRaw := strings.TrimSpace(req.Tracker)
	if trackerRaw == "" {
		trackerRaw = strings.TrimSpace(req.TrackerURL)
	}
	if trackerRaw == "" {
		trackerRaw = strings.TrimSpace(req.TrackerID)
	}
	trackerID := artistgrid.ExtractTrackerID(trackerRaw)
	if !artistgrid.ValidTrackerID(trackerID) {
		http.Error(w, "tracker id not found in ArtistGrid URL", http.StatusBadRequest)
		return
	}
	trackerURL := strings.TrimSpace(req.TrackerURL)
	if trackerURL == "" && strings.Contains(trackerRaw, "://") {
		trackerURL = trackerRaw
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	pin, err := h.Store.AddPin(r.Context(), artistgrid.AddPinInput{
		RootID:              rootID,
		RootPath:            rootPath,
		DestinationSubdir:   subdir,
		TrackerID:           trackerID,
		TrackerURL:          trackerURL,
		Tab:                 strings.TrimSpace(req.Tab),
		Label:               strings.TrimSpace(req.Label),
		PrimaryArtist:       strings.TrimSpace(req.PrimaryArtist),
		Enabled:             enabled,
		ScanIntervalSeconds: req.ScanIntervalSeconds,
	})
	if err != nil {
		writePinAddError(w, err, "already pinned", "scan_interval")
		return
	}
	writeJSON(w, http.StatusCreated, h.pinResp(pin))
}

func (h *AdminArtistGrid) Patch(w http.ResponseWriter, r *http.Request) {
	id, req, ok := readTrackerPinPatch(w, r, artistgrid.ErrNotFound, h.pinRootPath)
	if !ok {
		return
	}
	pin, err := h.Store.PatchPin(r.Context(), id, artistgrid.PatchPinInput(req))
	if err != nil {
		if errors.Is(err, artistgrid.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, h.pinResp(pin))
}

func (h *AdminArtistGrid) Delete(w http.ResponseWriter, r *http.Request) {
	deletePin(w, r, artistgrid.ErrNotFound, h.Store.DeletePin)
}

func (h *AdminArtistGrid) Scan(w http.ResponseWriter, r *http.Request) {
	var start func(context.Context, uuid.UUID) (bool, error)
	if h.Scanner != nil {
		start = h.Scanner.StartPinScan
	}
	scanPinNow(w, r, artistgrid.ErrNotFound, h.Background, start)
}

func (h *AdminArtistGrid) Downloads(w http.ResponseWriter, r *http.Request) {
	listPinDownloads(w, r, h.Store.ListDownloads)
}

func (h *AdminArtistGrid) pinRootPath(ctx context.Context, id uuid.UUID) (string, error) {
	pin, err := h.Store.GetPin(ctx, id)
	return pin.RootPath, err
}

func (h *AdminArtistGrid) pinResp(pin artistgrid.Pin) artistGridPinResp {
	dest, _ := filepath.Abs(filepath.Join(pin.RootPath, pin.DestinationSubdir))
	return artistGridPinResp{
		pinFields: pinFields{
			ID:                  pin.ID,
			RootID:              pin.RootID,
			RootPath:            pin.RootPath,
			DestinationSubdir:   pin.DestinationSubdir,
			DestinationPath:     dest,
			Label:               pin.Label,
			Enabled:             pin.Enabled,
			ScanIntervalSeconds: pin.ScanIntervalSeconds,
			LastScanAt:          pin.LastScanAt,
			LastSuccessAt:       pin.LastSuccessAt,
			LastError:           pin.LastError,
			CreatedAt:           pin.CreatedAt,
			UpdatedAt:           pin.UpdatedAt,
			RootExists:          dirExists(pin.RootPath),
		},
		TrackerID:     pin.TrackerID,
		TrackerURL:    pin.TrackerURL,
		Tab:           pin.Tab,
		PrimaryArtist: pin.PrimaryArtist,
	}
}
