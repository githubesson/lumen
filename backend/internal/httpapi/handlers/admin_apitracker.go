package handlers

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/apitracker"
	"github.com/githubesson/lumen/internal/musicroots"
)

type AdminAPITracker struct {
	Store       *apitracker.Store
	MusicRoots  *musicroots.Store
	Scanner     *apitracker.Scanner
	PrimaryRoot string
	Background  context.Context
}

type apiTrackerPinResp struct {
	pinFields
	APIBaseURL    string `json:"api_base_url"`
	TrackerID     int64  `json:"tracker_id"`
	TrackerName   string `json:"tracker_name"`
	TrackerURL    string `json:"tracker_url"`
	Tab           string `json:"tab"`
	PrimaryArtist string `json:"primary_artist"`
}

type addAPITrackerPinReq struct {
	pinDestinationReq
	APIBaseURL          string       `json:"api_base_url"`
	Tracker             string       `json:"tracker"`
	TrackerID           flexibleID64 `json:"tracker_id"`
	TrackerURL          string       `json:"tracker_url"`
	TrackerName         string       `json:"tracker_name"`
	Tab                 string       `json:"tab"`
	Label               string       `json:"label"`
	PrimaryArtist       string       `json:"primary_artist"`
	Enabled             *bool        `json:"enabled"`
	ScanIntervalSeconds int          `json:"scan_interval_seconds"`
}

type flexibleID64 struct {
	Value int64
}

func (id *flexibleID64) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if raw == "" || raw == "null" {
		return nil
	}
	raw = strings.Trim(raw, `"`)
	if raw == "" {
		return nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return err
	}
	id.Value = v
	return nil
}

func (h *AdminAPITracker) List(w http.ResponseWriter, r *http.Request) {
	listPins(w, r, h.Store.ListPins, h.pinResp)
}

func (h *AdminAPITracker) Add(w http.ResponseWriter, r *http.Request) {
	var req addAPITrackerPinReq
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
	trackerID := req.TrackerID.Value
	if trackerID <= 0 {
		trackerID = apitracker.ExtractTrackerID(trackerRaw)
	}
	if trackerID <= 0 {
		http.Error(w, "tracker_id not found in Tracker API URL", http.StatusBadRequest)
		return
	}
	apiBaseURL := strings.TrimSpace(req.APIBaseURL)
	if apiBaseURL == "" {
		apiBaseURL = apitracker.ExtractBaseURL(req.TrackerURL)
	}
	apiBaseURL = apitracker.NormalizeBaseURL(apiBaseURL)
	trackerURL := strings.TrimSpace(req.TrackerURL)
	if trackerURL == "" && strings.Contains(trackerRaw, "://") {
		trackerURL = trackerRaw
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	pin, err := h.Store.AddPin(r.Context(), apitracker.AddPinInput{
		RootID:              rootID,
		RootPath:            rootPath,
		DestinationSubdir:   subdir,
		APIBaseURL:          apiBaseURL,
		TrackerID:           trackerID,
		TrackerName:         strings.TrimSpace(req.TrackerName),
		TrackerURL:          trackerURL,
		Tab:                 strings.TrimSpace(req.Tab),
		Label:               strings.TrimSpace(req.Label),
		PrimaryArtist:       strings.TrimSpace(req.PrimaryArtist),
		Enabled:             enabled,
		ScanIntervalSeconds: req.ScanIntervalSeconds,
	})
	if err != nil {
		writePinAddError(w, err, "already pinned", "scan_interval", "tracker_id")
		return
	}
	writeJSON(w, http.StatusCreated, h.pinResp(pin))
}

func (h *AdminAPITracker) Patch(w http.ResponseWriter, r *http.Request) {
	id, req, ok := readTrackerPinPatch(w, r, apitracker.ErrNotFound, h.pinRootPath)
	if !ok {
		return
	}
	pin, err := h.Store.PatchPin(r.Context(), id, apitracker.PatchPinInput(req))
	if err != nil {
		if errors.Is(err, apitracker.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, h.pinResp(pin))
}

func (h *AdminAPITracker) Delete(w http.ResponseWriter, r *http.Request) {
	deletePin(w, r, apitracker.ErrNotFound, h.Store.DeletePin)
}

func (h *AdminAPITracker) Scan(w http.ResponseWriter, r *http.Request) {
	var start func(context.Context, uuid.UUID) (bool, error)
	if h.Scanner != nil {
		start = h.Scanner.StartPinScan
	}
	scanPinNow(w, r, apitracker.ErrNotFound, h.Background, start)
}

func (h *AdminAPITracker) Downloads(w http.ResponseWriter, r *http.Request) {
	listPinDownloads(w, r, h.Store.ListDownloads)
}

func (h *AdminAPITracker) pinRootPath(ctx context.Context, id uuid.UUID) (string, error) {
	pin, err := h.Store.GetPin(ctx, id)
	return pin.RootPath, err
}

func (h *AdminAPITracker) pinResp(pin apitracker.Pin) apiTrackerPinResp {
	dest, _ := filepath.Abs(filepath.Join(pin.RootPath, pin.DestinationSubdir))
	return apiTrackerPinResp{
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
		APIBaseURL:    pin.APIBaseURL,
		TrackerID:     pin.TrackerID,
		TrackerName:   pin.TrackerName,
		TrackerURL:    pin.TrackerURL,
		Tab:           pin.Tab,
		PrimaryArtist: pin.PrimaryArtist,
	}
}
