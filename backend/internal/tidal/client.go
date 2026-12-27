package tidal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/githubesson/lumen/internal/httpx"
	"github.com/githubesson/lumen/internal/safego"
	"golang.org/x/sync/singleflight"
)

var (
	ErrNotConfigured = errors.New("tidal proxy is not configured")
	// ErrIncompleteAlbum reports that FullAlbum had to stop paging early (a
	// proxy repeating pages, or the page cap) with tracks still missing. A
	// partial listing must not be stored as the release, or the merge would
	// mark the missing tracks removed.
	ErrIncompleteAlbum = errors.New("tidal album listing is incomplete")
	ErrDASHManifest    = errors.New("tidal returned a DASH manifest, which this proxy does not yet transcode")
	ErrPreviewManifest = errors.New("tidal returned a preview manifest instead of full playback")
	// ErrRefused reports that TIDAL answered 403 Forbidden: the content is
	// restricted for the server's region or accounts, or TIDAL is turning
	// the accounts themselves away. Retrying right away won't help.
	// errors.As a *RefusedError for TIDAL's reason.
	ErrRefused = errors.New("tidal refused the request")
)

// RefusedError is a TIDAL 403. Reason is TIDAL's own explanation, as
// hifi-api passes it on, cleaned up for display; it's empty when TIDAL gave
// none.
type RefusedError struct {
	Reason string
	// cause is the full upstream error, for the log only.
	cause error
}

func (e *RefusedError) Error() string        { return e.cause.Error() }
func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

// maxRefusalReason caps TIDAL's reason; hifi-api already caps it, but the
// text is shown to users and comes from upstream.
const maxRefusalReason = 200

// refusalReason extracts TIDAL's reason from a hifi-api error body
// ({"detail": "..."}).
func refusalReason(body []byte) string {
	var out struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &out) != nil {
		return ""
	}
	return cleanRefusalReason(out.Detail)
}

// cleanRefusalReason makes a refusal detail from hifi-api a single printable
// line. Upstream's own fixed detail says nothing, so it counts as no reason.
func cleanRefusalReason(detail string) string {
	if detail == "Upstream API error" {
		return ""
	}
	reason := strings.Join(strings.FieldsFunc(detail, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	}), " ")
	if runes := []rune(reason); len(runes) > maxRefusalReason {
		reason = strings.TrimSpace(string(runes[:maxRefusalReason])) + "…"
	}
	return reason
}

type Config struct {
	CountryCode string
	Quality     string
	HifiAPIURL  string
	Background  context.Context
	// MediaClient fetches playlists and audio. Without one it's the shared
	// client that only reaches public addresses.
	MediaClient *http.Client
}

type Status struct {
	Connected   bool
	ProxyURL    string
	CountryCode string
	Quality     string
	Version     string
	Repo        string
	Error       string
}

type Client struct {
	cfg      Config
	hifiBase url.URL
	hifiErr  error
	api      *http.Client
	stream   *http.Client
	ctx      context.Context
	names    hlsNames

	mu          sync.Mutex
	streamCache map[string]cachedStream
	streamGroup singleflight.Group

	recentMu sync.Mutex
	recent   map[string]recentTrack
}

type cachedStream struct {
	URL string
	// Err is a refusal, remembered so a player's retries, preloads and
	// error probes don't each ask TIDAL again.
	Err       error
	ExpiresAt time.Time
	// Quality is the tier the stream was served at ("" if unknown).
	Quality string
}

const (
	streamCacheTTL        = 10 * time.Minute
	streamRefusalTTL      = time.Minute
	streamCacheMaxEntries = 1024
	streamResolveTimeout  = 30 * time.Second
)

func NewClient(cfg Config) *Client {
	cfg.CountryCode = defaultCountry(cfg.CountryCode)
	cfg.Quality = defaultQuality(cfg.Quality)
	base, err := ParseHifiAPIURL(cfg.HifiAPIURL)
	cfg.HifiAPIURL = strings.TrimRight(strings.TrimSpace(cfg.HifiAPIURL), "/")
	if cfg.MediaClient == nil {
		cfg.MediaClient = httpx.DefaultDownloadClient()
	}
	return &Client{
		cfg:         cfg,
		hifiBase:    base,
		hifiErr:     err,
		api:         &http.Client{Timeout: 30 * time.Second},
		stream:      cfg.MediaClient,
		ctx:         backgroundContext(cfg.Background),
		streamCache: map[string]cachedStream{},
		recent:      map[string]recentTrack{},
	}
}

func (c *Client) configError() error {
	if c != nil && c.hifiErr != nil {
		return c.hifiErr
	}
	if c == nil || c.hifiBase.Host == "" {
		return ErrNotConfigured
	}
	return nil
}

// Configured reports whether the proxy URL is valid without probing the service.
func (c *Client) Configured() bool {
	return c.configError() == nil
}

func (c *Client) Status(ctx context.Context) Status {
	status := Status{
		Connected:   false,
		ProxyURL:    c.cfg.HifiAPIURL,
		CountryCode: c.cfg.CountryCode,
		Quality:     c.cfg.Quality,
	}
	if err := c.configError(); err != nil {
		status.Error = err.Error()
		return status
	}
	var out struct {
		Version string `json:"version"`
		Repo    string `json:"Repo"`
	}
	if err := c.doHifiJSON(ctx, c.hifiURL("/").String(), &out); err != nil {
		status.Error = err.Error()
		return status
	}
	status.Connected = true
	status.Version = out.Version
	status.Repo = out.Repo
	return status
}

type Track struct {
	MaxQuality  string `json:"-"` // catalog tier capped by server configuration, when known
	ID          string
	Title       string
	Version     string `json:"-"` // edition suffix returned separately by TIDAL
	DurationMS  int
	TrackNo     int
	DiscNo      int
	Year        int
	ISRC        string
	Artists     []string
	AlbumID     string
	AlbumTitle  string
	AlbumArtist string
	CoverID     string
	CoverURL    string
	// Removed marks a cached release entry TIDAL no longer lists; it can't
	// be streamed, but its metadata is kept.
	Removed bool
}

// DisplayTitle distinguishes editions returned under the same base title.
func (t Track) DisplayTitle() string {
	title, version := strings.ToLower(t.Title), strings.ToLower(t.Version)
	if version == "" {
		return t.Title
	}
	hasVersion := func(label string) bool {
		label = strings.TrimSpace(label)
		if label == version {
			return true
		}
		year, suffix, _ := strings.Cut(label, " ")
		if len(year) == 4 && releaseYear(year) != 0 {
			label = suffix
		}
		return label == version || strings.HasPrefix(label, version+" ")
	}
	if i := strings.LastIndex(title, " - "); i >= 0 && hasVersion(title[i+3:]) {
		return t.Title
	}
	// Check bracketed labels, including a possible remaster year.
	// An artist credit such as "(feat. Clive)" must not hide "Live".
	for rest := title; ; {
		start := strings.IndexAny(rest, "([")
		if start < 0 {
			break
		}
		rest = rest[start+1:]
		end := strings.IndexAny(rest, ")]")
		if end < 0 {
			break
		}
		if hasVersion(rest[:end]) {
			return t.Title
		}
		rest = rest[end+1:]
	}
	return t.Title + " (" + t.Version + ")"
}

type Album struct {
	ID    string
	Title string
	// TIDAL lists each version of a release as its own album under the same
	// title: explicit and clean, stereo and Dolby Atmos. Version names the
	// rest ("Deluxe", "Sped Up"). DolbyAtmos marks an Atmos-only release.
	Version     string
	Explicit    bool
	DolbyAtmos  bool
	ArtistID    string   // primary artist's TIDAL id, when the payload has it
	Artist      string   // primary artist
	Artists     []string // every main artist, primary first
	ReleaseYear int
	// ReleaseDate is the full release date ("2020-03-27") when TIDAL gives
	// one; Copyright is its copyright line.
	ReleaseDate string
	Copyright   string
	TrackCount  int // zero when a page doesn't report a total
	DurationMS  int
	CoverID     string
	CoverURL    string
	Tracks      []Track

	// pageItems is how many raw items this page held, including ones
	// filtered out of Tracks (videos, incomplete entries): the offset step
	// for the next page. incompleteItems counts tracks dropped for missing
	// an id or title, which makes the listing incomplete.
	pageItems       int
	incompleteItems int
	// listed is Tracks without what album filled in, as a lookup of each
	// track would describe it.
	listed []Track
}

// HasAllTracks reports whether a listing can replace the cached release.
// Without a total even a short page may be a proxy's own page limit.
func (a Album) HasAllTracks() bool {
	return a.TrackCount > 0 && len(a.Tracks) >= a.TrackCount && a.incompleteItems == 0
}

func (t Track) Metadata() map[string]any {
	return map[string]any{
		"album_id":     t.AlbumID,
		"album_artist": t.AlbumArtist,
		"cover_id":     t.CoverID,
		"cover_url":    t.CoverURL,
	}
}

func (c *Client) SearchTracks(ctx context.Context, query string, limit, offset int) ([]Track, error) {
	tracks, _, err := c.SearchTracksPage(ctx, query, limit, offset)
	return tracks, err
}

// SearchTracksPage also reports how many hits the provider returned, including
// incomplete ones, so the next page starts after all of them.
func (c *Client) SearchTracksPage(ctx context.Context, query string, limit, offset int) ([]Track, int, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, 0, nil
	}
	if err := c.configError(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 || limit > 50 {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}
	u := c.hifiURL("/search/")
	q := u.Query()
	q.Set("s", query)
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))
	u.RawQuery = q.Encode()
	var out struct {
		Version string `json:"version"`
		Data    struct {
			Items []apiTrack `json:"items"`
		} `json:"data"`
	}
	slog.Debug("tidal hifi search request", "query", query, "limit", limit, "offset", offset, "url", logSafeURL(u.String()))
	if err := c.doHifiJSON(ctx, u.String(), &out); err != nil {
		return nil, 0, err
	}
	tracks := make([]Track, 0, len(out.Data.Items))
	for _, item := range out.Data.Items {
		track := item.track()
		if track.ID != "" && track.Title != "" {
			tracks = append(tracks, track)
		}
	}
	c.remember(tracks)
	slog.Debug("tidal hifi search response", "query", query, "count", len(tracks), "version", out.Version)
	return tracks, len(out.Data.Items), nil
}

func (c *Client) Album(ctx context.Context, id string, limit, offset int) (Album, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Album{}, errors.New("tidal album id is required")
	}
	if err := c.configError(); err != nil {
		return Album{}, err
	}
	if limit <= 0 || limit > 500 {
		limit = albumPageSize
	}
	if offset < 0 {
		offset = 0
	}
	u := c.hifiURL("/album/")
	q := u.Query()
	q.Set("id", id)
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))
	u.RawQuery = q.Encode()
	var out struct {
		Version string   `json:"version"`
		Data    apiAlbum `json:"data"`
	}
	slog.Debug("tidal hifi album request", "album", id, "limit", limit, "offset", offset, "url", logSafeURL(u.String()))
	if err := c.doHifiJSON(ctx, u.String(), &out); err != nil {
		return Album{}, err
	}
	album := out.Data.album()
	if album.ID == "" {
		return Album{}, errors.New("hifi-api album response did not include an album")
	}
	c.remember(album.listed)
	slog.Debug("tidal hifi album response", "album", id, "title", album.Title, "tracks", len(album.Tracks), "version", out.Version)
	return album, nil
}

// maxFullAlbumTracks and maxFullAlbumPages bound FullAlbum's paging; no
// real release comes close.
const (
	albumPageSize      = 100
	maxFullAlbumTracks = 1000
	maxFullAlbumPages  = 20
)

// FullAlbum is Album with every page of the track list. Pages advance by the
// raw item count, not the tracks kept from them, so filtered items (videos)
// can't make pages overlap; a track listed twice is kept once.
func (c *Client) FullAlbum(ctx context.Context, id string) (Album, error) {
	album, err := c.Album(ctx, id, albumPageSize, 0)
	if err != nil {
		return Album{}, err
	}
	return c.CompleteAlbum(ctx, id, album)
}

// CompleteAlbum continues FullAlbum from a first page fetched with Album's
// default limit. The caller can still use the original page on a later error.
func (c *Client) CompleteAlbum(ctx context.Context, id string, album Album) (Album, error) {
	// Missing track IDs or titles can be transient. Retry that first page
	// once before requesting any more pages.
	if album.incompleteItems > 0 {
		retry, err := c.Album(ctx, id, albumPageSize, 0)
		if err != nil {
			return Album{}, err
		}
		if retry.incompleteItems > 0 {
			return Album{}, ErrIncompleteAlbum
		}
		album = retry
	}
	return c.readAlbumPages(ctx, id, album)
}

func (c *Client) readAlbumPages(ctx context.Context, id string, album Album) (Album, error) {
	seen := map[string]bool{}
	tracks := make([]Track, 0, len(album.Tracks))
	keep := func(ts []Track) (added int) {
		for _, t := range ts {
			if !seen[t.ID] {
				seen[t.ID] = true
				tracks = append(tracks, t)
				added++
			}
		}
		return added
	}
	keep(album.Tracks)
	incomplete := album.incompleteItems
	offset, got := album.pageItems, album.pageItems
	// A proxy may cap the page size. Without a total only an empty page
	// tells us we've reached the end.
	unknownTotal := album.TrackCount <= 0
	cutShort := false
	for pages := 1; got > 0 && (unknownTotal || got >= albumPageSize || len(tracks) < album.TrackCount) &&
		len(tracks) < maxFullAlbumTracks; pages++ {
		if pages >= maxFullAlbumPages {
			cutShort = true
			break
		}
		next, err := c.Album(ctx, id, albumPageSize, offset)
		if err != nil {
			return Album{}, err
		}
		got = next.pageItems
		offset += got
		incomplete += next.incompleteItems
		// A page of tracks we've all seen means the proxy is repeating
		// itself (e.g. ignoring offset); there's nothing more to get.
		if keep(next.Tracks) == 0 && len(next.Tracks) > 0 {
			cutShort = true
			break
		}
	}
	// Running out of items is TIDAL's actual listing, even if shorter than
	// its count; stopping early (repeats, a cap) with tracks missing is not.
	if len(tracks) >= maxFullAlbumTracks {
		cutShort = true
	}
	if cutShort && (unknownTotal || len(tracks) < album.TrackCount) {
		return Album{}, ErrIncompleteAlbum
	}
	// A track TIDAL listed without its title (a transient glitch) would read
	// as removed if this listing were stored.
	if incomplete > 0 {
		return Album{}, ErrIncompleteAlbum
	}
	album.Tracks = tracks
	if unknownTotal {
		album.TrackCount = len(tracks)
	}
	return album, nil
}

func (c *Client) Track(ctx context.Context, id string) (Track, error) {
	id = strings.TrimSpace(id)
	if !validID(id) {
		return Track{}, ErrInvalidID
	}
	if err := c.configError(); err != nil {
		return Track{}, err
	}
	u := c.hifiURL("/info/")
	q := u.Query()
	q.Set("id", id)
	u.RawQuery = q.Encode()
	var out struct {
		Version string          `json:"version"`
		Data    apiTrackDetails `json:"data"`
	}
	slog.Debug("tidal hifi track request", "track", id, "url", logSafeURL(u.String()))
	if err := c.doHifiJSON(ctx, u.String(), &out); err != nil {
		return Track{}, err
	}
	track := out.Data.track()
	available := availableQuality(out.Data.MediaMetadata.Tags, out.Data.AudioQuality)
	if available == "" {
		// With no catalog hint only the server ceiling is known.
		available = "HI_RES_LOSSLESS"
	}
	track.MaxQuality = streamQuality(c.cfg.Quality, available)
	if track.ID == "" {
		return Track{}, errors.New("hifi-api track response did not include a track")
	}
	slog.Debug("tidal hifi track response", "track", id, "title", track.Title, "version", out.Version)
	return track, nil
}

func (c *Client) HLSResponse(ctx context.Context, id string, incoming *http.Request, proxyURL func(string) string) (*http.Response, error) {
	return c.trackPlaylist(ctx, id, func(streamURL string) (*http.Response, error) {
		return c.HLSProxyResponse(ctx, streamURL, incoming, proxyURL)
	})
}

// trackPlaylist opens a track's stream URL with open.
func (c *Client) trackPlaylist(ctx context.Context, id string, open func(streamURL string) (*http.Response, error)) (*http.Response, error) {
	slog.Debug("tidal hifi stream resolve start", "track", id)
	resp, err := c.withStreamURL(ctx, id, func(streamURL string) (*http.Response, error) {
		slog.Debug("tidal hifi stream resolved", "track", id, "url", logSafeURL(streamURL))
		resp, err := open(streamURL)
		if err == nil && resp.StatusCode == http.StatusForbidden {
			resp.Body.Close()
			return nil, mediaRefusal(streamURL, resp.Status)
		}
		return resp, err
	})
	if err != nil {
		slog.Warn("tidal hifi stream resolve failed", "track", id, "err", err)
		return nil, err
	}
	return resp, nil
}

func (c *Client) HLSProxyResponse(ctx context.Context, rawURL string, incoming *http.Request, proxyURL func(string) string) (*http.Response, error) {
	return c.hlsResponse(ctx, rawURL, incoming, func(playlist, baseURL string) string {
		return rewriteHLSPlaylist(playlist, baseURL, proxyURL)
	})
}

// hlsResponse fetches rawURL, a playlist or something a playlist points at,
// and rewrites the first.
func (c *Client) hlsResponse(ctx context.Context, rawURL string, incoming *http.Request, rewrite func(playlist, baseURL string) string) (*http.Response, error) {
	start := time.Now()
	if err := validateTIDALMediaURL(rawURL); err != nil {
		slog.Warn("tidal hls proxy url rejected", "url", logSafeURL(rawURL), "err", err)
		return nil, err
	}
	resp, err := c.openStream(ctx, rawURL, incoming)
	if err != nil {
		slog.Warn("tidal hls proxy fetch failed",
			"url", logSafeURL(rawURL),
			"duration_ms", time.Since(start).Milliseconds(),
			"err", err)
		return nil, err
	}
	contentType := resp.Header.Get("Content-Type")
	base := hlsPlaylistURL(resp, rawURL)
	slog.Debug("tidal hls proxy fetch",
		"url", logSafeURL(rawURL),
		"status", resp.StatusCode,
		"content_type", contentType,
		"playlist", base != nil,
		"duration_ms", time.Since(start).Milliseconds())
	if base == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp, nil
	}
	body, err := readHLSPlaylist(resp)
	if err != nil {
		slog.Warn("tidal hls playlist read failed", "url", logSafeURL(rawURL), "err", err)
		return nil, err
	}
	rewritten := rewrite(body, base.String())
	slog.Debug("tidal hls playlist rewritten",
		"url", logSafeURL(rawURL),
		"bytes_in", len(body),
		"bytes_out", len(rewritten),
		"duration_ms", time.Since(start).Milliseconds())
	header := resp.Header.Clone()
	header.Del("Content-Length")
	header.Del("Content-Range")
	header.Set("Content-Type", "application/vnd.apple.mpegurl")
	header.Set("Cache-Control", "private, max-age=0")
	return &http.Response{
		StatusCode:    resp.StatusCode,
		Status:        resp.Status,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(rewritten)),
		ContentLength: int64(len(rewritten)),
	}, nil
}

func (c *Client) openStream(ctx context.Context, streamURL string, incoming *http.Request) (*http.Response, error) {
	if _, err := httpx.ValidateDownloadURL(streamURL, mediaDownloadPolicy); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", httpx.BrowserUserAgent)
	req.Header.Set("Accept", "*/*")
	if incoming != nil {
		for _, name := range []string{"Range", "If-Range"} {
			if v := incoming.Header.Get(name); v != "" {
				req.Header.Set(name, v)
			}
		}
	}
	resp, err := tidalMediaClient(c.stream).Do(req)
	if err != nil {
		return nil, err
	}
	reportMediaProgress(ctx, resp)
	return resp, nil
}

// maxTIDALMediaRedirects mirrors net/http's default, which a custom
// CheckRedirect replaces.
const maxTIDALMediaRedirects = 10

// tidalMediaClient returns a shallow copy of base whose redirects must also
// stay on a TIDAL media host. Callers validate the first URL; without this a
// *.tidal.com redirect could hand the HLS proxy — which streams upstream bodies
// back from our origin — content from any public host.
func tidalMediaClient(base *http.Client) *http.Client {
	client := *base
	next := base.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxTIDALMediaRedirects {
			return fmt.Errorf("stopped after %d redirects", maxTIDALMediaRedirects)
		}
		if next != nil {
			if err := next(req, via); err != nil {
				return err
			}
		}
		if !mediaHostAllowed(req.URL.Hostname()) {
			return fmt.Errorf("tidal media redirect host is not allowed")
		}
		return nil
	}
	return &client
}

// FileResponse resolves a TIDAL track to a single, contiguous audio file
// response suitable for download. It mirrors the playback resolution path
// (manifest-first, playback-info fallback, same 10-minute stream-URL cache)
// and streams a direct audio response unchanged. For HLS it descends into
// the playlist (picking the highest-bandwidth variant when the manifest is a
// master playlist), fetches every segment, decrypts AES-128-CBC segments per
// #EXT-X-KEY, and concatenates the decrypted bytes into one streamed body.
//
// Range requests are not supported on the assembled file; the response
// advertises Accept-Ranges: none and is delivered with chunked transfer.
// The incoming request's Range/If-Range headers are intentionally not
// forwarded to segment or playlist fetches. HEAD stops at the media
// playlist, which already tells us the assembled file's content type.
func (c *Client) FileResponse(ctx context.Context, id string, incoming *http.Request) (*http.Response, error) {
	head := incoming != nil && incoming.Method == http.MethodHead
	resp, _, err := c.fileResponse(ctx, id, trackWindow{}, head)
	return resp, err
}

// fileResponse is FileResponse for the segments that cover win.
func (c *Client) fileResponse(ctx context.Context, id string, win trackWindow, head bool) (*http.Response, windowCut, error) {
	slog.Debug("tidal hifi file resolve start", "track", id)
	var cut windowCut
	trim := func(p *parsedPlaylist) { cut = p.cut(win) }
	resp, err := c.withStreamURL(ctx, id, func(streamURL string) (*http.Response, error) {
		slog.Debug("tidal hifi file resolved", "track", id, "url", logSafeURL(streamURL))
		return c.assembleHLSFile(ctx, streamURL, head, trim, func() {
			c.replaceCachedStream(c.cacheKey(id), streamURL, nil)
		})
	})
	if err != nil {
		slog.Warn("tidal hifi file resolve failed", "track", id, "err", err)
		return nil, windowCut{}, err
	}
	return resp, cut, nil
}

const maxCoverBytes = 10 << 20

// CoverBytes downloads cover art from TIDAL's image CDN for embedding. TIDAL
// serves covers over HTTPS only, so unlike stream media, a cover URL that
// isn't HTTPS, or a redirect off it, is refused rather than fetched in the
// clear and written into a download.
func (c *Client) CoverBytes(ctx context.Context, coverURL string) ([]byte, error) {
	if u, err := url.Parse(strings.TrimSpace(coverURL)); err != nil || u.Scheme != "https" {
		return nil, errCoverNotHTTPS
	}
	if err := validateTIDALMediaURL(coverURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, coverURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", httpx.BrowserUserAgent)
	req.Header.Set("Accept", "image/*")
	client := tidalMediaClient(c.stream)
	checkHost := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errCoverNotHTTPS
		}
		return checkHost(req, via)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cover fetch status %s", resp.Status)
	}
	return readCapped(resp.Body, maxCoverBytes)
}

// errCoverTooLarge rejects a cover past maxCoverBytes rather than returning a
// truncated image, which ffmpeg could refuse and fail the whole download on.
var errCoverTooLarge = errors.New("tidal cover exceeds size limit")

var errCoverNotHTTPS = errors.New("tidal cover URL must be HTTPS")

func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errCoverTooLarge
	}
	return b, nil
}

// streamURL resolves a track's stream URL, also reporting whether the URL
// came from the cache rather than a fresh resolution.
func (c *Client) streamURL(ctx context.Context, id string) (string, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", false, errors.New("tidal track id is required")
	}
	if err := c.configError(); err != nil {
		return "", false, err
	}
	key := c.cacheKey(id)
	if cached, ok := c.cachedStreamURL(key, time.Now()); ok {
		slog.Debug("tidal hifi stream cache hit",
			"track", id,
			"quality", c.cfg.Quality,
			"url", logSafeURL(cached.URL),
			"refused", cached.Err != nil,
			"expires_in_sec", int(time.Until(cached.ExpiresAt).Seconds()))
		return cached.URL, true, cached.Err
	}
	slog.Debug("tidal hifi stream cache miss", "track", id, "quality", c.cfg.Quality)
	result := c.streamGroup.DoChan(key, func() (any, error) {
		// DoChan re-raises a panic on a goroutine nothing can recover, which
		// would take the whole process down with this one resolution.
		return safego.Call("tidal stream resolve", func() (any, error) {
			// A request may have filled the cache while this caller was joining the
			// singleflight operation.
			if cached, ok := c.cachedStreamURL(key, time.Now()); ok {
				return cached.URL, cached.Err
			}
			// Shared resolution must not be owned by the first request's lifetime:
			// later waiters can still use the result if that client disconnects.
			resolveCtx, cancel := context.WithTimeout(c.ctx, streamResolveTimeout)
			defer cancel()
			stream, err := c.resolveHifiStream(resolveCtx, id)
			if err != nil {
				slog.Warn("tidal hifi stream manifest resolve failed", "track", id, "quality", c.cfg.Quality, "err", err)
				err = fmt.Errorf("hifi-api playback failed: %w", err)
				if errors.Is(err, ErrRefused) {
					c.storeCachedStream(key, cachedStream{Err: err}, streamRefusalTTL, time.Now())
				}
				return "", err
			}
			c.storeCachedStream(key, cachedStream{URL: stream.URL, Quality: stream.Quality}, streamCacheTTL, time.Now())
			slog.Debug("tidal hifi stream cached", "track", id, "quality", c.cfg.Quality, "served", stream.Quality, "url", logSafeURL(stream.URL))
			return stream.URL, nil
		})
	})
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case res := <-result:
		if res.Err != nil {
			return "", false, res.Err
		}
		return res.Val.(string), false, nil
	}
}

// withStreamURL runs open against id's stream URL. TIDAL's media host refusing
// a cached URL most likely means it expired, so the URL is dropped and open
// runs once more against a freshly resolved one.
func (c *Client) withStreamURL(ctx context.Context, id string, open func(streamURL string) (*http.Response, error)) (*http.Response, error) {
	streamURL, cached, err := c.streamURL(ctx, id)
	if err != nil {
		return nil, err
	}
	resp, err := open(streamURL)
	if cached && errors.Is(err, ErrRefused) {
		slog.Info("tidal media host refused a cached stream url; resolving a fresh one", "track", id, "err", err)
		c.replaceCachedStream(c.cacheKey(id), streamURL, nil)
		if streamURL, _, err = c.streamURL(ctx, id); err != nil {
			return nil, err
		}
		resp, err = open(streamURL)
	}
	if errors.Is(err, ErrRefused) {
		// Remembered like a refusal from TIDAL's API.
		c.replaceCachedStream(c.cacheKey(id), streamURL, err)
	}
	return resp, err
}

// ForgetStreamURL drops id's cached stream URL, so the next playback or
// download resolves a fresh one. TIDAL's media host refusing a URL from
// inside its playlist (a variant or segment) means the signed URLs have most
// likely expired. A remembered refusal stays.
func (c *Client) ForgetStreamURL(id string) {
	key := c.cacheKey(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.streamCache[key]; ok && cached.Err == nil {
		delete(c.streamCache, key)
	}
}

// mediaRefusal reports a 403 from TIDAL's media host. Only refusals from
// TIDAL's API, via hifi-api, carry a reason.
func mediaRefusal(rawURL string, status string) error {
	return &RefusedError{cause: fmt.Errorf("tidal media host refused %s: %s", logSafeURL(rawURL), status)}
}

func backgroundContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (c *Client) cachedStreamURL(key string, now time.Time) (cachedStream, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cached, ok := c.streamCache[key]
	if !ok {
		return cachedStream{}, false
	}
	if !now.Before(cached.ExpiresAt) {
		delete(c.streamCache, key)
		return cachedStream{}, false
	}
	return cached, true
}

// streamedQuality is the tier of the stream this server is serving for a
// track right now, or "" when it hasn't resolved one lately or couldn't tell.
func (c *Client) streamedQuality(id string) string {
	cached, ok := c.cachedStreamURL(c.cacheKey(id), time.Now())
	if !ok {
		return ""
	}
	return cached.Quality
}

// replaceCachedStream drops key's stream URL, or replaces it with refusal
// when there is one, unless another URL has replaced it since.
func (c *Client) replaceCachedStream(key, streamURL string, refusal error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.streamCache[key]; ok && cached.URL != streamURL {
		return
	}
	delete(c.streamCache, key)
	if refusal != nil {
		c.storeCachedStreamLocked(key, cachedStream{Err: refusal}, streamRefusalTTL, time.Now())
	}
}

func (c *Client) storeCachedStream(key string, entry cachedStream, ttl time.Duration, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storeCachedStreamLocked(key, entry, ttl, now)
}

func (c *Client) storeCachedStreamLocked(key string, entry cachedStream, ttl time.Duration, now time.Time) {
	for cacheKey, cached := range c.streamCache {
		if !now.Before(cached.ExpiresAt) {
			delete(c.streamCache, cacheKey)
		}
	}
	for len(c.streamCache) >= streamCacheMaxEntries {
		// Stream URLs all have the same short TTL. Arbitrary eviction keeps the
		// structure bounded without adding an LRU dependency to a tiny cache.
		for cacheKey := range c.streamCache {
			delete(c.streamCache, cacheKey)
			break
		}
	}
	entry.ExpiresAt = now.Add(ttl)
	c.streamCache[key] = entry
}

func (c *Client) cacheKey(id string) string {
	return "hifi:" + strings.TrimSpace(id) + ":" + c.cfg.Quality
}

func logSafeURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "[invalid-url]"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func validateTIDALMediaURL(rawURL string) error {
	u, err := httpx.ValidateDownloadURL(rawURL, mediaDownloadPolicy)
	if err != nil {
		return err
	}
	if mediaHostAllowed(u.Hostname()) {
		return nil
	}
	return fmt.Errorf("tidal media URL host is not allowed")
}

var mediaDownloadPolicy = httpx.DownloadPolicy{}

// mediaHostAllowed reports whether a resolved host is permitted to serve
// TIDAL media. Production restricts to tidal.com / *.tidal.com; tests
// override it to permit loopback origins.
var mediaHostAllowed = defaultTIDALHostAllowed

func defaultTIDALHostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "tidal.com" || strings.HasSuffix(host, ".tidal.com")
}

type tidalID string

func (id *tidalID) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*id = tidalID(s)
		return nil
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&n); err != nil {
		return err
	}
	*id = tidalID(n.String())
	return nil
}

type apiArtist struct {
	ID      tidalID `json:"id"`
	Picture string  `json:"picture"`
	Name    string  `json:"name"`
	// Type is MAIN or FEATURED on a track's artists.
	Type string `json:"type"`
}

type apiAlbum struct {
	ID             tidalID        `json:"id"`
	Title          string         `json:"title"`
	Version        string         `json:"version"`
	Explicit       bool           `json:"explicit"`
	AudioModes     []string       `json:"audioModes"`
	Cover          string         `json:"cover"`
	ReleaseDate    string         `json:"releaseDate"`
	Copyright      string         `json:"copyright"`
	Duration       int            `json:"duration"`
	NumberOfTracks int            `json:"numberOfTracks"`
	Artist         apiArtist      `json:"artist"`
	Artists        []apiArtist    `json:"artists"`
	Items          []apiAlbumItem `json:"items"`
}

type apiTrack struct {
	ID           tidalID     `json:"id"`
	Title        string      `json:"title"`
	Version      string      `json:"version"`
	Duration     int         `json:"duration"`
	TrackNumber  int         `json:"trackNumber"`
	VolumeNumber int         `json:"volumeNumber"`
	ISRC         string      `json:"isrc"`
	Artist       apiArtist   `json:"artist"`
	Artists      []apiArtist `json:"artists"`
	Album        apiAlbum    `json:"album"`
}

type apiAlbumItem struct {
	Item apiTrack `json:"item"`
	Type string   `json:"type"`
}

// DateInYear reports whether a release date ("2020-03-27") falls in year,
// so a date and a year from different sources aren't shown side by side.
func DateInYear(date string, year int) bool {
	return len(date) >= 4 && date[:4] == fmt.Sprintf("%04d", year)
}

// releaseDate keeps the calendar date of a TIDAL date ("2020-03-27",
// sometimes with a time after it), or "" when it isn't one. Dates before
// year 1000 are catalog placeholders ("0001-01-01"), not release days. Album
// pages and track info both read release dates through it.
func releaseDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) < 10 {
		return ""
	}
	day, err := time.Parse(time.DateOnly, raw[:10])
	if err != nil || day.Year() < 1000 {
		return ""
	}
	return raw[:10]
}

// releaseYear is the year of a TIDAL release date, full ("2020-03-27") or
// year-only ("2020"), or 0 for a placeholder before year 1000 or anything
// else. Albums and tracks both read it here, so a download files a track
// under the same year its album page shows.
func releaseYear(raw string) int {
	raw = strings.TrimSpace(raw)
	if len(raw) < 4 {
		return 0
	}
	year, err := strconv.Atoi(raw[:4])
	if err != nil || year < 1000 {
		return 0
	}
	return year
}

func (a apiAlbum) album() Album {
	date, year := releaseDate(a.ReleaseDate), releaseYear(a.ReleaseDate)
	artist, artistID := strings.TrimSpace(a.Artist.Name), string(a.Artist.ID)
	if artist == "" && len(a.Artists) > 0 {
		artist, artistID = strings.TrimSpace(a.Artists[0].Name), string(a.Artists[0].ID)
	}
	coverID := strings.TrimSpace(a.Cover)
	album := Album{
		ID:          string(a.ID),
		Title:       a.Title,
		Version:     strings.TrimSpace(a.Version),
		Explicit:    a.Explicit,
		DolbyAtmos:  slices.Contains(a.AudioModes, "DOLBY_ATMOS") && !slices.Contains(a.AudioModes, "STEREO"),
		ArtistID:    artistID,
		Artist:      artist,
		Artists:     albumArtists(artist, a.Artists),
		ReleaseYear: year,
		ReleaseDate: date,
		Copyright:   strings.TrimSpace(a.Copyright),
		TrackCount:  a.NumberOfTracks,
		DurationMS:  max(0, a.Duration) * 1000,
		CoverID:     coverID,
		CoverURL:    CoverURL(coverID, 640),
		Tracks:      make([]Track, 0, len(a.Items)),
		pageItems:   len(a.Items),
	}
	for _, item := range a.Items {
		if item.Type != "" && !strings.EqualFold(item.Type, "track") {
			continue
		}
		track := item.Item.track()
		if track.ID == "" || track.Title == "" {
			album.incompleteItems++
			continue
		}
		album.listed = append(album.listed, track)
		if track.AlbumID == "" {
			track.AlbumID = album.ID
		}
		if track.AlbumTitle == "" {
			track.AlbumTitle = album.Title
		}
		if track.AlbumArtist == "" {
			track.AlbumArtist = album.Artist
		}
		if track.CoverID == "" {
			track.CoverID = album.CoverID
			track.CoverURL = album.CoverURL
		}
		album.Tracks = append(album.Tracks, track)
	}
	return album
}

func albumArtists(primary string, all []apiArtist) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[strings.ToLower(name)] {
			return
		}
		seen[strings.ToLower(name)] = true
		out = append(out, name)
	}
	add(primary)
	for _, a := range all {
		add(a.Name)
	}
	return out
}

func (t apiTrack) track() Track {
	artists := albumArtists("", t.Artists)
	if len(artists) == 0 && strings.TrimSpace(t.Artist.Name) != "" {
		artists = append(artists, strings.TrimSpace(t.Artist.Name))
	}
	year := releaseYear(t.Album.ReleaseDate)
	coverID := strings.TrimSpace(t.Album.Cover)
	return Track{
		ID:          string(t.ID),
		Title:       t.Title,
		Version:     strings.TrimSpace(t.Version),
		DurationMS:  max(0, t.Duration) * 1000,
		TrackNo:     t.TrackNumber,
		DiscNo:      t.VolumeNumber,
		Year:        year,
		ISRC:        t.ISRC,
		Artists:     artists,
		AlbumID:     string(t.Album.ID),
		AlbumTitle:  t.Album.Title,
		AlbumArtist: t.Album.Artist.Name,
		CoverID:     coverID,
		CoverURL:    CoverURL(coverID, 640),
	}
}

func CoverURL(id string, size int) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "http://") || strings.HasPrefix(id, "https://") {
		return id
	}
	formatted := strings.ReplaceAll(id, "-", "/")
	return fmt.Sprintf("https://resources.tidal.com/images/%s/%dx%d.jpg", formatted, size, size)
}

func defaultCountry(country string) string {
	country = strings.ToUpper(strings.TrimSpace(country))
	if country == "" {
		return "US"
	}
	return country
}

func defaultQuality(quality string) string {
	quality = strings.ToUpper(strings.TrimSpace(quality))
	if quality == "" {
		return "LOSSLESS"
	}
	return quality
}
