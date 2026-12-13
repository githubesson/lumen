package handlers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlistimport"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/tidal"
)

// Previews are short-lived and scoped to one listener. No source links or
// draft playlists are written to the library. One lock protects the registry
// and state transitions only; provider calls and database work run outside it.
type PlaylistImports struct {
	library    *library.Store
	store      *playlists.Store
	tidal      *tidal.Client
	lab        playlistimport.Lab86
	background context.Context
	start      func(func())
	mu         sync.Mutex
	jobs       map[uuid.UUID]*importJob
}

type importJob struct {
	owner   uuid.UUID
	started time.Time
	cancel  context.CancelFunc
	status  importStatus
	saved   *playlists.Playlist
	saving  bool
}

// Called with mu held. A browser reload can orphan a ready preview, so
// replace the listener's oldest one before rejecting another start. Never
// evict a running job, a save or another listener's preview.
func (h *PlaylistImports) reserve(owner uuid.UUID) bool {
	// Bound even the lightweight error and retry records.
	if len(h.jobs) >= 512 {
		return false
	}
	active, previews, owned := 0, 0, 0
	var oldest *importJob
	for _, j := range h.jobs {
		if j.saved != nil || j.status.State == "failed" {
			continue
		}
		previews++
		if j.status.State == "working" {
			active++
		}
		if j.owner == owner {
			owned++
			if j.status.State == "ready" && !j.saving && (oldest == nil || j.started.Before(oldest.started)) {
				oldest = j
			}
		}
	}
	if active >= 4 {
		return false
	}
	if owned >= 3 || previews >= 64 {
		if oldest == nil {
			return false
		}
		delete(h.jobs, oldest.status.ID)
	}
	return true
}

type importStatus struct {
	ID      uuid.UUID               `json:"id"`
	State   string                  `json:"state"`
	Done    int                     `json:"done"`
	Total   int                     `json:"total"`
	Error   string                  `json:"error,omitempty"`
	Preview *playlistimport.Preview `json:"preview,omitempty"`
}

func NewPlaylistImports(lib *library.Store, store *playlists.Store, client *tidal.Client, bg context.Context, start func(func()), transport http.RoundTripper) *PlaylistImports {
	if bg == nil {
		bg = context.Background()
	}
	if start == nil {
		start = func(f func()) { safego.Go("playlist import", f) }
	}
	return &PlaylistImports{library: lib, store: store, tidal: client, lab: playlistimport.Lab86{Transport: transport}, background: bg, start: start, jobs: make(map[uuid.UUID]*importJob)}
}

func (h *PlaylistImports) Start(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		URL   string `json:"url"`
		TIDAL bool   `json:"tidal"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	link := playlistimport.PublicURL(req.URL)
	if link == "" {
		http.Error(w, "Paste a full public playlist link from Spotify, Apple Music, TIDAL, Deezer or YouTube.", 400)
		return
	}
	h.mu.Lock()
	if !h.reserve(u.ID) {
		h.mu.Unlock()
		http.Error(w, "Too many active imports. Try again later.", 429)
		return
	}
	ctx, cancel := context.WithTimeout(h.background, 10*time.Minute)
	initial := importStatus{ID: uuid.New(), State: "working"}
	job := &importJob{owner: u.ID, started: time.Now(), status: initial, cancel: cancel}
	h.jobs[initial.ID] = job
	h.mu.Unlock()
	h.start(func() {
		defer cancel()
		preview, err := safego.Call("playlist import", func() (*playlistimport.Preview, error) {
			p, err := h.lab.Read(ctx, link)
			if err != nil {
				return nil, err
			}
			var catalog playlistimport.Catalog
			if req.TIDAL && h.tidal != nil {
				catalog = h.tidal
			}
			return playlistimport.Build(ctx, h.library, catalog, u.ID, p, func(done, total int) {
				h.mu.Lock()
				job.status.Done, job.status.Total = done, total
				h.mu.Unlock()
			})
		})
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.jobs[initial.ID] != job {
			return
		}
		ttl := 30 * time.Minute
		if err != nil {
			ttl = time.Minute
			job.status.State = "failed"
			job.status.Error = "Could not match this playlist. Please try again."
			switch {
			case errors.Is(err, playlistimport.ErrUnavailable), errors.Is(err, playlistimport.ErrProvider), errors.Is(err, playlistimport.ErrTooLarge):
				job.status.Error = err.Error()
			case errors.Is(err, context.DeadlineExceeded):
				job.status.Error = "Matching timed out. Try again without TIDAL."
			}
		} else {
			job.status.State = "ready"
			job.status.Preview = preview
			job.status.Done, job.status.Total = len(preview.Rows), len(preview.Rows)
		}
		time.AfterFunc(ttl, func() { h.expire(initial.ID) })
	})
	writeJSON(w, http.StatusAccepted, initial)
}

func (h *PlaylistImports) expire(id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if j := h.jobs[id]; j != nil && j.saving {
		time.AfterFunc(2*time.Minute, func() { h.expire(id) })
		return
	}
	delete(h.jobs, id)
}

// acquire returns with the lock held on success. A different user's ID is
// indistinguishable from an expired preview.
func (h *PlaylistImports) acquire(w http.ResponseWriter, r *http.Request) *importJob {
	u, ok := requireUser(w, r)
	if !ok {
		return nil
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return nil
	}
	h.mu.Lock()
	j := h.jobs[id]
	if j == nil || j.owner != u.ID {
		h.mu.Unlock()
		http.Error(w, "Preview expired. Start a new import.", 404)
		return nil
	}
	return j
}

func (h *PlaylistImports) Status(w http.ResponseWriter, r *http.Request) {
	j := h.acquire(w, r)
	if j == nil {
		return
	}
	status := j.status
	h.mu.Unlock()
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, status)
}

func (h *PlaylistImports) Cancel(w http.ResponseWriter, r *http.Request) {
	j := h.acquire(w, r)
	if j == nil {
		return
	}
	if j.saving {
		h.mu.Unlock()
		http.Error(w, "Import in progress.", 409)
		return
	}
	delete(h.jobs, j.status.ID)
	h.mu.Unlock()
	j.cancel()
	w.WriteHeader(http.StatusNoContent)
}

func (h *PlaylistImports) Save(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string   `json:"name"`
		IDs  []string `json:"track_ids"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || !dbtext.Valid(req.Name) || len(req.IDs) == 0 || len(req.IDs) > playlistimport.MaxTracks {
		http.Error(w, "Enter a playlist name and select at least one track.", 400)
		return
	}
	j := h.acquire(w, r)
	if j == nil {
		return
	}
	if p := j.saved; p != nil {
		h.mu.Unlock()
		writeJSON(w, http.StatusOK, toPlaylistResp(p, "owner"))
		return
	}
	preview := j.status.Preview
	if j.status.State == "failed" {
		h.mu.Unlock()
		http.Error(w, "Preview failed. Start a new import.", 409)
		return
	}
	if preview == nil || j.saving {
		h.mu.Unlock()
		http.Error(w, "Import in progress.", 409)
		return
	}
	if len(req.IDs) > len(preview.Rows) {
		h.mu.Unlock()
		http.Error(w, "Too many tracks.", 400)
		return
	}
	j.saving = true
	h.mu.Unlock()
	defer func() { h.mu.Lock(); j.saving = false; h.mu.Unlock() }()
	ctx := r.Context()
	// Materialize only selected TIDAL results, never trusting client metadata.
	// Manually substituted IDs go through the ordinary playlist resolver too.
	selected := make(map[string]tidal.Track)
	for _, id := range req.IDs {
		if t, ok := preview.Remote[id]; ok {
			selected[t.ID] = t
		}
	}
	known, err := h.library.TIDALTrackRows(ctx, slices.Collect(maps.Keys(selected)))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	for id, t := range selected {
		if _, exists := known[id]; exists {
			continue
		}
		if err := h.library.InsertRemoteTrack(ctx, tidalTrackInput(t)); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	rows, err := resolveTrackEntries(ctx, h.library, h.tidal, j.owner, req.IDs, true)
	if err != nil {
		var missing *missingTrack
		if errors.As(err, &missing) {
			label := fmt.Sprintf("Selected track %d", missing.index+1)
			for i, row := range preview.Rows {
				if row.Match != nil && row.Match.ID == req.IDs[missing.index] {
					label = fmt.Sprintf("Track %d (%s)", i+1, row.Match.Title)
					break
				}
			}
			http.Error(w, label+" is no longer available. Skip or change it and try again.", 404)
			return
		}
		writeTrackResolveError(w, err)
		return
	}
	ids := make([]uuid.UUID, len(rows))
	origins := make([]string, len(rows))
	for i, row := range rows {
		ids[i], origins[i] = row.ShownID, row.TIDALID
	}
	p, err := h.store.CreateWithEntries(ctx, j.owner, req.Name, ids, origins)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	h.mu.Lock()
	j.saved = p
	j.status = importStatus{ID: j.status.ID, State: "saved"}
	h.mu.Unlock()
	writeJSON(w, http.StatusCreated, toPlaylistResp(p, "owner"))
}
