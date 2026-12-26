package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // register webp decoding for uploaded/resized covers

	"github.com/githubesson/lumen/internal/auth"
	"github.com/githubesson/lumen/internal/httpx"
	"github.com/githubesson/lumen/internal/imagesafe"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const maxServedCoverDimension = 1024

// maxCoverUploadBytes caps an admin's cover-art upload. Cover art is small;
// 16 MiB is comfortably above any real album scan while still bounding memory.
const maxCoverUploadBytes int64 = 16 << 20

const maxRemoteCoverBytes int64 = 16 << 20

// privateCoverCache keeps a cover for a day; after that the browser asks again
// with its ETag. Private because an album's cover can be one user's own.
const privateCoverCache = "private, max-age=86400"

var remoteCoverHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		_, err := allowedRemoteCoverURL(req.URL.String())
		return err
	},
}

// TrackCover serves the cover art associated with a single track's album.
func (h *Tracks) TrackCover(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, err := resolveTrackRowID(r.Context(), h.Library, h.TIDAL, u.ID, chi.URLParam(r, "id"), false)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	t, err := h.Library.GetTrack(r.Context(), id, u.ID)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	maxSize := parseCoverMaxSize(r)
	if t.CoverArtPath != "" {
		h.serveStorageObject(w, r, t.CoverArtPath, maxSize)
		return
	}
	if t.CoverURL != "" {
		h.serveRemoteCover(w, r, t.CoverURL)
		return
	}
	http.Error(w, "no cover", http.StatusNotFound)
}

// AlbumCover serves the cover for an album directly.
func (h *Tracks) AlbumCover(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	maxSize := parseCoverMaxSize(r)
	if key, err := h.Library.AlbumCoverPathForViewer(r.Context(), id, u.ID); err == nil {
		h.serveStorageObject(w, r, key, maxSize)
		return
	} else if !errors.Is(err, library.ErrNotFound) {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	cover, err := h.Library.RemoteAlbumCoverForViewer(r.Context(), id, u.ID)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	h.serveRemoteCover(w, r, remoteCoverURLForSize(cover, maxSize))
}

// PutAlbumCover replaces an album's cover art with an uploaded image. Admin
// only. Accepts a multipart form with a single `file` part; the image is
// normalized (decoded, resized, re-encoded as JPEG) and stored content-
// addressed, then the album row is pointed at the new key. Returns the updated
// album so the client can refresh without a second request.
func (h *Tracks) PutAlbumCover(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	data, contentType, ok := readCoverUpload(w, r)
	if !ok {
		return
	}
	key, err := h.Ingest.StoreCoverImage(r.Context(), data, contentType)
	if err != nil || key == "" {
		h.log().Error("album cover: storing the uploaded image failed",
			"album", id, "user", u.ID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := h.Library.SetAlbumCover(r.Context(), id, key); err != nil {
		if errors.Is(err, library.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		h.log().Error("album cover: pointing the album at the new key failed",
			"album", id, "user", u.ID, "key", key, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.log().Info("album cover replaced", "album", id, "user", u.ID, "key", key)
	a, err := h.Library.GetAlbum(r.Context(), id, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	out, err := albumDetailResp(r.Context(), h.Library, a, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// PutTrackCover sets the caller's own cover art for a personal upload: it goes
// on the track's album for that user only, never on the shared album row.
// Same form as PutAlbumCover. Returns the updated track.
func (h *Tracks) PutTrackCover(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	ref, err := trackref.Parse(chi.URLParam(r, "id"))
	if err != nil || ref.Source != trackref.SourceLocal {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	// Check ownership before anything reaches storage.
	if t, err := h.Library.GetTrack(r.Context(), ref.LocalID, u.ID); err != nil || t.OwnerID == nil || *t.OwnerID != u.ID {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	data, contentType, ok := readCoverUpload(w, r)
	if !ok {
		return
	}
	key, err := h.Ingest.StoreCoverImage(r.Context(), data, contentType)
	if err != nil || key == "" {
		h.log().Error("track cover: storing the uploaded image failed",
			"track", ref.LocalID, "user", u.ID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := h.Library.SetPersonalTrackCover(r.Context(), ref.LocalID, u.ID, key); err != nil {
		writeStoreError(w, err)
		return
	}
	h.log().Info("personal track cover set", "track", ref.LocalID, "user", u.ID, "key", key)
	t, err := h.Library.GetTrack(r.Context(), ref.LocalID, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	favs, err := h.Library.FavoriteIDs(r.Context(), u.ID, []uuid.UUID{t.ID})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	_, isFav := favs[t.ID]
	writeJSON(w, http.StatusOK, makeTrackDetailResp(t, isFav, u.ID))
}

// readCoverUpload reads the single `file` part of a cover-upload form and
// checks it is a real, supported image before it can reach storage. On
// failure it has already written the error response.
func readCoverUpload(w http.ResponseWriter, r *http.Request) (data []byte, contentType string, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxCoverUploadBytes)
	if err := r.ParseMultipartForm(maxCoverUploadBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "image too large", http.StatusRequestEntityTooLarge)
			return nil, "", false
		}
		http.Error(w, "bad form", http.StatusBadRequest)
		return nil, "", false
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "no image file", http.StatusBadRequest)
		return nil, "", false
	}
	defer file.Close()
	data, err = io.ReadAll(file)
	if err != nil {
		http.Error(w, "could not read upload", http.StatusBadRequest)
		return nil, "", false
	}
	_, release, err := imagesafe.Decode(r.Context(), bytes.NewReader(data))
	release()
	if err != nil {
		http.Error(w, "file is not a supported image (jpeg, png, webp)", http.StatusBadRequest)
		return nil, "", false
	}
	return data, header.Header.Get("Content-Type"), true
}

// DeleteAlbumCover clears an album's cover art, reverting it to the
// hash-tinted placeholder. Admin only. The content-addressed blob is left in
// storage since other albums may reference it. Returns the updated album.
func (h *Tracks) DeleteAlbumCover(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	if err := h.Library.ClearAlbumCover(r.Context(), id); err != nil {
		if errors.Is(err, library.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		h.log().Error("album cover: clearing the cover reference failed",
			"album", id, "user", u.ID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.log().Info("album cover removed", "album", id, "user", u.ID)
	a, err := h.Library.GetAlbum(r.Context(), id, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	out, err := albumDetailResp(r.Context(), h.Library, a, u.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type signCoverResp struct {
	URL       string `json:"url"`
	ExpiresAt int64  `json:"expires_at"`
}

// SignCover issues a short-lived signed URL that serves an album cover
// without session auth. The renderer calls this before pushing Discord
// Rich Presence so Discord's media proxy (cookie-less) can fetch artwork.
func (h *Tracks) SignCover(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	if len(h.CoverSignKey) == 0 {
		http.Error(w, "signing not configured", http.StatusServiceUnavailable)
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("album_id"))
	if raw == "" {
		http.Error(w, "album_id required", http.StatusBadRequest)
		return
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		http.Error(w, "bad album_id", http.StatusBadRequest)
		return
	}
	// Refuse to mint URLs for albums with no cover, so clients don't ship
	// a URL that will resolve to 404 on Discord (which then caches the
	// failure).
	if _, err := h.Library.AlbumCoverPathForViewer(r.Context(), id, u.ID); err != nil {
		http.Error(w, "no cover", http.StatusNotFound)
		return
	}
	// Bind the viewer: their personal-upload cover may be the only one.
	uid := u.ID
	coverPath, exp := signedAlbumCoverPath(h.CoverSignKey, id, &uid, time.Now())
	resp := signCoverResp{
		URL:       coverPath,
		ExpiresAt: exp,
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// The URL is bound to the signed-in viewer; a cached copy could hand it
	// to the next account using the same browser.
	w.Header().Set("Cache-Control", "private, no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// albumUserCoverKind signs a public album cover URL bound to one user, so
// that user's personal-upload cover (never shown to anyone else) can be
// served without a session.
const albumUserCoverKind = "album-user"

func albumUserCoverID(albumID, userID uuid.UUID) string {
	return albumID.String() + ":" + userID.String()
}

// signedAlbumCoverPath returns a signed /api/public/covers/album/ path and its
// expiry. With userID set the URL also resolves that user's personal cover.
func signedAlbumCoverPath(key []byte, albumID uuid.UUID, userID *uuid.UUID, now time.Time) (string, int64) {
	path := "/api/public/covers/album/" + albumID.String()
	if userID == nil {
		exp, sig := auth.SignCoverURL(key, "album", albumID.String(), now)
		return path + "?exp=" + auth.FormatExp(exp) + "&sig=" + sig, exp
	}
	exp, sig := auth.SignCoverURL(key, albumUserCoverKind, albumUserCoverID(albumID, *userID), now)
	return path + "?exp=" + auth.FormatExp(exp) + "&sig=" + sig + "&u=" + userID.String(), exp
}

// PublicAlbumCover serves an album cover when called with a valid HMAC
// signature. No session auth — the signature *is* the auth token. Served
// with a long public Cache-Control so Discord's CDN can cache the image.
func (h *Tracks) PublicAlbumCover(w http.ResponseWriter, r *http.Request) {
	if len(h.CoverSignKey) == 0 {
		http.Error(w, "signing not configured", http.StatusServiceUnavailable)
		return
	}
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	q := r.URL.Query()
	expRaw := q.Get("exp")
	sig := q.Get("sig")
	exp, err := strconv.ParseInt(expRaw, 10, 64)
	if err != nil {
		http.Error(w, "bad exp", http.StatusBadRequest)
		return
	}
	var key string
	if rawUser := q.Get("u"); rawUser != "" {
		// perr, not err: the lookup below must set the err checked after the
		// if/else, not a new one scoped to this block.
		userID, perr := uuid.Parse(rawUser)
		if perr != nil {
			http.Error(w, "bad u", http.StatusBadRequest)
			return
		}
		if err := auth.VerifyCoverURL(h.CoverSignKey, albumUserCoverKind, albumUserCoverID(id, userID), sig, exp, time.Now()); err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		key, err = h.Library.AlbumCoverPathForUser(r.Context(), id, userID)
	} else {
		if err := auth.VerifyCoverURL(h.CoverSignKey, "album", id.String(), sig, exp, time.Now()); err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		key, err = h.Library.AlbumCoverPath(r.Context(), id)
	}
	if err != nil && !errors.Is(err, library.ErrNotFound) {
		// A DB failure is not "no stored cover": falling through to the remote
		// fetch produced a 404 that Discord's media proxy then cached.
		h.log().Error("public album cover: cover path lookup failed", "album", id, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if key != "" {
		h.servePublicStorageObject(w, r, key, exp)
		return
	}
	// Materialized streamed albums (TIDAL) have no stored cover — fall back
	// to the remote CDN artwork referenced by their tracks' metadata.
	cover, err := h.Library.RemoteAlbumCover(r.Context(), id)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	u, err := allowedRemoteCoverURL(remoteCoverURLForSize(cover, maxServedCoverDimension))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	etag, cacheControl := coverETag(u.String()), immutableCacheControl(exp)
	if holdsCover(r, etag) {
		setCoverCaching(w, etag, cacheControl)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, ct, err := coverCache.fetchCached(u)
	if err != nil {
		h.log().Warn("public album cover: remote fetch failed", "album", id, "host", u.Hostname(), "err", err)
		http.Error(w, "cover fetch failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", ct)
	setCoverCaching(w, etag, cacheControl)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

// coverETag names a cover by its source, a storage key or a remote URL. Storage
// keys are a hash of the image and TIDAL gives new art a new URL, so a replaced
// cover gets a new tag without the image being read. The tag is weak: the same
// cover can be other bytes, as when a thumbnail an older version made is made
// again, and a client must not join parts of the two.
func coverETag(source string) string {
	sum := sha256.Sum256([]byte(source))
	return `W/"` + hex.EncodeToString(sum[:16]) + `"`
}

// holdsCover reports whether the client already has the image etag names. The
// quotes are part of a tag, so searching for it also finds it in a list. A
// request with If-Match is left to http.ServeContent, which checks that first.
func holdsCover(r *http.Request, etag string) bool {
	return r.Header.Get("If-Match") == "" &&
		slices.ContainsFunc(r.Header.Values("If-None-Match"), func(held string) bool {
			return strings.Contains(held, strings.TrimPrefix(etag, "W/"))
		})
}

// holdsStoredCover is holdsCover for the object at key, which must still be
// there: a client may not go on using a cover the server no longer has.
func (h *Tracks) holdsStoredCover(r *http.Request, key, etag string) bool {
	if !holdsCover(r, etag) {
		return false
	}
	_, err := h.Storage.Stat(r.Context(), key)
	return err == nil
}

// setCoverCaching sets what a full response and a 304 both say about caching.
func setCoverCaching(w http.ResponseWriter, etag, cacheControl string) {
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControl)
}

// servePublicStorageObject is the cookie-less variant of serveStorageObject.
// It emits a *public* Cache-Control so Discord's media proxy keeps the image
// cached for the lifetime of the signature.
func (h *Tracks) servePublicStorageObject(w http.ResponseWriter, r *http.Request, key string, exp int64) {
	etag, cacheControl := coverETag(key), immutableCacheControl(exp)
	if h.holdsStoredCover(r, key, etag) {
		setCoverCaching(w, etag, cacheControl)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body, info, err := h.Storage.Get(r.Context(), key)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer body.Close()
	ct := info.ContentType
	if ct == "" {
		ct = contentTypeForExt(filepath.Ext(key))
	}
	w.Header().Set("Content-Type", ct)
	setCoverCaching(w, etag, cacheControl)
	http.ServeContent(w, r, filepath.Base(key), time.Time{}, body)
}

func (h *Tracks) serveStorageObject(w http.ResponseWriter, r *http.Request, key string, maxSize int) {
	etag := coverETag(strconv.Itoa(maxSize) + ":" + key)
	if h.holdsStoredCover(r, key, etag) {
		setCoverCaching(w, etag, privateCoverCache)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body, info, err := h.Storage.Get(r.Context(), key)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer body.Close()
	ct := info.ContentType
	if ct == "" {
		ct = contentTypeForExt(filepath.Ext(key))
	}
	if maxSize > 0 {
		served, err := h.serveResizedImage(w, r, body, key, maxSize, etag)
		if served {
			return
		}
		if err != nil {
			// The original stands in for a thumbnail that couldn't be made
			// (a busy server can time out waiting to decode). Without a tag
			// the client asks for the thumbnail again after a day.
			etag = ""
		}
		if _, err := body.Seek(0, io.SeekStart); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", ct)
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Cache-Control", privateCoverCache)
	// No modtime from the Storage interface; the ETag is the only validator.
	http.ServeContent(w, r, filepath.Base(key), time.Time{}, body)
}

func remoteCoverURLForSize(cover library.RemoteCover, maxSize int) string {
	if cover.CoverURL != "" {
		return cover.CoverURL
	}
	if strings.EqualFold(cover.Source, trackref.SourceTIDAL) && cover.CoverID != "" {
		return tidal.CoverURL(cover.CoverID, tidalCoverSize(maxSize))
	}
	return ""
}

func tidalCoverSize(maxSize int) int {
	switch {
	case maxSize <= 80:
		return 80
	case maxSize <= 640:
		return 640
	default:
		return 1280
	}
}

// RemoteCoverProxy serves an allowed remote cover (TIDAL CDN artwork) from
// the backend. Track payloads point clients here instead of at the CDN so the
// image arrives same-origin: the CDN sends no CORS headers, which would taint
// any canvas the cover is drawn on (ambient accent extraction). The host
// allowlist in allowedRemoteCoverURL keeps this from being an open proxy.
func (h *Tracks) RemoteCoverProxy(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireUser(w, r); !ok {
		return
	}
	h.serveRemoteCover(w, r, r.URL.Query().Get("url"))
}

// Sizes (the `size` a client passes) for warming a response's remote covers,
// so the warm fetches the variant the client will request. A listing drawn
// at more than one size (rows and cards, the command palette and search
// cards) warms the row variant: a warm nobody uses then costs a few KB, and a
// larger size is fetched on demand like any cold cover.
const (
	remoteCoverWarmRow  = 64 // rows, the sidebar, the command palette
	remoteCoverWarmFull = 0  // detail and hero art, requested without a size
)

// proxyRemoteCoverURL also warms the variant the client will ask for.
func proxyRemoteCoverURL(raw string, warmSize int) string {
	proxied := remoteCoverProxyPath(raw)
	if proxied != raw {
		coverCache.warm(raw, warmSize)
	}
	return proxied
}

// remoteCoverProxyPath rewrites allowed covers without fetching anything.
// Empty, relative, and disallowed-host URLs pass through unchanged.
func remoteCoverProxyPath(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "http") {
		return raw
	}
	if _, err := allowedRemoteCoverURL(raw); err != nil {
		return raw
	}
	return "/api/covers/remote?url=" + url.QueryEscape(raw)
}

// tidalArtistPictureSize is tidalCoverSize for artist pictures, which TIDAL
// serves at 160, 320, 480 and 750 px only: the album sizes 80 and 640 answer
// 403 for them.
func tidalArtistPictureSize(maxSize int) int {
	for _, size := range [...]int{160, 320, 480} {
		if maxSize <= size {
			return size
		}
	}
	return tidal.ArtistPictureSize
}

// remoteCoverVariant returns the CDN URL serving a `size=maxSize` request:
// TIDAL's CDN encodes square dimensions in the final path segment, so a
// thumbnail is fetched rather than buffering the original art. maxSize 0
// (no size requested), or a URL without that shape, keeps the original.
// Artist pictures are the only art linked at 750 px, and pick from their
// own sizes.
func remoteCoverVariant(u *url.URL, maxSize int) *url.URL {
	if maxSize <= 0 {
		return u
	}
	name := path.Base(u.Path)
	dimensions := strings.Split(strings.TrimSuffix(name, ".jpg"), "x")
	if len(dimensions) != 2 || !strings.HasSuffix(name, ".jpg") {
		return u
	}
	width, widthErr := strconv.Atoi(dimensions[0])
	height, heightErr := strconv.Atoi(dimensions[1])
	if widthErr != nil || heightErr != nil || width <= 0 || width != height {
		return u
	}
	sizeFor := tidalCoverSize
	if width == tidal.ArtistPictureSize {
		sizeFor = tidalArtistPictureSize
	}
	size := strconv.Itoa(sizeFor(roundCoverSize(maxSize)))
	variant := *u
	variant.Path = strings.TrimSuffix(u.Path, name) + size + "x" + size + ".jpg"
	return &variant
}

func (h *Tracks) serveRemoteCover(w http.ResponseWriter, r *http.Request, rawURL string) {
	u, err := allowedRemoteCoverURL(rawURL)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.URL.Query().Has("size") {
		u = remoteCoverVariant(u, parseCoverMaxSize(r))
	}
	etag := coverETag(u.String())
	if holdsCover(r, etag) {
		setRemoteCoverHeaders(w, etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, ct, err := coverCache.fetchCached(u)
	if err != nil {
		var statusErr *remoteCoverStatusError
		if errors.As(err, &statusErr) {
			h.log().Warn("remote cover fetch non-2xx", "host", u.Hostname(), "status", statusErr.status)
			http.Redirect(w, r, u.String(), http.StatusFound)
			return
		}
		h.log().Warn("remote cover fetch failed", "host", u.Hostname(), "err", err)
		http.Error(w, "cover fetch failed", http.StatusBadGateway)
		return
	}
	setRemoteCoverHeaders(w, etag)
	w.Header().Set("Content-Type", ct)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

func setRemoteCoverHeaders(w http.ResponseWriter, etag string) {
	setCoverCaching(w, etag, privateCoverCache)
	// Public artwork; explicit CORS keeps canvas pixel reads clean even when
	// a client loads the app from a different origin than the API.
	w.Header().Set("Access-Control-Allow-Origin", "*")
}

// remoteCoverStatusError reports a non-2xx upstream response so the serving
// path can fall back to redirecting the client at the CDN directly.
type remoteCoverStatusError struct{ status int }

func (e *remoteCoverStatusError) Error() string {
	return "remote cover fetch returned status " + strconv.Itoa(e.status)
}

func fetchRemoteCover(ctx context.Context, u *url.URL) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", httpx.BrowserUserAgent)
	req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Referer", "https://tidal.com/")
	req.Header.Set("Sec-Fetch-Dest", "image")
	req.Header.Set("Sec-Fetch-Mode", "no-cors")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := remoteCoverHTTPClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", &remoteCoverStatusError{status: resp.StatusCode}
	}
	if resp.ContentLength > maxRemoteCoverBytes {
		return nil, "", errors.New("remote cover exceeds size limit")
	}
	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if ct == "" {
		ct = contentTypeForExt(filepath.Ext(u.Path))
	}
	if !strings.HasPrefix(strings.ToLower(ct), "image/") {
		return nil, "", errors.New("remote cover fetch returned non-image content type " + ct)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteCoverBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxRemoteCoverBytes {
		return nil, "", errors.New("remote cover exceeds size limit")
	}
	return data, ct, nil
}

func allowedRemoteCoverURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" {
		return nil, errors.New("remote cover URL must be HTTPS")
	}
	if strings.ToLower(u.Hostname()) != "resources.tidal.com" {
		return nil, errors.New("remote cover host is not allowed")
	}
	return u, nil
}

// coverThumbSizes is the fixed ladder every ?size=N request is rounded up to.
//
// The thumbnail cache key is built from the requested dimension, so accepting
// arbitrary 1..1024 values meant an unbounded set of stored objects with no
// eviction: mobile alone emits dozens of distinct sizes per install
// (size * PixelRatio), and an authenticated client could loop 1..1024 to write
// 1024 objects per album.
var coverThumbSizes = [...]int{64, 128, 256, 384, 512, 768, maxServedCoverDimension}

func parseCoverMaxSize(r *http.Request) int {
	raw := strings.TrimSpace(r.URL.Query().Get("size"))
	if raw == "" {
		return maxServedCoverDimension
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return maxServedCoverDimension
	}
	return roundCoverSize(n)
}

// roundCoverSize rounds a positive requested size up to the thumbnail ladder.
func roundCoverSize(n int) int {
	for _, size := range coverThumbSizes {
		if n <= size {
			return size
		}
	}
	return maxServedCoverDimension
}

func (h *Tracks) serveResizedImage(
	w http.ResponseWriter,
	r *http.Request,
	body io.ReadSeeker,
	key string,
	maxSize int,
	etag string,
) (served bool, err error) {
	thumbKey, thumbType := thumbnailCacheKey(key, maxSize)
	if cached, _, err := h.Storage.Get(r.Context(), thumbKey); err == nil {
		defer cached.Close()
		w.Header().Set("Content-Type", thumbType)
		setCoverCaching(w, etag, privateCoverCache)
		http.ServeContent(w, r, path.Base(thumbKey), time.Time{}, cached)
		return true, nil
	}
	// Most stored covers already fit the requested size. Read their header
	// before allocating and decoding a raster that would just be discarded.
	cfg, _, err := imagesafe.DecodeConfig(body)
	if err != nil {
		return false, err
	}
	dstW, dstH, needsResize := thumbnailDimensions(cfg.Width, cfg.Height, maxSize)
	if !needsResize {
		// Hand back to the caller, which rewinds and serves the original.
		// Re-encoding a cover already at or below maxSize costs a second lossy
		// JPEG generation on top of the one ingest already applied — and for
		// the raw-passthrough covers (PNG/WebP kept verbatim) it flattens alpha
		// to black, because image.NewRGBA starts zeroed and jpeg.Encode drops
		// the alpha channel. maxSize defaults to 1024, so this was the default
		// path for every cover.
		return false, nil
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	dst, err := scaleImage(r.Context(), body, dstW, dstH)
	if err != nil {
		return false, err
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 82}); err != nil {
		return false, err
	}
	// Caching the thumbnail is best-effort: when the Put fails it is served
	// all the same, and made again next time.
	_, _ = h.Storage.Put(r.Context(), thumbKey, bytes.NewReader(buf.Bytes()), int64(buf.Len()), thumbType)
	w.Header().Set("Content-Type", thumbType)
	setCoverCaching(w, etag, privateCoverCache)
	http.ServeContent(w, r, path.Base(thumbKey), time.Time{}, bytes.NewReader(buf.Bytes()))
	return true, nil
}

// scaleImage decodes r and scales it to w x h. The source raster's share of
// the decode budget is returned as soon as it is scaled, before the caller
// encodes and writes the thumbnail to a client of any speed.
func scaleImage(ctx context.Context, r io.Reader, w, h int) (*image.RGBA, error) {
	src, release, err := imagesafe.Decode(ctx, r)
	if err != nil {
		return nil, err
	}
	defer release()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	return dst, nil
}

func thumbnailDimensions(width int, height int, maxSize int) (int, int, bool) {
	if width <= 0 || height <= 0 || maxSize <= 0 {
		return width, height, false
	}
	if width <= maxSize && height <= maxSize {
		return width, height, false
	}
	if width >= height {
		return maxSize, max(1, int(float64(height)*float64(maxSize)/float64(width))), true
	}
	return max(1, int(float64(width)*float64(maxSize)/float64(height))), maxSize, true
}

func thumbnailCacheKey(key string, maxSize int) (string, string) {
	outType := "image/jpeg"
	ext := ".jpg"
	base := strings.TrimPrefix(key, "/")
	base = strings.TrimSuffix(base, path.Ext(base))
	return path.Join("cover-thumbs", strconv.Itoa(maxSize), base+ext), outType
}
