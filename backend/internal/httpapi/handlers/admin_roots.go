package handlers

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/dbutil"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/musicroots"
	"github.com/githubesson/lumen/internal/pathsafe"
)

// AdminRoots manages the set of extra music directories an admin can
// configure at runtime. The primary MUSIC_PATH is always included in scans
// but cannot be removed here — it is returned with a blank ID so the UI can
// show it alongside the user-managed rows.
type AdminRoots struct {
	Store       *musicroots.Store
	Library     *library.Store
	Ingest      *ingest.Service
	PrimaryRoot string
	Refresh     func()

	usage musicroots.UsageCache
}

type rootResp struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Label   string `json:"label"`
	Enabled bool   `json:"enabled"`
	Primary bool   `json:"primary"`
	Exists  bool   `json:"exists"`
	// CoveredBy is another watched root that contains this one, if any.
	// Removing a covered root leaves its files scanned and streamable.
	CoveredBy string `json:"covered_by,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

func (h *AdminRoots) List(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Store.List(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]rootResp, 0, len(rows)+1)
	out = append(out, rootResp{
		Path:    h.PrimaryRoot,
		Label:   "Primary (MUSIC_PATH)",
		Enabled: true,
		Primary: true,
		Exists:  dirExists(h.PrimaryRoot),
	})
	watched := []string{h.PrimaryRoot}
	for _, r := range rows {
		if r.Enabled {
			watched = append(watched, r.Path)
		}
	}
	for _, r := range rows {
		out = append(out, rootResp{
			ID:        r.ID.String(),
			Path:      r.Path,
			Label:     r.Label,
			Enabled:   r.Enabled,
			Exists:    dirExists(r.Path),
			CoveredBy: coveringRoot(r.Path, watched),
			CreatedAt: r.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

type rootsUsageResp struct {
	Roots      []musicroots.Usage `json:"roots"`
	MeasuredAt string             `json:"measured_at"`
}

// Usage reports how many files each root holds and how much space they take,
// paused roots included. It's a separate call from List because it walks the
// disk: the first request (and one with ?refresh=1, sent after a rescan) can
// take a while on a big library, and the root pickers elsewhere on the page
// shouldn't wait for it.
func (h *AdminRoots) Usage(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Store.List(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	paths := make([]string, 0, len(rows)+1)
	paths = append(paths, h.PrimaryRoot)
	for _, row := range rows {
		paths = append(paths, row.Path)
	}
	fresh := r.URL.Query().Get("refresh") == "1"
	usage, at, err := h.usage.Get(r.Context(), paths, fresh)
	if err != nil {
		if r.Context().Err() == nil {
			http.Error(w, "measuring folders timed out", http.StatusGatewayTimeout)
		}
		return
	}
	writeJSON(w, http.StatusOK, rootsUsageResp{
		Roots:      usage,
		MeasuredAt: at.UTC().Format("2006-01-02T15:04:05Z"),
	})
}

type addRootReq struct {
	Path  string `json:"path"`
	Label string `json:"label"`
}

func (h *AdminRoots) Add(w http.ResponseWriter, r *http.Request) {
	var req addRootReq
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Path = strings.TrimSpace(req.Path)
	req.Label = strings.TrimSpace(req.Label)
	if req.Path == "" {
		http.Error(w, "path is required", http.StatusBadRequest)
		return
	}
	abs, err := filepath.Abs(req.Path)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "path does not exist on the server", http.StatusBadRequest)
			return
		}
		http.Error(w, "cannot access path", http.StatusBadRequest)
		return
	}
	if !info.IsDir() {
		http.Error(w, "path must be a directory", http.StatusBadRequest)
		return
	}
	// Nested and overlapping roots are safe: the watcher dedups directories
	// via its watch set and ingest dedups by audio hash, so a folder inside
	// the primary root (a common layout — /mnt/music/<artist>) won't
	// double-scan or create duplicate tracks. Only an exact duplicate is
	// rejected: a second row for the same path is a pointless, confusing
	// entry. Duplicates of an existing root are caught by the
	// music_roots.path UNIQUE constraint below; the primary root has no row,
	// so guard it explicitly here.
	if primaryAbs, perr := filepath.Abs(h.PrimaryRoot); perr == nil && abs == primaryAbs {
		http.Error(w, "that path is the primary music root", http.StatusBadRequest)
		return
	}

	row, err := h.Store.Add(r.Context(), abs, req.Label)
	if err != nil {
		if dbutil.IsUniqueViolation(err) {
			http.Error(w, "that path is already registered", http.StatusConflict)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if h.Ingest != nil && h.Ingest.Logger != nil {
		h.Ingest.Logger.Info("music root added", "id", row.ID, "path", row.Path, "label", row.Label)
	}
	if h.Refresh != nil {
		h.Refresh()
	}
	writeJSON(w, http.StatusCreated, rootResp{
		ID:        row.ID.String(),
		Path:      row.Path,
		Label:     row.Label,
		Enabled:   row.Enabled,
		Exists:    true,
		CreatedAt: row.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
	})
}

// Delete removes a music root. By default it also soft-deletes every track
// whose file lived under that root, since the files will no longer be watched
// or scanned. Pass `?purge=false` to keep the DB rows (useful when you plan
// to re-add the root later and don't want to lose play history).
func (h *AdminRoots) Delete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	purge := true
	if v := r.URL.Query().Get("purge"); v != "" {
		purge = v == "1" || strings.EqualFold(v, "true")
	}

	rows, err := h.Store.List(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	i := slices.IndexFunc(rows, func(row musicroots.Root) bool { return row.ID == id })
	if i < 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	row := rows[i]

	var deleted int64
	var purgeTracks func(pgx.Tx, []musicroots.Root) error
	if purge && h.Library != nil {
		// Hash before taking any locks. Recheck the watched folders under
		// the topology lock in case another admin changed them meanwhile.
		remaining := func(roots []musicroots.Root) []string {
			live := []string{h.PrimaryRoot}
			for _, o := range roots {
				if o.ID != id && o.Enabled {
					live = append(live, o.Path)
				}
			}
			slices.Sort(live)
			return live
		}
		live := remaining(rows)
		var plan *library.RootPurge
		if coveringRoot(row.Path, live) == "" {
			var inner []string
			keep := make([]string, len(live))
			for i, other := range live {
				keep[i] = withSeparator(other)
				if in, _ := pathsafe.WithinRoot(row.Path, other); in {
					inner = append(inner, keep[i])
				}
			}
			plan, err = h.Library.PrepareRootPurge(r.Context(), withSeparator(row.Path), inner, keep)
			if err != nil {
				rootRemovalError(w, err)
				return
			}
		}
		purgeTracks = func(tx pgx.Tx, others []musicroots.Root) error {
			now := remaining(others)
			if coveringRoot(row.Path, now) != "" {
				return nil
			}
			if plan == nil || !slices.Equal(live, now) {
				return library.ErrRootPurgeChanged
			}
			deleted, err = plan.Apply(r.Context(), tx)
			return err
		}
	}

	// The purge and the root's removal commit together, so a failure can't
	// leave the tracks gone and the root still configured.
	if err := h.Store.DeleteWith(r.Context(), id, purgeTracks); err != nil {
		rootRemovalError(w, err)
		return
	}

	if h.Ingest != nil && h.Ingest.Logger != nil {
		h.Ingest.Logger.Info("music root removed",
			"id", id, "path", row.Path, "purged_tracks", deleted)
	}
	if h.Refresh != nil {
		h.Refresh()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted_tracks": deleted,
	})
}

func rootRemovalError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, musicroots.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, library.ErrUnverifiedCopies), errors.Is(err, library.ErrRootPurgeChanged):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "removing the music folder timed out", http.StatusGatewayTimeout)
	default:
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

type patchRootReq struct {
	Enabled *bool `json:"enabled"`
}

func (h *AdminRoots) Patch(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	var req patchRootReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Enabled == nil {
		http.Error(w, "nothing to update", http.StatusBadRequest)
		return
	}
	row, err := h.Store.SetEnabled(r.Context(), id, *req.Enabled)
	if err != nil {
		if errors.Is(err, musicroots.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if h.Refresh != nil {
		h.Refresh()
	}
	writeJSON(w, http.StatusOK, rootResp{
		ID:        row.ID.String(),
		Path:      row.Path,
		Label:     row.Label,
		Enabled:   row.Enabled,
		Exists:    dirExists(row.Path),
		CreatedAt: row.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
	})
}

// withSeparator ends a directory path with the separator, so as a prefix it
// matches what's inside it and not siblings sharing its name (/music-archive).
func withSeparator(dir string) string {
	if strings.HasSuffix(dir, string(filepath.Separator)) {
		return dir
	}
	return dir + string(filepath.Separator)
}

// coveringRoot returns a watched root, other than path itself, whose scan
// reaches path, or "" if there's none. The scan skips dot-directories and
// doesn't follow symlinks, so a folder past either isn't covered even when
// its path is inside another root.
func coveringRoot(path string, watched []string) string {
	for _, w := range watched {
		if same, _ := pathsafe.WithinRoot(path, w); same {
			continue
		}
		if musicroots.Reaches(w, path, true) {
			return w
		}
	}
	return ""
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
