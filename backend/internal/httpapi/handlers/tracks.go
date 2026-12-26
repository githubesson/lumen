package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/audiocache"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/lastfm"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/models"
	"github.com/githubesson/lumen/internal/pathsafe"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

type Tracks struct {
	Library      *library.Store
	Storage      storage.Storage
	Ingest       *ingest.Service
	TIDAL        *tidal.Client
	AudioCache   *audiocache.Cache // of TIDAL's audio; nil keeps none
	CoverSignKey []byte
	LastFM       *lastfm.Service
	Background   context.Context
	StartJob     func(func())
}

// log returns the handler's structured logger, falling back to the slog
// default so call sites never need a nil check.
func (h *Tracks) log() *slog.Logger {
	if h.Ingest != nil && h.Ingest.Logger != nil {
		return h.Ingest.Logger
	}
	return slog.Default()
}

type trackArtistResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type trackDetailResp struct {
	ID            string            `json:"id"`
	DBTrackID     string            `json:"db_track_id,omitempty"`
	Source        string            `json:"source"`
	SourceID      string            `json:"source_id,omitempty"`
	SourceAlbumID string            `json:"source_album_id,omitempty"`
	Title         string            `json:"title"`
	AlbumID       string            `json:"album_id,omitempty"`
	AlbumTitle    string            `json:"album_title,omitempty"`
	TrackNo       int               `json:"track_no,omitempty"`
	DiscNo        int               `json:"disc_no,omitempty"`
	DurationMS    int               `json:"duration_ms"`
	Genre         string            `json:"genre,omitempty"`
	Year          int               `json:"year,omitempty"`
	Composer      string            `json:"composer,omitempty"`
	Comments      string            `json:"comments,omitempty"`
	Format        string            `json:"format"`
	Bitrate       int               `json:"bitrate,omitempty"`
	BitDepth      int               `json:"bit_depth,omitempty"`
	SampleRate    int               `json:"sample_rate,omitempty"`
	Channels      int               `json:"channels,omitempty"`
	FileSize      int64             `json:"file_size"`
	Artists       []trackArtistResp `json:"artists"`
	HasCover      bool              `json:"has_cover"`
	CoverURL      string            `json:"cover_url,omitempty"`
	Favorited     bool              `json:"favorited"`
	Owned         bool              `json:"owned,omitempty"` // true = the viewer's own personal upload (deletable)
	// Unavailable marks a TIDAL track TIDAL no longer lists on its release;
	// a library copy would have been served instead, so it can't play.
	Unavailable bool `json:"unavailable,omitempty"`
	// Only Get fills these: the file the track plays; where the shown tags
	// came from when that's another file, or that they were edited on
	// purpose; and the other metadata versions dedup folded into it, at most
	// library.MaxTrackAliases of AliasCount.
	FileName       string           `json:"file_name,omitempty"`
	TagsFileName   string           `json:"tags_file_name,omitempty"`
	MetadataEdited bool             `json:"metadata_edited,omitempty"`
	Aliases        []trackAliasResp `json:"aliases,omitempty"`
	AliasCount     int              `json:"alias_count,omitempty"`
	// Also only Get's: the tracks linked with this one as other files of the
	// same song, its own included and the shown one first; and the track
	// this one is hidden behind, when it's one of the others.
	Linked   []trackLinkedResp `json:"linked,omitempty"`
	LinkedTo string            `json:"linked_to,omitempty"`
}

type trackListItemResp struct {
	ID            string `json:"id"`
	DBTrackID     string `json:"db_track_id,omitempty"`
	Source        string `json:"source,omitempty"`
	SourceID      string `json:"source_id,omitempty"`
	SourceAlbumID string `json:"source_album_id,omitempty"`
	Title         string `json:"title"`
	AlbumID       string `json:"album_id,omitempty"`
	AlbumTitle    string `json:"album_title,omitempty"`
	TrackNo       int    `json:"track_no,omitempty"`
	DurationMS    int    `json:"duration_ms"`
	Artist        string `json:"artist,omitempty"`
	Aka           string `json:"aka,omitempty"` // " • "-joined alt titles from dedup'd copies
	Favorited     bool   `json:"favorited,omitempty"`
	Owned         bool   `json:"owned,omitempty"` // true = the viewer's own personal upload (deletable)
	CoverURL      string `json:"cover_url,omitempty"`
	// Unavailable marks a TIDAL release entry TIDAL no longer lists and the
	// library has no copy of: shown for completeness, not playable.
	Unavailable bool `json:"unavailable,omitempty"`
}

type trackAliasResp struct {
	FileName    string `json:"file_name"` // base name only; server paths stay private
	Title       string `json:"title,omitempty"`
	ArtistNames string `json:"artist_names,omitempty"`
	AlbumTitle  string `json:"album_title,omitempty"`
}

// trackLinkedResp is one track of a linked group, with its own tags and file.
type trackLinkedResp struct {
	ID          string `json:"id"`
	FileName    string `json:"file_name"` // base name only; server paths stay private
	Title       string `json:"title"`
	ArtistNames string `json:"artist_names,omitempty"`
	AlbumTitle  string `json:"album_title,omitempty"`
	Format      string `json:"format,omitempty"`
	Bitrate     int    `json:"bitrate,omitempty"`
	BitDepth    int    `json:"bit_depth,omitempty"`
	SampleRate  int    `json:"sample_rate,omitempty"`
	DurationMS  int    `json:"duration_ms"`
	FileSize    int64  `json:"file_size"`
	Shown       bool   `json:"shown,omitempty"` // in the library, its tags shown for the group
	Plays       bool   `json:"plays,omitempty"` // its file plays for the group
}

// List and playlist responses expose the same UUID in several fields.
// Format it once per row, retaining the legacy bare-ID list format.
func trackResponseIDs(source string, id uuid.UUID, externalID string, canonical bool) (itemID, dbID, sourceID string) {
	dbID = id.String()
	if source == trackref.SourceLocal {
		if canonical {
			return trackref.SourceLocal + ":" + dbID, dbID, dbID
		}
		return dbID, "", dbID
	}
	if canonical {
		return trackref.Canonical(source, id, externalID), dbID, externalID
	}
	return dbID, dbID, externalID
}

func makeTrackListItemResp(it library.TrackListItem, favorited, canonical bool) trackListItemResp {
	source := sourceOrLocal(it.Source)
	id, dbID, sourceID := trackResponseIDs(source, it.ID, it.ExternalID, canonical)
	r := trackListItemResp{
		ID:         id,
		DBTrackID:  dbID,
		Source:     source,
		SourceID:   sourceID,
		Title:      it.Title,
		AlbumTitle: it.AlbumTitle,
		TrackNo:    it.TrackNo,
		DurationMS: it.DurationMS,
		Artist:     it.Artist,
		Aka:        it.Aka,
		Favorited:  favorited,
		Owned:      it.Owned,
		CoverURL:   proxyRemoteCoverURL(it.CoverURL, remoteCoverWarmRow),
	}
	if it.AlbumID != nil {
		r.AlbumID = it.AlbumID.String()
	}
	return r
}

func (h *Tracks) List(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, offset := pageParams(q)
	query := strings.TrimSpace(q.Get("q"))
	sort := q.Get("sort")
	if !library.ValidTrackSort(sort) {
		http.Error(w, "invalid sort", http.StatusBadRequest)
		return
	}
	items, err := h.Library.ListTracks(r.Context(), library.ListTracksParams{
		ViewerID: u.ID,
		Sort:     sort,
		Limit:    limit,
		Offset:   offset,
		Query:    query,
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	total, err := h.Library.CountTracks(r.Context(), u.ID, query)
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
	out := make([]trackListItemResp, 0, len(items))
	for _, it := range items {
		if _, ok := favs[it.ID]; ok {
			out = append(out, makeTrackListItemResp(it, true, false))
		} else {
			out = append(out, makeTrackListItemResp(it, false, false))
		}
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	data, bodyTag, err := contentTag(out)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// A change beyond this page can change the total without changing a
	// single row. Keep the validator private to the viewer even for shared rows.
	count := w.Header().Get("X-Total-Count")
	tag := `"` + digest([]byte(u.ID.String()+":"+count+":"+bodyTag)) + `"`
	w.Header().Add("Vary", "Cookie, Authorization")
	if notModified(w, r, tag) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(data, '\n')) // match writeJSON's trailing newline
}

// Favorite sets the favorite flag on a track for the current user. It and
// Unfavorite answer 204, or a favoriteReceipt where they can.
func (h *Tracks) Favorite(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, err := resolveSongRowID(r.Context(), h.Library, h.TIDAL, u.ID, chi.URLParam(r, "id"), true)
	if err != nil {
		writeTrackResolveError(w, err)
		return
	}
	if err := h.Library.SetFavorite(r.Context(), u.ID, id, true); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.writeFavoriteReceipt(w, r, u.ID, true)
}

// Unfavorite clears the favorite flag.
func (h *Tracks) Unfavorite(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, err := resolveTrackRowIDForRemoval(r.Context(), h.Library, chi.URLParam(r, "id"))
	if err == nil {
		// The favorite sits on the song's shown track (resolveSongRowID).
		id, err = h.Library.ShownTrack(r.Context(), id)
	}
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeTrackResolveError(w, err)
		return
	}
	if err := h.Library.ClearFavorite(r.Context(), u.ID, id); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.writeFavoriteReceipt(w, r, u.ID, false)
}

type favoriteSummaryResp struct {
	IDs    []string            `json:"ids"`
	Tracks []trackListItemResp `json:"tracks"`
}

// favoriteSummary reads the summary and its ETag, which is in two halves, so
// that a client's list of ids can be recognized whatever its shelf shows.
func (h *Tracks) favoriteSummary(ctx context.Context, userID uuid.UUID, seed string) (out favoriteSummaryResp, tag string, err error) {
	ids, items, err := h.Library.FavoriteSummary(ctx, userID, seed)
	if err != nil {
		return out, "", err
	}
	out = favoriteSummaryResp{IDs: ids, Tracks: makeFavoriteResps(items)}
	shelf, err := json.Marshal(out.Tracks)
	return out, `"` + idsDigest(ids) + "-" + digest(shelf) + `"`, err
}

func idsDigest(ids []string) string {
	data, _ := json.Marshal(ids)
	return digest(data)
}

func makeFavoriteResps(items []library.TrackListItem) []trackListItemResp {
	out := make([]trackListItemResp, 0, len(items))
	for _, it := range items {
		out = append(out, makeTrackListItemResp(it, true, true))
	}
	return out
}

// FavoriteSummary powers the mobile Home shelf and per-track membership checks.
func (h *Tracks) FavoriteSummary(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	out, tag, err := h.favoriteSummary(r.Context(), u.ID, r.URL.Query().Get("seed"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !notModified(w, r, tag) {
		writeJSON(w, http.StatusOK, out)
	}
}

// writeFavoriteReceipt confirms a toggle to a client that says which summary
// it made it to: `base` is that one's ETag, `seed` its shelf's, and for a
// removal `at` is where the track was. If undoing the toggle in the summary
// as it is now gives the ids the client had, then what it shows is exactly
// what's here, and the ETag and shelf are all it lacks. It doesn't matter
// what else was written meanwhile: any difference changes the ids.
func (h *Tracks) writeFavoriteReceipt(w http.ResponseWriter, r *http.Request, userID uuid.UUID, added bool) {
	q := r.URL.Query()
	base, _, _ := strings.Cut(strings.Trim(strongTag(q.Get("base")), `"`), "-")
	at, atErr := strconv.Atoi(q.Get("at"))
	id, idErr := url.PathUnescape(chi.URLParam(r, "id"))
	if base == "" || (atErr != nil && !added) || idErr != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	out, tag, err := h.favoriteSummary(r.Context(), userID, q.Get("seed"))
	if err == nil {
		var before []string
		if added && len(out.IDs) > 0 && out.IDs[0] == id {
			before = out.IDs[1:]
		} else if !added && at >= 0 && at <= len(out.IDs) {
			before = slices.Insert(slices.Clone(out.IDs), at, id)
		}
		if before != nil && idsDigest(before) == base {
			writeJSON(w, http.StatusOK, listReceipt{ETag: tag, Tracks: out.Tracks})
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListFavorites returns the user's favorited tracks: a page of them, or with
// `limit=all` every one. Servers without that take it for no limit and send
// their first page, without an ETag.
func (h *Tracks) ListFavorites(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if q.Get("limit") == "all" {
		var tag string
		items, err := h.Library.AllFavorites(r.Context(), u.ID, func(version string) bool {
			tag = versionTag(version)
			return clientHas(r, tag)
		})
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !notModified(w, r, tag) {
			writeJSON(w, http.StatusOK, makeFavoriteResps(items))
		}
		return
	}
	limit, offset := pageParams(q)
	items, err := h.Library.ListFavorites(r.Context(), u.ID, limit, offset)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeTagged(w, r, makeFavoriteResps(items))
}

// ListRecent returns recently played tracks for the current user.
func (h *Tracks) ListRecent(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	items, err := h.Library.ListRecent(r.Context(), u.ID, limit)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]trackListItemResp, 0, len(items))
	for _, it := range items {
		out = append(out, makeTrackListItemResp(it, it.Favorited, true))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Tracks) Get(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, err := resolveTrackRowID(r.Context(), h.Library, h.TIDAL, u.ID, chi.URLParam(r, "id"), true)
	if err != nil {
		writeTrackResolveError(w, err)
		return
	}
	h.writeTrackDetail(w, r, id, u.ID)
}

// writeTrackDetail writes Get's response for the track row id.
func (h *Tracks) writeTrackDetail(w http.ResponseWriter, r *http.Request, id, viewerID uuid.UUID) {
	resp, err := h.trackDetail(r.Context(), id, viewerID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// trackDetail is Get's response for the track row id.
func (h *Tracks) trackDetail(ctx context.Context, id, viewerID uuid.UUID) (trackDetailResp, error) {
	t, err := h.Library.GetTrack(ctx, id, viewerID)
	if err != nil {
		return trackDetailResp{}, err
	}
	// Not discarded: on error every `_, ok := favs[id]` is false, so every
	// track would serialize favorited:false with a 200 and the user's next
	// click would toggle against stale state, unfavoriting a real favorite.
	favs, err := h.Library.FavoriteIDs(ctx, viewerID, []uuid.UUID{t.ID})
	if err != nil {
		return trackDetailResp{}, err
	}
	_, isFav := favs[t.ID]
	resp := makeTrackDetailResp(t, isFav, viewerID)
	if resp.Source == trackref.SourceTIDAL {
		// A TIDAL id with a saved copy resolves to that copy, so this row has none.
		resp.Unavailable, err = h.Library.TIDALTrackRemoved(ctx, t.ExternalAlbumID, t.ExternalID)
		if err != nil {
			return trackDetailResp{}, err
		}
	}
	if resp.Source != trackref.SourceLocal {
		return resp, nil
	}
	versions, err := h.Library.TrackVersions(ctx, t.ID)
	if err != nil {
		return trackDetailResp{}, err
	}
	// A linked track may play another track's file; its tags are its own
	// file's.
	playing, own := fileName(t.FilePath), fileName(t.RowFilePath)
	resp.FileName, resp.AliasCount, resp.MetadataEdited = playing, versions.Total, versions.Edited
	if t.RowFilePath != t.FilePath && !versions.Edited {
		resp.TagsFileName = own
	}
	for _, al := range versions.Aliases {
		name := fileName(al.FilePath)
		if al.TagsSwapped {
			// Name each version after the file its tags came from. An
			// edit since then means the shown tags came from no file.
			name = own
			if !versions.Edited {
				resp.TagsFileName = fileName(al.FilePath)
			}
		}
		resp.Aliases = append(resp.Aliases, trackAliasResp{
			FileName:    name,
			Title:       al.Title,
			ArtistNames: al.ArtistNames,
			AlbumTitle:  al.AlbumTitle,
		})
	}
	if t.LinkedTo != nil {
		resp.LinkedTo = t.LinkedTo.String()
	}
	if t.Linked {
		linked, err := h.Library.LinkedTracks(ctx, t.ID)
		if err != nil {
			return trackDetailResp{}, err
		}
		for _, l := range linked {
			resp.Linked = append(resp.Linked, trackLinkedResp{
				ID:          l.TrackID.String(),
				FileName:    fileName(l.FilePath),
				Title:       l.Title,
				ArtistNames: l.ArtistNames,
				AlbumTitle:  l.AlbumTitle,
				Format:      l.Format,
				Bitrate:     l.Bitrate,
				BitDepth:    l.BitDepth,
				SampleRate:  l.SampleRate,
				DurationMS:  l.DurationMS,
				FileSize:    l.FileSize,
				Shown:       l.Shown,
				Plays:       l.Plays,
			})
		}
	}
	return resp, nil
}

// fileName is the last element of a stored file path, split on either slash
// style: a library indexed on Windows keeps backslashes that filepath.Base
// doesn't split on elsewhere, and the rest of the path must not leak.
func fileName(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func makeTrackDetailResp(t *library.TrackDetail, isFav bool, viewerID uuid.UUID) trackDetailResp {
	source := sourceOrLocal(t.Source)
	id := t.ID.String()
	sourceID := t.ExternalID
	if source != trackref.SourceLocal {
		id = trackref.Canonical(source, t.ID, t.ExternalID)
	} else {
		sourceID = t.ID.String()
	}
	resp := trackDetailResp{
		ID:            id,
		DBTrackID:     t.ID.String(),
		Source:        source,
		SourceID:      sourceID,
		SourceAlbumID: t.ExternalAlbumID,
		Title:         t.Title,
		AlbumTitle:    t.AlbumTitle,
		TrackNo:       t.TrackNo,
		DiscNo:        t.DiscNo,
		DurationMS:    t.DurationMS,
		Genre:         t.Genre,
		Year:          t.Year,
		Composer:      t.Composer,
		Comments:      t.Comments,
		Format:        t.Format,
		Bitrate:       t.Bitrate,
		BitDepth:      t.BitDepth,
		SampleRate:    t.SampleRate,
		Channels:      t.Channels,
		FileSize:      t.FileSize,
		HasCover:      t.CoverArtPath != "" || t.CoverURL != "",
		CoverURL:      proxyRemoteCoverURL(t.CoverURL, remoteCoverWarmFull),
		Favorited:     isFav,
		Owned:         t.OwnerID != nil && *t.OwnerID == viewerID,
		Artists:       make([]trackArtistResp, 0, len(t.Artists)),
	}
	if t.AlbumID != nil {
		resp.AlbumID = t.AlbumID.String()
	}
	for _, a := range t.Artists {
		resp.Artists = append(resp.Artists, trackArtistResp{
			ID:   a.ID.String(),
			Name: a.Name,
			Role: a.Role,
		})
	}
	return resp
}

type trackPatchReq struct {
	Title       *string   `json:"title,omitempty"`
	Year        *int      `json:"year,omitempty"`
	Genre       *string   `json:"genre,omitempty"`
	DiscNo      *int      `json:"disc_no,omitempty"`
	TrackNo     *int      `json:"track_no,omitempty"`
	Artists     *[]string `json:"artists,omitempty"`      // ordered; first primary, rest featured
	AlbumID     *string   `json:"album_id,omitempty"`     // move into an existing album by id; wins over album_title
	AlbumTitle  *string   `json:"album_title,omitempty"`  // "" to detach
	AlbumArtist *string   `json:"album_artist,omitempty"` // "" means compilation
}

// Patch updates track metadata. Admins edit any local track; anyone else only
// their own personal uploads (404 otherwise, as Delete does), and can't move
// a track into an album by id. The updated track is returned in the response
// so the client can refresh without a second GET.
func (h *Tracks) Patch(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	ref, err := trackref.Parse(chi.URLParam(r, "id"))
	if err != nil || ref.Source != trackref.SourceLocal {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	id := ref.LocalID
	var req trackPatchReq
	if !decodeJSON(w, r, &req) {
		return
	}
	var owner *uuid.UUID
	if u.Role != models.RoleAdmin {
		owner = &u.ID
		if req.AlbumID != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	var albumID *uuid.UUID
	if req.AlbumID != nil {
		parsed, perr := uuid.Parse(strings.TrimSpace(*req.AlbumID))
		if perr != nil {
			http.Error(w, "bad album_id", http.StatusBadRequest)
			return
		}
		albumID = &parsed
	}
	err = h.Library.UpdateTrack(r.Context(), id, library.TrackPatch{
		Title:       req.Title,
		Year:        req.Year,
		Genre:       req.Genre,
		DiscNo:      req.DiscNo,
		TrackNo:     req.TrackNo,
		Artists:     req.Artists,
		AlbumID:     albumID,
		AlbumTitle:  req.AlbumTitle,
		AlbumArtist: req.AlbumArtist,
		Owner:       owner,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// Fetch the fresh row for the response so the client doesn't have to GET again.
	t, err := h.Library.GetTrack(r.Context(), id, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// Not discarded: on error every `_, ok := favs[id]` is false, so every
	// track would serialize favorited:false with a 200 and the user's next
	// click would toggle against stale state, unfavoriting a real favorite.
	favs, err := h.Library.FavoriteIDs(r.Context(), u.ID, []uuid.UUID{t.ID})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	_, isFav := favs[t.ID]
	writeJSON(w, http.StatusOK, makeTrackDetailResp(t, isFav, u.ID))
}

// Delete removes a track from the caller's personal library. It hard-deletes
// the DB row (cascading to playlist entries, stats, history, artists, and
// aliases) and then deletes the uploaded file from disk. Only the uploader can
// delete their own personal tracks — global tracks and other users' uploads
// are not owned by the caller and return 404.
func (h *Tracks) Delete(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	ref, err := trackref.Parse(chi.URLParam(r, "id"))
	if err != nil || ref.Source != trackref.SourceLocal {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	id := ref.LocalID
	filePath, err := h.Library.DeletePersonalTrack(r.Context(), id, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// The row is gone; now delete the uploaded file. Personal uploads always
	// live under MUSIC_ROOT/.users/<user-id>/ — verify the path is inside that
	// directory before unlinking so a malformed row can never remove an
	// arbitrary file. A leftover file is harmless (.users is excluded from the
	// watcher and rescan), so removal failures are logged, not surfaced.
	if filePath != "" {
		userDir := filepath.Join(h.Ingest.MusicRoot, ".users", u.ID.String())
		inUserDir, _ := pathsafe.WithinRoot(userDir, filePath)
		if !inUserDir {
			h.log().Warn("delete: personal track path is outside the user's upload dir; file left in place",
				"path", filePath, "track", id, "user", u.ID)
		} else if rmErr := os.Remove(filePath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			h.log().Warn("delete: removing the personal track file failed",
				"path", filePath, "track", id, "user", u.ID, "err", rmErr)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// AdminDelete removes a global track from the shared library. Admin only. It
// hard-deletes the DB row (cascading to playlist entries, stats, history,
// artists, and aliases) and then deletes every on-disk file that fed the track
// — the canonical file plus any deduplicated duplicates — so the watcher and
// rescan don't simply re-ingest it. Personal tracks (owned by a user) are not
// global and return 404; users delete their own uploads via Delete.
//
// Each file is removed only when it sits inside a configured music root and
// outside MUSIC_ROOT/.users/, so a stale row — or a global row that was
// adopted from a personal upload — can never unlink a user's personal file or
// an arbitrary path. A file that can't be removed is logged, not surfaced: the
// DB row is already gone, and a leftover file just gets re-ingested next scan.
func (h *Tracks) AdminDelete(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	ref, err := trackref.Parse(chi.URLParam(r, "id"))
	if err != nil || ref.Source != trackref.SourceLocal {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	id := ref.LocalID
	paths, err := h.Library.DeleteGlobalTrack(r.Context(), id)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		h.log().Error("admin delete: removing the global track row failed",
			"track", id, "user", u.ID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	roots := h.Ingest.AllRoots(r.Context())
	usersDir := filepath.Join(h.Ingest.MusicRoot, ".users")
	removed := 0
	for _, p := range paths {
		if !pathsafe.WithinAnyRoot(roots, p) {
			h.log().Warn("admin delete: track file is outside every configured music root; left in place",
				"path", p, "track", id, "user", u.ID)
			continue
		}
		if inUsersDir, _ := pathsafe.WithinRoot(usersDir, p); inUsersDir {
			// A global row adopted from a personal upload can still point at a
			// file under .users/. That tree is excluded from the watcher and
			// rescan, so leaving the file is harmless — and removing it would
			// delete someone's personal upload out from under them.
			h.log().Warn("admin delete: track file is a personal upload under .users/; left in place",
				"path", p, "track", id, "user", u.ID)
			continue
		}
		if rmErr := os.Remove(p); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			h.log().Warn("admin delete: removing the track file failed",
				"path", p, "track", id, "user", u.ID, "err", rmErr)
			continue
		}
		removed++
	}
	h.log().Info("global track removed",
		"track", id, "user", u.ID, "files", len(paths), "files_removed", removed)
	w.WriteHeader(http.StatusNoContent)
}

type playReq struct {
	Completion float32 `json:"completion,omitempty"` // 0.0 - 1.0
}

type scrobbleReq struct {
	StartedAt       int64   `json:"started_at"`       // Unix seconds UTC
	ListenedSeconds float64 `json:"listened_seconds"` // actual playhead seconds
}

func (h *Tracks) NowPlaying(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, err := resolveSongRowID(r.Context(), h.Library, h.TIDAL, u.ID, chi.URLParam(r, "id"), true)
	if err != nil {
		writeTrackResolveError(w, err)
		return
	}
	h.runLastFM(func(ctx context.Context) error {
		return h.LastFM.NowPlaying(ctx, u.ID, id)
	})
	w.WriteHeader(http.StatusNoContent)
}

// RecordPlay bumps play count + history. The client should call this after a
// meaningful listen (e.g. 30s or 50% of duration).
func (h *Tracks) RecordPlay(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req playReq
	if !decodeOptionalJSON(w, r, &req) {
		return
	}
	if req.Completion < 0 {
		req.Completion = 0
	}
	if req.Completion > 1 {
		req.Completion = 1
	}
	id, err := resolveSongRowID(r.Context(), h.Library, h.TIDAL, u.ID, chi.URLParam(r, "id"), true)
	if err != nil {
		writeTrackResolveError(w, err)
		return
	}
	if err := h.Library.RecordPlay(r.Context(), u.ID, id, req.Completion); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Tracks) Scrobble(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req scrobbleReq
	if !decodeJSON(w, r, &req) {
		return
	}
	startedAt := time.Unix(req.StartedAt, 0)
	if req.StartedAt <= 0 || startedAt.After(time.Now().Add(time.Minute)) {
		http.Error(w, "invalid started_at", http.StatusBadRequest)
		return
	}
	id, err := resolveSongRowID(r.Context(), h.Library, h.TIDAL, u.ID, chi.URLParam(r, "id"), true)
	if err != nil {
		writeTrackResolveError(w, err)
		return
	}
	h.runLastFM(func(ctx context.Context) error {
		return h.LastFM.Scrobble(ctx, u.ID, id, startedAt, req.ListenedSeconds)
	})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Tracks) runLastFM(call func(context.Context) error) {
	if h.LastFM == nil || h.LastFM.Client == nil || !h.LastFM.Client.Configured() {
		return
	}
	run := func() {
		ctx := h.Background
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := call(ctx); err != nil &&
			!errors.Is(err, lastfm.ErrNotConnected) &&
			!errors.Is(err, lastfm.ErrIneligible) {
			h.log().Warn("last.fm submission failed", "err", err)
		}
	}
	if h.StartJob != nil {
		h.StartJob(run)
		return
	}
	safego.Go("lastfm submission", run)
}
