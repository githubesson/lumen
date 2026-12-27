package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	_ "golang.org/x/image/webp"

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/pathsafe"
	"github.com/githubesson/lumen/internal/preview"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

// Share wires the endpoints that let a user copy a Lumen track link into
// Discord and get a Spotify/Apple-Music-style inline video preview. Three
// endpoints are involved:
//
//   - POST /api/tracks/{id}/share?t=N&d=N — authenticated: mints a signed share URL
//   - GET  /share/track/{id}?t=N&d=N&sig=X — public: HTML with scraper OG tags
//   - GET  /api/public/previews/{id}.mp4   — public: the selected MP4 referenced by og:video
//
// The signature on the share URL proves an authenticated user generated it,
// which bounds how many distinct (track, start_sec, duration_sec) previews the
// ffmpeg builder can be asked to produce. The signature on the MP4 URL is shorter-
// lived and rotates hourly so Discord's CDN keeps the cached video across
// a listening session without the URL ever leaking past ~2 hours.
type Share struct {
	Library      *library.Store
	Storage      storage.Storage
	Ingest       *ingest.Service
	Preview      *preview.Builder
	TIDAL        *tidal.Client
	ShareSignKey []byte
	// StartJob registers a background job with the server's worker group so
	// shutdown drains it. Without it an in-flight ffmpeg prewarm is killed at
	// SIGTERM, leaving a partial file in the preview cache.
	StartJob func(func())
}

// isTIDALTrack reports whether the row is a materialized TIDAL track: audio
// lives behind the TIDAL proxy (file_path is a virtual "tidal:<id>" ref), not
// on the local filesystem.
func isTIDALTrack(t *library.TrackDetail) bool {
	return strings.EqualFold(t.Source, trackref.SourceTIDAL) && t.ExternalID != ""
}

type shareLinkResp struct {
	URL         string `json:"url"`
	StartSec    int    `json:"start_sec"`
	DurationSec int    `json:"duration_sec"`
}

type publicShareResp struct {
	TrackID            string `json:"track_id"`
	Title              string `json:"title"`
	Artist             string `json:"artist,omitempty"`
	Album              string `json:"album,omitempty"`
	AlbumID            string `json:"album_id,omitempty"`
	StartSec           int    `json:"start_sec"`
	DurationMS         int    `json:"duration_ms"`
	PreviewDurationSec int    `json:"preview_duration_sec"`
	PreviewURL         string `json:"preview_url"`
	StoryURL           string `json:"story_url,omitempty"`
	StoryBackgroundURL string `json:"story_background_url,omitempty"`
	EmbedURL           string `json:"embed_url,omitempty"`
	AudioURL           string `json:"audio_url,omitempty"`
	CoverURL           string `json:"cover_url,omitempty"`
	AccentColor        string `json:"accent_color,omitempty"`
	CanonicalURL       string `json:"canonical_url"`
	OpenURL            string `json:"open_url"`
}

const maxStoryBackgroundUploadBytes int64 = 24 << 20

// Upper bound on a TIDAL audio file assembled to a temp file for a preview
// build. A 24-bit/192kHz FLAC of a 20-minute track lands well under this.
const maxPreviewSourceBytes int64 = 1 << 30

type signedMediaRequest struct {
	id             uuid.UUID
	exp            int64 // Zero for non-expiring share links.
	startSec       int
	durationSec    int
	hasDurationSec bool
}

func (req signedMediaRequest) urlDurationSec() int {
	if req.hasDurationSec {
		return req.durationSec
	}
	return 0
}

func parseSignedPreviewDuration(raw string) (durationSec int, hasDuration bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return int(preview.DefaultPreviewDuration / time.Second), false, nil
	}
	durationSec, err = strconv.Atoi(raw)
	if err != nil || durationSec <= 0 || durationSec > int(preview.MaximumPreviewDuration/time.Second) {
		return 0, true, errors.New("bad duration")
	}
	return durationSec, true, nil
}

func requestedPreviewDuration(raw string, trackDurationMS int) (durationSec int, hasDuration bool, err error) {
	durationSec, hasDuration, err = parseSignedPreviewDuration(raw)
	if err != nil || !hasDuration {
		return durationSec, hasDuration, err
	}
	maxDuration := maximumPreviewDurationSec(trackDurationMS)
	minDuration := min(int(preview.MinimumPreviewDuration/time.Second), maxDuration)
	if durationSec < minDuration {
		return 0, true, errors.New("duration below minimum")
	}
	return min(durationSec, maxDuration), true, nil
}

func maximumPreviewDurationSec(trackDurationMS int) int {
	maximum := int(preview.MaximumPreviewDuration / time.Second)
	if trackDurationMS <= 0 {
		return maximum
	}
	trackSeconds := int(math.Ceil(float64(trackDurationMS) / 1000))
	return min(maximum, max(1, trackSeconds))
}

func effectivePreviewDurationSec(durationSec, trackDurationMS int) int {
	if trackDurationMS <= 0 {
		return durationSec
	}
	return min(durationSec, maximumPreviewDurationSec(trackDurationMS))
}

func maximumPreviewStartSec(trackDurationMS, durationSec int) int {
	remainingMS := int64(trackDurationMS) - int64(durationSec)*1000
	if remainingMS <= 0 {
		return 0
	}
	return int(remainingMS / 1000)
}

func (h *Share) verifySignedRequest(w http.ResponseWriter, q url.Values, id uuid.UUID, withExpiry bool) (signedMediaRequest, bool) {
	req := signedMediaRequest{id: id}
	var err error
	req.startSec, err = strconv.Atoi(q.Get("t"))
	if err != nil || req.startSec < 0 {
		http.Error(w, "bad t", http.StatusBadRequest)
		return req, false
	}
	req.durationSec, req.hasDurationSec, err = parseSignedPreviewDuration(q.Get("d"))
	if err != nil {
		http.Error(w, "bad d", http.StatusBadRequest)
		return req, false
	}
	sig := q.Get("sig")
	if withExpiry {
		req.exp, err = strconv.ParseInt(q.Get("exp"), 10, 64)
		if err != nil {
			http.Error(w, "bad exp", http.StatusBadRequest)
			return req, false
		}
		if req.hasDurationSec {
			err = auth.VerifyPreviewURLWithDuration(
				h.ShareSignKey, id.String(), req.startSec, req.durationSec, sig, req.exp, time.Now(),
			)
		} else {
			err = auth.VerifyPreviewURL(h.ShareSignKey, id.String(), req.startSec, sig, req.exp, time.Now())
		}
	} else if req.hasDurationSec {
		err = auth.VerifyShareURLWithDuration(h.ShareSignKey, id.String(), req.startSec, req.durationSec, sig)
	} else {
		err = auth.VerifyShareURL(h.ShareSignKey, id.String(), req.startSec, sig)
	}
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return req, false
	}
	return req, true
}

// Create mints a signed share URL for (track, start_sec, duration_sec). The URL
// is long-lived — users paste it in chat and it needs to keep working. Requires
// auth because it indirectly permits preview-MP4 generation.
func (h *Share) Create(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	if len(h.ShareSignKey) == 0 {
		http.Error(w, "signing not configured", http.StatusServiceUnavailable)
		return
	}
	ref, err := trackref.Parse(chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	var id uuid.UUID
	switch ref.Source {
	case trackref.SourceLocal:
		id = ref.LocalID
	case trackref.SourceTIDAL:
		// Browse-only TIDAL tracks have no row yet. Materialize the hidden
		// row (same mechanism playlist-add uses) so the signed public
		// endpoints get the stable UUID they are keyed on — share links are
		// long-lived, so the row must outlive this request.
		id, err = materializeTIDALTrack(r.Context(), h.Library, h.TIDAL, ref.ID)
		if err != nil {
			if !errors.Is(err, tidal.ErrNotConfigured) {
				slog.Warn("share create: tidal track materialize failed",
					"tidal_track", ref.ID, "user", u.ID, "err", err)
			}
			writeTIDALError(w, err, "TIDAL refused this track", "tidal track lookup failed")
			return
		}
	default:
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	startSec, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("t")))
	if err != nil || startSec < 0 {
		http.Error(w, "bad t", http.StatusBadRequest)
		return
	}
	// Verify the user can actually see this track — no point minting a
	// share URL that will 404 for the scraper (and leaks track existence
	// to unauthorized users besides).
	t, err := h.Library.GetTrack(r.Context(), id, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// Share links are public, so they only cover the shared library. A
	// personal upload is its owner's private file; the public routes refuse
	// it (GetTrackPublic), so say so now instead of minting a dead link.
	if t.OwnerID != nil {
		http.Error(w, "personal uploads can't be shared; only tracks in the shared library can", http.StatusForbidden)
		return
	}
	id = t.ID // another one if its file was replaced
	durationSec, hasDurationSec, err := requestedPreviewDuration(r.URL.Query().Get("d"), t.DurationMS)
	if err != nil {
		http.Error(w, "bad d", http.StatusBadRequest)
		return
	}
	// Clamp start so the selected window stays within the track.
	maxStart := maximumPreviewStartSec(t.DurationMS, durationSec)
	if startSec > maxStart {
		startSec = maxStart
	}

	var sig string
	if hasDurationSec {
		sig = auth.SignShareURLWithDuration(h.ShareSignKey, id.String(), startSec, durationSec)
	} else {
		// Requests from pre-duration clients keep the original signature and URL
		// shape, which makes a rolling client/server upgrade safe.
		sig = auth.SignShareURL(h.ShareSignKey, id.String(), startSec)
	}
	base := resolveBaseURL(r)
	urlDurationSec := 0
	if hasDurationSec {
		urlDurationSec = durationSec
	}
	url := sharePageURL(base, id, startSec, urlDurationSec, sig)

	// Pre-warm the MP4 so the first Discord scrape doesn't have to wait on
	// ffmpeg. Fire-and-forget with a detached context — the request context
	// would be cancelled the moment we return, killing ffmpeg mid-run.
	switch {
	case h.Preview == nil:
		slog.Warn("preview prewarm skipped: builder not configured",
			"track_id", id.String())
	case !isTIDALTrack(t) && !pathsafe.WithinAnyRoot(h.Ingest.AllRoots(r.Context()), t.FilePath):
		slog.Warn("preview prewarm skipped: file outside configured roots",
			"track_id", id.String(), "file_path", t.FilePath)
	default:
		// Renders are cached per (track, start, duration) and served to anyone
		// with a share link, so build from the public view of the track: a
		// global track must not carry the sharer's personal album art.
		pub, err := h.Library.GetTrackPublic(r.Context(), id)
		if err != nil {
			slog.Warn("preview prewarm skipped: public track lookup failed",
				"track_id", id.String(), "err", err)
			break
		}
		clip := signedMediaRequest{id: id, startSec: startSec, durationSec: durationSec}
		job := func() { h.prewarmPreview(pub, clip) }
		if h.StartJob != nil {
			h.StartJob(job)
		} else {
			safego.Go("preview prewarm", job)
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	_ = json.NewEncoder(w).Encode(shareLinkResp{
		URL:         url,
		StartSec:    startSec,
		DurationSec: effectivePreviewDurationSec(durationSec, t.DurationMS),
	})
}

// prewarmPreview builds a new share's preview MP4 off-request. Its story video
// isn't prewarmed: that takes several times the CPU, and only the mobile app's
// Instagram share needs one, so it is rendered when asked for (see
// servePublicStory).
func (h *Share) prewarmPreview(t *library.TrackDetail, clip signedMediaRequest) {
	if _, ok := h.Preview.CachedPreview(clip.id.String(), clip.startSec, clip.durationSec); ok {
		return
	}
	slog.Info("preview prewarm starting",
		"track_id", clip.id.String(),
		"start_sec", clip.startSec,
		"duration_sec", clip.durationSec,
		"source", t.Source,
		"cover_key", t.CoverArtPath)
	// Not bound to the request, which is over before ffmpeg is. A failure is
	// logged by the build and not remembered, so the first request for the clip
	// gets a try of its own.
	out, err := h.buildPublicPreview(context.Background(), t, clip, false, "preview prewarm")
	if err != nil {
		return
	}
	slog.Info("preview prewarm built", "track_id", clip.id.String(), "path", out)
}

type publicShare struct {
	signedMediaRequest
	track                  *library.TrackDetail
	base, sig              string
	title, artist, albumID string
	coverURL, accentColor  string
	signedAt               time.Time
}

// loadPublicShare verifies the original link before looking up the current
// public track. URLs must keep the original ID even if the track was replaced.
func (h *Share) loadPublicShare(w http.ResponseWriter, r *http.Request) (*publicShare, bool) {
	if len(h.ShareSignKey) == 0 {
		http.Error(w, "signing not configured", http.StatusServiceUnavailable)
		return nil, false
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return nil, false
	}
	q := r.URL.Query()
	req, ok := h.verifySignedRequest(w, q, id, false)
	if !ok {
		return nil, false
	}
	t, err := h.Library.GetTrackPublic(r.Context(), id)
	if err != nil {
		// Personal uploads are private even when the owner opens the link.
		http.Error(w, "not found", http.StatusNotFound)
		return nil, false
	}
	share := &publicShare{
		signedMediaRequest: req,
		track:              t,
		base:               resolveBaseURL(r),
		sig:                q.Get("sig"),
		title:              t.Title,
		artist:             primaryArtistName(t),
		signedAt:           time.Now(),
	}
	if share.title == "" {
		share.title = "Untitled track"
	}
	if t.AlbumID != nil {
		share.albumID = t.AlbumID.String()
		coverPath, _ := signedAlbumCoverPath(h.ShareSignKey, *t.AlbumID, t.OwnerID, share.signedAt)
		share.coverURL = share.base + coverPath
		share.accentColor = h.accentColorForTrack(r.Context(), t)
	}
	return share, true
}

func (s *publicShare) pageMeta(separator string) shareMeta {
	description := s.artist
	if album := s.track.AlbumTitle; album != "" {
		if description != "" {
			description += separator
		}
		description += album
	}
	return shareMeta{
		Title:       s.title,
		Description: description,
		Artist:      s.artist,
		CoverURL:    s.coverURL,
		ThemeColor:  s.accentColor,
		Landing:     shareFrontendURL(s.base, s.id, s.startSec, s.urlDurationSec(), s.sig),
	}
}

// Page gives chat scrapers stable media URLs and redirects browsers to
// the preview player with a script and a link fallback.
func (h *Share) Page(w http.ResponseWriter, r *http.Request) {
	s, ok := h.loadPublicShare(w, r)
	if !ok {
		return
	}
	meta := s.pageMeta(" · ")
	meta.Album = s.track.AlbumTitle
	meta.Canonical = sharePageURL(s.base, s.id, s.startSec, s.urlDurationSec(), s.sig)
	meta.VideoURL = sharePreviewVideoURL(s.base, s.id, s.startSec, s.urlDurationSec(), s.sig)
	meta.DurationSec = effectivePreviewDurationSec(s.durationSec, s.track.DurationMS)
	meta.IconURL = s.base + lumenIconPath
	meta.VideoDownloadURL = downloadURL(meta.VideoURL)
	meta.AudioDownloadURL = downloadURL(sharePreviewAudioURL(s.base, s.id, s.startSec, s.urlDurationSec(), s.sig))
	html := renderSharePage(meta)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Short cache — Discord's scraper respects this, and we want updates
	// to metadata to show up quickly when the track gets re-shared.
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = io.WriteString(w, html)
}

// previewURL signs the player video. The same signature covers the audio
// and story variants of this clip.
func (s *publicShare) previewURL(key []byte) (videoURL string, exp int64, sig string) {
	if s.hasDurationSec {
		exp, sig = auth.SignPreviewURLWithDuration(key, s.id.String(), s.startSec, s.durationSec, s.signedAt)
	} else {
		exp, sig = auth.SignPreviewURL(key, s.id.String(), s.startSec, s.signedAt)
	}
	path := s.base + "/api/public/previews/" + s.id.String() + ".mp4"
	return signedPreviewMediaURL(path, s.startSec, s.urlDurationSec(), exp, sig), exp, sig
}

// PublicInfo returns expiring media URLs and metadata for the preview player.
func (h *Share) PublicInfo(w http.ResponseWriter, r *http.Request) {
	s, ok := h.loadPublicShare(w, r)
	if !ok {
		return
	}
	previewURL, exp, sig := s.previewURL(h.ShareSignKey)
	duration := s.urlDurationSec()
	storyURL := func(route string) string {
		path := s.base + route + s.id.String() + ".mp4"
		return signedPreviewMediaURL(path, s.startSec, duration, exp, sig)
	}
	resp := publicShareResp{
		TrackID:            s.id.String(),
		Title:              s.title,
		Artist:             s.artist,
		Album:              s.track.AlbumTitle,
		AlbumID:            s.albumID,
		StartSec:           s.startSec,
		DurationMS:         s.track.DurationMS,
		PreviewDurationSec: effectivePreviewDurationSec(s.durationSec, s.track.DurationMS),
		PreviewURL:         previewURL,
		AudioURL:           signedPreviewAudioURL(s.base, s.id, s.startSec, duration, exp, sig),
		StoryURL:           storyURL("/api/public/stories/"),
		StoryBackgroundURL: storyURL("/api/public/story-backgrounds/"),
		EmbedURL:           shareEmbedURL(s.base, s.id, s.startSec, duration, s.sig),
		CoverURL:           s.coverURL,
		AccentColor:        s.accentColor,
		CanonicalURL:       sharePageURL(s.base, s.id, s.startSec, duration, s.sig),
		OpenURL:            s.base + "/library",
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(resp)
}

// parseSignedMediaRequest implements the shared front half of every public
// signed-media handler: the not-configured guard, the ".mp4"/".m4a"-suffixed id, the
// t parameter, and signature verification. withExpiry selects between the
// hourly-rotating preview signature (exp+sig) and the long-lived share
// signature (sig only). Returns ok=false once a response has been written.
func (h *Share) parseSignedMediaRequest(w http.ResponseWriter, r *http.Request, withExpiry bool) (signedMediaRequest, bool) {
	var req signedMediaRequest
	if len(h.ShareSignKey) == 0 || h.Preview == nil {
		http.Error(w, "preview not configured", http.StatusServiceUnavailable)
		return req, false
	}
	raw := chi.URLParam(r, "id")
	if ext := filepath.Ext(raw); ext == ".mp4" || ext == ".m4a" {
		raw = strings.TrimSuffix(raw, ext)
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return req, false
	}
	req, ok := h.verifySignedRequest(w, r.URL.Query(), id, withExpiry)
	if !ok {
		return req, false
	}
	return h.currentMediaRequest(w, r, req)
}

// currentMediaRequest points req at the track that took the place of the
// shared one, if its file was replaced: clips are stored by track id, and one
// of the old recording may still be there.
func (h *Share) currentMediaRequest(w http.ResponseWriter, r *http.Request, req signedMediaRequest) (signedMediaRequest, bool) {
	now, err := h.Library.CurrentTrack(r.Context(), req.id)
	if err != nil {
		slog.Error("share: track lookup failed", "track_id", req.id.String(), "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return req, false
	}
	req.id = now
	return req, true
}

// loadPublicTrack loads the track behind a verified signed-media request and
// applies the same path-traversal guard the /stream handler uses. logLabel
// names the endpoint in warn logs (e.g. "story serve"). TIDAL rows skip the
// root guard: their file_path is a virtual "tidal:<id>" ref, not a
// filesystem path.
func (h *Share) loadPublicTrack(w http.ResponseWriter, r *http.Request, id uuid.UUID, logLabel string) (*library.TrackDetail, bool) {
	t, err := h.Library.GetTrackPublic(r.Context(), id)
	if err != nil {
		slog.Warn(logLabel+": track lookup failed",
			"track_id", id.String(), "err", err)
		http.Error(w, "not found", http.StatusNotFound)
		return nil, false
	}
	if !isTIDALTrack(t) && !pathsafe.WithinAnyRoot(h.Ingest.AllRoots(r.Context()), t.FilePath) {
		slog.Warn(logLabel+": file path outside configured roots",
			"track_id", id.String(), "file_path", t.FilePath)
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil, false
	}
	return t, true
}

// requirePublicTrack 404s unless id is a live shared-library track. The
// signed media routes call it before anything else because they serve
// already rendered clips straight from disk: a render can outlive its
// track's deletion, and clips of personal uploads predate the rule that
// those aren't shareable. It is one indexed lookup.
func (h *Share) requirePublicTrack(w http.ResponseWriter, r *http.Request, id uuid.UUID, logLabel string) bool {
	ok, err := h.Library.TrackIsPublic(r.Context(), id)
	if err != nil {
		slog.Error(logLabel+": track lookup failed", "track_id", id.String(), "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false
	}
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return false
	}
	return true
}

// resolveBuildAudio points in at a local file with the audio for the window it
// selects. Local tracks point straight at their file on disk; for TIDAL
// tracks the segments covering the window are assembled (fetch + decrypt +
// concat) to a temp file first. That assembly is the expensive path, so
// callers should check the preview cache before asking for it. The returned
// cleanup is always safe to call.
func (h *Share) resolveBuildAudio(ctx context.Context, t *library.TrackDetail, in *preview.Input) (func(), error) {
	noop := func() {}
	if !isTIDALTrack(t) {
		in.AudioPath = t.FilePath
		return noop, nil
	}
	if h.TIDAL == nil {
		return noop, tidal.ErrNotConfigured
	}
	// The slot is held until cleanup so the number of temp files alive at once
	// stays bounded, not just the number of downloads.
	if err := tidalAudioSem.Acquire(ctx, 1); err != nil {
		return noop, err
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { tidalAudioSem.Release(1) }) }
	tmp, err := os.CreateTemp("", "lumen-tidal-audio-*")
	if err != nil {
		release()
		return noop, err
	}
	cleanup := func() {
		_ = os.Remove(tmp.Name())
		release()
	}
	// Bounded: most callers are signature-only (no cookie), and the temp dir
	// is commonly tmpfs — i.e. RAM. A misbehaving proxy that streams
	// indefinitely, or a handful of concurrent preview builds for long
	// lossless tracks, would otherwise fill it.
	begins, err := h.TIDAL.SaveWindow(ctx, t.ExternalID,
		time.Duration(in.StartSec)*time.Second, time.Duration(in.DurationSec)*time.Second,
		tmp, maxPreviewSourceBytes)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		cleanup()
		return noop, err
	}
	in.AudioPath, in.AudioStart = tmp.Name(), begins
	return cleanup, nil
}

// writeAudioResolveError maps a resolveBuildAudio failure to a response.
func writeAudioResolveError(w http.ResponseWriter, err error) {
	if !writeTIDALUnavailable(w, err, "TIDAL refused this track") {
		http.Error(w, "preview generation failed", http.StatusInternalServerError)
	}
}

// coverPathWithFallback materializes the cover for ffmpeg, downgrading to a
// coverless render on failure (non-fatal). failMsg is the endpoint-specific
// warn message. The returned cleanup is always safe to call.
func (h *Share) coverPathWithFallback(ctx context.Context, t *library.TrackDetail, id uuid.UUID, failMsg string) (string, func()) {
	coverFSPath, cleanupCover, err := h.coverToTemp(ctx, t)
	if err != nil {
		if t.CoverArtPath != "" || t.CoverURL != "" {
			slog.Warn(failMsg,
				"track_id", id.String(), "cover_key", t.CoverArtPath, "err", err)
		}
		coverFSPath = ""
	}
	return coverFSPath, cleanupCover
}

// serveMediaFile streams a built MP4 with the shared open/stat error policy.
// missingMsg is the body for an unopenable file ("preview missing" / "story
// missing"); cacheControl is the endpoint's Cache-Control value.
func serveMediaFile(w http.ResponseWriter, r *http.Request, outPath, missingMsg, cacheControl string) {
	serveFileAs(w, r, outPath, "video/mp4", missingMsg, cacheControl)
}

// serveFileAs is serveMediaFile with an explicit Content-Type.
func serveFileAs(w http.ResponseWriter, r *http.Request, outPath, contentType, missingMsg, cacheControl string) {
	f, err := os.Open(outPath)
	if err != nil {
		http.Error(w, missingMsg, http.StatusInternalServerError)
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", cacheControl)
	http.ServeContent(w, r, filepath.Base(outPath), stat.ModTime(), f)
}

// immutableCacheControl caches a signed media response until its signature
// expires (with a 60s floor so a just-expiring URL still caches briefly).
func immutableCacheControl(exp int64) string {
	remaining := max(exp-time.Now().Unix(), 60)
	return "public, max-age=" + strconv.FormatInt(remaining, 10) + ", immutable"
}

// PublicPreviewVideo serves a stable share-signed preview MP4 URL. It keeps the
// FxEmbed-like same-origin .mp4 URL that scrapers prefer, but avoids a redirect
// hop so Telegram receives the actual media response from the advertised URL.
func (h *Share) PublicPreviewVideo(w http.ResponseWriter, r *http.Request) {
	req, ok := h.parseSignedMediaRequest(w, r, false)
	if !ok || !h.requirePublicTrack(w, r, req.id, "preview video serve") {
		return
	}
	outPath, ok := h.publicPreviewPath(w, r, req, "preview video serve")
	if !ok {
		return
	}
	// ?download=1 (the Discord card's button) names the file after the
	// track so the browser saves it instead of playing it.
	if wantsDownload(r) {
		h.setClipAttachment(w, r, req.id, ".mp4")
	}
	serveMediaFile(w, r, outPath, "preview missing", "public, max-age=3600")
}

// Embed renders a small public player for clients that explicitly request the
// embed_url returned by PublicInfo. Scraper metadata stays pointed at the
// direct generated MP4 flow instead.
func (h *Share) Embed(w http.ResponseWriter, r *http.Request) {
	s, ok := h.loadPublicShare(w, r)
	if !ok {
		return
	}
	meta := s.pageMeta(" - ")
	meta.VideoURL, _, _ = s.previewURL(h.ShareSignKey)
	html := renderShareEmbedPage(meta)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = io.WriteString(w, html)
}

// PublicPreview serves the selected MP4. First-hit generates it via ffmpeg (a
// handful of seconds); subsequent hits stream straight from disk. Discord's
// media proxy also caches aggressively, so the ffmpeg path only runs once
// per (track, start_sec, duration_sec) per cache-rotation window.
func (h *Share) PublicPreview(w http.ResponseWriter, r *http.Request) {
	req, ok := h.parseSignedMediaRequest(w, r, true)
	if !ok || !h.requirePublicTrack(w, r, req.id, "preview serve") {
		return
	}
	outPath, ok := h.publicPreviewPath(w, r, req, "preview serve")
	if !ok {
		return
	}
	serveMediaFile(w, r, outPath, "preview missing", immutableCacheControl(req.exp))
}

// Callers check that the track is still public before using a cached clip.
func (h *Share) publicPreviewPath(w http.ResponseWriter, r *http.Request, req signedMediaRequest, logLabel string) (string, bool) {
	if path, ok := h.Preview.CachedPreview(req.id.String(), req.startSec, req.durationSec); ok {
		return path, true
	}
	t, ok := h.loadPublicTrack(w, r, req.id, logLabel)
	if !ok {
		return "", false
	}
	path, err := h.buildPublicPreview(r.Context(), t, req, true, logLabel)
	if err != nil {
		writePublicBuildError(w, err, "preview generation failed")
		return "", false
	}
	return path, true
}

// buildPublicPreview materializes the audio and cover for t and builds the
// square preview MP4, coalescing concurrent requests for the same output.
// useFailures is runPublicBuild's.
func (h *Share) buildPublicPreview(ctx context.Context, t *library.TrackDetail, req signedMediaRequest, useFailures bool, logPrefix string) (string, error) {
	key := publicBuildKey("preview", req.id.String(), req.startSec, req.durationSec)
	return runPublicBuild(ctx, key, useFailures, func(ctx context.Context) (string, error) {
		// Another build may have finished since the caller looked, and TIDAL
		// audio is expensive to fetch for nothing.
		if outPath, ok := h.Preview.CachedPreview(req.id.String(), req.startSec, req.durationSec); ok {
			return outPath, nil
		}
		in := preview.Input{
			TrackID:     req.id.String(),
			StartSec:    req.startSec,
			DurationSec: req.durationSec,
		}
		cleanupAudio, err := h.resolveBuildAudio(ctx, t, &in)
		if err != nil {
			slog.Error(logPrefix+": audio materialize failed",
				"track_id", req.id.String(), "source", t.Source, "err", err)
			return "", audioResolveError{err}
		}
		defer cleanupAudio()
		// Non-fatal — builder will emit an audio-only (black frame) MP4.
		coverFSPath, cleanupCover := h.coverPathWithFallback(ctx, t, req.id,
			logPrefix+": cover materialize failed; falling back to audio-only")
		defer cleanupCover()
		in.CoverPath = coverFSPath

		outPath, err := h.Preview.EnsureBuilt(ctx, in)
		if err != nil {
			slog.Error(logPrefix+": EnsureBuilt failed",
				"track_id", req.id.String(),
				"start_sec", req.startSec,
				"audio_path", in.AudioPath,
				"cover_path", coverFSPath,
				"err", err)
			return "", err
		}
		return outPath, nil
	})
}

// coverToTemp materializes the cover art to a readable local path so ffmpeg
// can mux it as the static video frame. Local covers come from storage;
// materialized streamed tracks (no storage key) fall back to their remote
// CDN artwork via the in-RAM cover cache.
//
// Returns (path, cleanup, err). cleanup is always safe to call even on
// error or when no temp file was created.
func (h *Share) coverToTemp(ctx context.Context, t *library.TrackDetail) (string, func(), error) {
	noop := func() {}
	if t.CoverArtPath == "" {
		if t.CoverURL != "" {
			return remoteCoverToTemp(t.CoverURL)
		}
		return "", noop, errors.New("no cover")
	}
	body, _, err := h.Storage.Get(ctx, t.CoverArtPath)
	if err != nil {
		return "", noop, err
	}
	defer body.Close()

	return writeTempCover(body, "lumen-cover-*"+filepath.Ext(t.CoverArtPath))
}

func writeTempCover(body io.Reader, pattern string) (string, func(), error) {
	noop := func() {}
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", noop, err
	}
	cleanup := func() { _ = os.Remove(tmp.Name()) }
	if _, err := io.Copy(tmp, body); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", noop, err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", noop, err
	}
	return tmp.Name(), cleanup, nil
}

// remoteCoverToTemp fetches an allowed remote cover (TIDAL CDN artwork) into
// a temp file. Goes through the shared in-RAM cover cache, so repeated
// builds for the same album don't re-hit the CDN.
func remoteCoverToTemp(rawURL string) (string, func(), error) {
	noop := func() {}
	u, err := allowedRemoteCoverURL(rawURL)
	if err != nil {
		return "", noop, err
	}
	data, _, err := coverCache.fetchCached(u)
	if err != nil {
		return "", noop, err
	}
	return writeTempCover(bytes.NewReader(data), "lumen-cover-*"+filepath.Ext(u.Path))
}
func formInt(r *http.Request, name string) (int, error) {
	raw := strings.TrimSpace(r.FormValue(name))
	if raw == "" {
		return 0, errors.New("missing int field")
	}
	return strconv.Atoi(raw)
}

func formFloatDefault(r *http.Request, name string, fallback float64) float64 {
	raw := strings.TrimSpace(r.FormValue(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	return v
}
