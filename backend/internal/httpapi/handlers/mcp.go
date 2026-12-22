package handlers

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
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/httpapi/middleware"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/models"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/tidal"
)

// MCP uses the same stores, upload locks and per-IP budgets as the HTTP API.
// Only explicitly registered operations are available to an MCP client.
type MCP struct {
	Search                        *Search
	Playlists                     *Playlists
	Tracks                        *Tracks
	Library                       *Library
	Lyrics                        *Lyrics
	AllowLyrics, AllowUpload      func(*http.Request) (bool, int)
	RequestTimeout, UploadTimeout time.Duration
	uploads                       mcpUploads
}

type mcpCaller struct {
	request *http.Request
	user    *models.User
	key     uuid.UUID
}

type callerKey struct{}

// Inspect the first JSON token while the SDK reads its size-limited body.
// Older clients can send arrays even for discovery. Reject them before the
// SDK builds a separate reply for every message in the array.
type mcpMessageBody struct {
	io.ReadCloser
	started bool
}

func (b *mcpMessageBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if !b.started {
		if data := bytes.TrimLeft(buf[:n], " \t\r\n"); len(data) > 0 {
			if data[0] == '[' {
				return 0, errors.New("send one JSON-RPC message per request")
			}
			b.started = true
		}
	}
	return n, err
}

// The SDK sets no-cache on successful responses. Keep personal audio,
// lyrics and library data out of HTTP caches altogether.
type mcpResponse struct {
	http.ResponseWriter
	sent bool
}

func (w *mcpResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *mcpResponse) WriteHeader(status int) {
	if !w.sent {
		w.Header().Set("Cache-Control", "no-store, no-transform")
		w.sent = true
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *mcpResponse) Write(data []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.ResponseWriter.Write(data)
}

func (h *MCP) Handler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "lumen", Version: "1.0.0"}, nil)
	read := &mcp.ToolAnnotations{ReadOnlyHint: true}
	add := &mcp.ToolAnnotations{DestructiveHint: new(false)}
	registerTool(server, "search", "Search tracks, albums or artists. Use track id values for file and playlist tools.", read, h.RequestTimeout, h.search)
	registerTool(server, "list_playlists", "List your playlists and playlists shared with you, including your role.", read, h.RequestTimeout, h.listPlaylists)
	registerTool(server, "get_playlist", "Read a playlist in order. Use the returned positions and track IDs for edits. Fetch all pages before reordering.", read, h.RequestTimeout, h.getPlaylist)
	registerTool(server, "create_playlist", "Create an empty private playlist. Use add_to_playlist to populate it.", add, h.RequestTimeout, h.createPlaylist)
	registerTool(server, "add_to_playlist", "Append up to 1000 tracks in order. Duplicate IDs add repeated entries.", add, h.RequestTimeout, h.addTracks)
	registerTool(server, "remove_from_playlist", "Remove one occurrence using the position and track ID from get_playlist. Later positions shift.", nil, h.RequestTimeout, h.removeTrack)
	registerTool(server, "reorder_playlist", "Set the full order of all visible tracks. Include every occurrence, including duplicates.", nil, h.RequestTimeout, h.reorder)
	registerTool(server, "get_file", "Get file details and a bearer-authenticated download path on this server. Set max_bytes to read local audio. Use the returned file_version for subsequent chunks.", read, h.RequestTimeout, h.getFile)
	registerTool(server, "upload_file", "Upload audio to your personal library. Send base64 in chunks up to 512 KiB decoded. Start with a fresh UUID as upload_id for safe retries. Set total_bytes from the first chunk or it is imported as the entire file. Repeat the filename, size and upload_id and use next_offset as offset. Retry a lost response with the same chunk.", add, h.UploadTimeout, h.uploadFile)
	registerTool(server, "cancel_upload", "Discard an incomplete upload by its upload_id. Does not delete imported files.", nil, h.RequestTimeout, h.cancelUpload)
	registerTool(server, "get_lyrics", "Find synced or plain lyrics by title and artist via Lumen's lyrics providers.", read, h.RequestTimeout, h.lyrics)

	getServer := func(*http.Request) *mcp.Server { return server }
	options := mcp.StreamableHTTPOptions{
		Logger:    slog.Default(),
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: maxJSONBodyBytes, PropagateRequestCancellation: true,
	}
	transport := mcp.NewStreamableHTTPHandler(getServer, &options)
	// nginx on the same host may connect over loopback while preserving
	// the public Host. Only explicit PUBLIC_HOSTS entries get that exception
	// to the SDK's loopback check. Never infer one from forwarded headers.
	publicHosts := allowedPublicHosts
	options.DisableLocalhostProtection = true
	publicTransport := mcp.NewStreamableHTTPHandler(getServer, &options)
	authorized := middleware.RequireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _ := middleware.UserFromContext(r.Context())
		key, _ := middleware.APIKeyFromContext(r.Context())
		ctx := context.WithValue(r.Context(), callerKey{}, &mcpCaller{request: r, user: user, key: key})
		handler := transport
		if slices.Contains(publicHosts, strings.ToLower(r.Host)) {
			handler = publicTransport
		}
		req := r.WithContext(ctx)
		if req.Method == http.MethodPost && req.Body != nil {
			req.Body = &mcpMessageBody{ReadCloser: req.Body}
		}
		handler.ServeHTTP(&mcpResponse{ResponseWriter: w}, req)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if _, ok := middleware.APIKeyFromContext(r.Context()); !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="Lumen"`)
			http.Error(w, "a Lumen API key is required", http.StatusUnauthorized)
			return
		}
		authorized.ServeHTTP(w, r)
	})
}

func registerTool[In any](server *mcp.Server, name, description string, hints *mcp.ToolAnnotations, timeout time.Duration, run func(context.Context, *mcpCaller, In) (any, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description, Annotations: hints},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			caller := ctx.Value(callerKey{}).(*mcpCaller)
			// Older SDK transports detach tool work from HTTP cancellation.
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			stop := context.AfterFunc(caller.request.Context(), cancel)
			defer stop()
			out, err := safego.Call("MCP "+name, func() (any, error) { return run(ctx, caller, in) })
			if errors.Is(err, safego.ErrPanicked) {
				err = errors.New("internal error")
			}
			return nil, out, err
		})
}

// Tool errors reach the model verbatim. Keep storage paths, SQL and upstream
// errors out of them.
func mcpStoreError(err error) error {
	switch {
	case errors.Is(err, library.ErrNotFound), errors.Is(err, playlists.ErrNotFound):
		return errors.New("not found or not visible to you")
	case errors.Is(err, errBadTrackRef), errors.Is(err, tidal.ErrInvalidID):
		return errors.New("invalid track ID")
	case errors.Is(err, tidal.ErrNotConfigured):
		return errors.New("TIDAL is not configured")
	case errors.Is(err, errTIDALLookup):
		return errors.New("TIDAL track unavailable")
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	default:
		slog.Error("MCP store operation failed", "err", err)
		return errors.New("internal error")
	}
}

type mcpSearch struct {
	Query  string `json:"query"`
	Type   string `json:"type,omitempty" jsonschema:"track (default), album, artist or all"`
	Source string `json:"source,omitempty" jsonschema:"local (default), tidal or all"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Results per source and type, 1 to 50. Default 10."`
	Offset int    `json:"offset,omitempty" jsonschema:"Zero-based offset per source and type."`
}

func (h *MCP) search(ctx context.Context, c *mcpCaller, in mcpSearch) (any, error) {
	query := strings.TrimSpace(in.Query)
	if !dbtext.Valid(query) {
		return nil, errors.New("search query must be valid text without NUL characters")
	}
	if query == "" || len(query) > 1024 || in.Offset < 0 || in.Offset > 1_000_000 || in.Limit < 0 || in.Limit > 50 {
		return nil, errors.New("provide a search query up to 1024 bytes, limit 1–50 and offset 0–1000000")
	}
	if in.Limit == 0 {
		in.Limit = 10
	}
	if in.Source == "" {
		in.Source = "local"
	}
	if in.Source != "local" && in.Source != "tidal" && in.Source != "all" {
		return nil, errors.New("source must be local, tidal or all")
	}
	sources := parseSources(in.Source)
	streams, err := searchStreams(url.Values{"type": {in.Type}}, sources, in.Offset)
	if err != nil {
		return nil, err
	}
	result, err := h.Search.runSearch(ctx, c.user.ID, query, in.Limit, sources, streams, true)
	if err != nil {
		return nil, mcpStoreError(err)
	}
	return result, nil
}

type mcpLyrics struct {
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Album      string `json:"album,omitempty"`
	DurationMS int    `json:"duration_ms,omitempty" jsonschema:"Track duration in milliseconds to help distinguish versions."`
}

func (h *MCP) lyrics(ctx context.Context, c *mcpCaller, in mcpLyrics) (any, error) {
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Artist) == "" || len(in.Title)+len(in.Artist)+len(in.Album) > 4096 || in.DurationMS < 0 {
		return nil, errors.New("provide a title, artist and optional album and duration")
	}
	if ok, retry := h.AllowLyrics(c.request); !ok {
		return nil, fmt.Errorf("lyrics rate limit reached, retry in %d seconds", retry)
	}
	q := url.Values{"track_name": {in.Title}, "artist_name": {in.Artist}, "album_name": {in.Album}}
	if in.DurationMS > 0 {
		q.Set("duration", strconv.FormatFloat(float64(in.DurationMS)/1000, 'f', -1, 64))
	}
	// Word times are for highlighting along with playback; here they'd only be bulk.
	result, ok := h.Lyrics.lookup(ctx, q, false)
	if !ok {
		return nil, errors.New("lyrics not found")
	}
	return map[string]any{"provider": result.provider, "lyrics": json.RawMessage(result.body)}, nil
}
