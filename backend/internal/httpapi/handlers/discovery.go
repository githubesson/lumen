package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/discovery"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

type Discovery struct {
	DB      *pgxpool.Pool
	Library *library.Store
	TIDAL   *tidal.Client
}

type discoveryMixResp struct {
	ID       string              `json:"id"`
	Title    string              `json:"title"`
	Subtitle string              `json:"subtitle"`
	Tracks   []trackListItemResp `json:"tracks"`
	NextPage int                 `json:"next_page,omitempty"`
	Station  string              `json:"station,omitempty"`
}

type discoveryHomeResp struct {
	Mixes        []discoveryMixResp `json:"mixes"`
	ReleaseRadar discoveryMixResp   `json:"release_radar"`
}

func discoveryMix(m discovery.Mix) discoveryMixResp {
	resp := discoveryMixResp{ID: m.ID, Title: m.Title, Subtitle: m.Subtitle, Tracks: make([]trackListItemResp, 0, len(m.Tracks)), NextPage: m.NextPage, Station: m.Station}
	for _, t := range m.Tracks {
		it := makeTrackListItemResp(t.TrackListItem, t.Favorited, true)
		it.SourceAlbumID = t.SourceAlbumID
		if t.ID == uuid.Nil {
			it.DBTrackID = ""
		}
		resp.Tracks = append(resp.Tracks, it)
	}
	return resp
}

func (h *Discovery) Home(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	daily, radar, err := discovery.Home(r.Context(), h.DB, u.ID, time.Now())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	resp := discoveryHomeResp{Mixes: make([]discoveryMixResp, 0, len(daily)), ReleaseRadar: discoveryMix(radar)}
	for _, m := range daily {
		resp.Mixes = append(resp.Mixes, discoveryMix(m))
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, resp)
}

func (h *Discovery) Radio(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page := 0
	if q.Has("page") {
		n, err := strconv.ParseUint(q.Get("page"), 10, 31)
		if err != nil {
			http.Error(w, "bad page", http.StatusBadRequest)
			return
		}
		page = int(n)
	}
	raw := q.Get("seed")
	ref, err := trackref.Parse(raw)
	if err != nil || !dbtext.Valid(ref.ID) {
		http.Error(w, "bad track id", http.StatusBadRequest)
		return
	}
	if q.Has("station") {
		station, err := uuid.Parse(q.Get("station"))
		if err != nil || page == 0 {
			http.Error(w, "bad station", http.StatusBadRequest)
			return
		}
		origin := trackref.Canonical(ref.Source, ref.LocalID, ref.ID)
		m, err := discovery.ContinueRadio(r.Context(), h.DB, u.ID, origin, station, page)
		writeRadio(w, m, err)
		return
	}
	id, err := resolveSongRowID(r.Context(), h.Library, h.TIDAL, u.ID, raw, false)
	var remote *tidal.Track
	if errors.Is(err, library.ErrNotFound) && ref.Source == trackref.SourceTIDAL {
		if h.TIDAL == nil {
			writeTrackResolveError(w, tidal.ErrNotConfigured)
			return
		}
		t, lookupErr := h.TIDAL.Track(r.Context(), ref.ID)
		if lookupErr != nil {
			writeTrackResolveError(w, fmt.Errorf("%w: %w", errTIDALLookup, lookupErr))
			return
		}
		remote = &t
	} else if err != nil {
		writeTrackResolveError(w, err)
		return
	}
	seed := discovery.Seed{ID: id, OriginalID: ref.LocalID, Remote: remote}
	if ref.Source == trackref.SourceTIDAL {
		seed.TIDALID = ref.ID
	}
	m, err := discovery.Radio(r.Context(), h.DB, u.ID, seed, page)
	writeRadio(w, m, err)
}

func writeRadio(w http.ResponseWriter, m discovery.Mix, err error) {
	if err != nil {
		writeStoreError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, discoveryMix(m))
}

func (h *Discovery) Releases(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	tracks, warnings, err := discovery.Releases(r.Context(), h.DB, h.TIDAL, u.ID, time.Now())
	if err != nil {
		if !writeTIDALUnavailable(w, err, "TIDAL refused this release lookup") {
			writeStoreError(w, err)
		}
		return
	}
	resp := struct {
		Tracks   []trackListItemResp `json:"tracks"`
		Warnings []string            `json:"warnings"`
	}{make([]trackListItemResp, 0, len(tracks)), append([]string{}, warnings...)}
	for _, t := range tracks {
		resp.Tracks = append(resp.Tracks, makeTIDALTrackResp(t))
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, resp)
}
