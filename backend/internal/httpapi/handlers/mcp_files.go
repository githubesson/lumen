package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/models"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

// A base64-encoded chunk and its JSON envelope fit in the 1 MiB request cap.
const mcpChunkBytes = 512 << 10

type mcpFile struct {
	Version  string `json:"file_version,omitempty" jsonschema:"Pass the file_version from the first read to detect a changed file."`
	TrackID  string `json:"track_id" jsonschema:"Track ID from search or get_playlist."`
	Offset   int64  `json:"offset,omitempty" jsonschema:"First byte to read, starting at zero."`
	MaxBytes int64  `json:"max_bytes,omitempty" jsonschema:"Up to 524288 bytes. Omit for metadata only."`
}

func (h *MCP) getFile(ctx context.Context, c *mcpCaller, in mcpFile) (any, error) {
	ref, err := trackref.Parse(in.TrackID)
	if err != nil || in.Offset < 0 || in.MaxBytes < 0 || in.MaxBytes > mcpChunkBytes {
		return nil, errors.New("provide a track ID, nonnegative offset and max_bytes up to 524288")
	}
	if ref.Source == trackref.SourceTIDAL {
		return h.tidalDownload(ref.ID, in)
	}
	t, err := h.Tracks.Library.GetTrackPlayback(ctx, ref.LocalID, c.user.ID)
	if err != nil {
		return nil, mcpStoreError(err)
	}
	if t.Source == trackref.SourceTIDAL {
		return h.tidalDownload(t.ExternalID, in)
	}
	f, _ := h.Tracks.openLocalAudio(ctx, ref.LocalID, c.user.ID, t)
	if f == nil {
		return nil, errors.New("audio file unavailable")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("audio file unavailable")
	}
	// A linked song can switch playback files between chunk requests.
	version := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s:%d:%d", t.FilePath, info.Size(), info.ModTime().UnixNano())))
	if in.Version != "" && in.Version != version {
		return nil, errors.New("audio file changed, restart from offset zero")
	}
	path := "/api/tracks/" + ref.LocalID.String() + "/stream"
	out := map[string]any{
		"filename": filepath.Base(t.FilePath), "content_type": audioContentType(t.Format, t.FilePath),
		"file_size": info.Size(), "file_version": version, "download_path": path + "?download=1", "stream_path": path,
	}
	if in.MaxBytes == 0 {
		return out, nil
	}
	if in.Offset >= info.Size() {
		return nil, errors.New("offset is past the end of the file")
	}
	buf := make([]byte, min(in.MaxBytes, info.Size()-in.Offset))
	if _, err := f.ReadAt(buf, in.Offset); err != nil {
		return nil, errors.New("could not read file chunk")
	}
	after, err := f.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, errors.New("audio file changed, restart from offset zero")
	}
	end := in.Offset + int64(len(buf))
	out["data_base64"] = base64.StdEncoding.EncodeToString(buf)
	out["next_offset"] = end
	out["complete"] = end == info.Size()
	return out, nil
}

func (h *MCP) tidalDownload(id string, in mcpFile) (any, error) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil || n == 0 {
		return nil, errors.New("invalid TIDAL track ID")
	}
	if !h.Tracks.TIDAL.Configured() {
		return nil, mcpStoreError(tidal.ErrNotConfigured)
	}
	if in.MaxBytes != 0 || in.Offset != 0 {
		return nil, errors.New("TIDAL files require the authenticated download path, omit max_bytes and offset")
	}
	return map[string]string{"source": "tidal", "download_path": "/api/tracks/tidal:" + strconv.FormatUint(n, 10) + "/stream?download=1"}, nil
}

type mcpUpload struct {
	Filename string `json:"filename" jsonschema:"Audio filename with extension, without directories."`
	Data     string `json:"data_base64" jsonschema:"One independently base64-encoded chunk, up to 524288 decoded bytes."`
	Total    int64  `json:"total_bytes,omitempty" jsonschema:"Full file size in bytes, required for multi-call uploads. Maximum 512 MiB."`
	ID       string `json:"upload_id,omitempty" jsonschema:"Supply a fresh UUID on the first call to make it retryable. If omitted on a multi-call upload, Lumen generates one. Reuse it for all chunks."`
	Offset   int64  `json:"offset,omitempty" jsonschema:"Zero on the first call. Use the returned next_offset thereafter."`
}

func parseUploadID(raw string) (string, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return "", errors.New("upload_id must be a UUID")
	}
	return id.String(), nil
}

func (h *MCP) chargeUpload(c *mcpCaller) error {
	if ok, retry := h.AllowUpload(c.request); !ok {
		return fmt.Errorf("upload rate limit reached, retry in %d seconds", retry)
	}
	return nil
}

func (h *MCP) uploadFile(ctx context.Context, c *mcpCaller, in mcpUpload) (any, error) {
	if len(in.Filename) > 255 || strings.ContainsAny(in.Filename, "/\\") || strings.IndexFunc(in.Filename, unicode.IsControl) >= 0 || !ingest.IsSupported(in.Filename) {
		return nil, errors.New("provide a supported audio filename without directories")
	}
	data, err := base64.StdEncoding.DecodeString(in.Data)
	if err != nil || len(data) == 0 || len(data) > mcpChunkBytes {
		return nil, errors.New("provide a base64 chunk of 1–524288 bytes")
	}
	size := int64(len(data))
	if in.Total == 0 && in.Offset == 0 {
		in.Total = size
	}
	if in.Total <= 0 || in.Total > maxUploadFileBytes || in.Offset < 0 || in.Offset > in.Total-size || (in.ID == "" && in.Offset != 0) {
		return nil, errors.New("invalid offset or total_bytes, maximum file size is 512 MiB")
	}
	if in.ID != "" {
		in.ID, err = parseUploadID(in.ID)
		if err != nil {
			return nil, err
		}
	}
	if in.Offset == 0 && h.Library.UploadQuotaBytes > 0 && c.user.Role != models.RoleAdmin && in.Total > h.Library.UploadQuotaBytes {
		return nil, errors.New("storage quota exceeded")
	}
	var completed *mcpUploadResult
	var retryable bool
	var reader io.Reader = bytes.NewReader(data)
	staged := in.Total != size || in.ID != ""
	if staged {
		part, receipt, err := h.stageUpload(c, in, data)
		if err != nil {
			return nil, err
		}
		if receipt != nil {
			return receipt, nil
		}
		if in.Offset+size < in.Total {
			return map[string]any{"complete": false, "upload_id": part.id, "next_offset": in.Offset + size}, nil
		}
		defer func() { h.uploads.finish(part, completed, retryable) }()
		reader = io.NewSectionReader(part.file, 0, in.Total)
	} else if err := h.chargeUpload(c); err != nil {
		return nil, err
	}
	file := uploadFile{in.Filename, in.Total, func() (io.ReadCloser, error) { return io.NopCloser(reader), nil }}
	results, _, err := h.Library.uploadFiles(ctx, c.user, "personal", []uploadFile{file})
	if err != nil {
		retryable = true
		return nil, err
	}
	result := results[0]
	if result.Error == "storage quota exceeded" {
		return nil, errors.New(result.Error)
	}
	if result.Error != "" || result.Skipped || result.TrackID == "" {
		if staged {
			retryable = true
			return nil, errors.New("could not import this audio file, retry the final chunk or use cancel_upload")
		}
		return nil, errors.New("could not import this audio file")
	}
	completed = &mcpUploadResult{Complete: true, TrackID: result.TrackID, Inserted: result.Inserted, Dedup: result.Dedup}
	return completed, nil
}

type mcpUploadResult struct {
	Complete bool   `json:"complete"`
	TrackID  string `json:"track_id"`
	Inserted bool   `json:"inserted"`
	Dedup    bool   `json:"dedup"`
}

type mcpCancel struct {
	ID string `json:"upload_id"`
}

func (h *MCP) cancelUpload(_ context.Context, c *mcpCaller, in mcpCancel) (any, error) {
	id, err := parseUploadID(in.ID)
	if err != nil {
		return nil, err
	}
	u := &h.uploads
	u.mu.Lock()
	defer u.mu.Unlock()
	p := u.pending[id]
	if p == nil || p.key != c.key || p.user != c.user.ID || p.importing {
		return nil, errors.New("no incomplete upload with this ID")
	}
	u.closeLocked(p)
	return map[string]bool{"cancelled": true}, nil
}

// Incomplete files stay outside watched music directories. Hold the slot
// through ingest, so concurrent final chunks cannot bypass the cap.
type mcpUploads struct {
	mu      sync.Mutex
	pending map[string]*mcpPart
	// A small ring of recent acknowledgements lets a client retry a lost
	// final reply without re-importing the file or retaining its bytes.
	recent [128]mcpReceipt
	next   int
}

type mcpChunk struct {
	id, name      string
	key, user     uuid.UUID
	total, offset int64
	digest        [sha256.Size]byte
}

type mcpReceipt struct {
	last    mcpChunk
	result  *mcpUploadResult
	expires time.Time
}

type mcpPart struct {
	mcpChunk
	written     int64
	importing   bool
	deadline    time.Time
	file        *os.File
	timer       *time.Timer
	cleanupPath string
}

const mcpUploadIdle = 10 * time.Minute

func (h *MCP) stageUpload(c *mcpCaller, in mcpUpload, data []byte) (*mcpPart, *mcpUploadResult, error) {
	u := &h.uploads
	chunk := mcpChunk{id: in.ID, name: in.Filename, key: c.key, user: c.user.ID, total: in.Total, offset: in.Offset, digest: sha256.Sum256(data)}
	if chunk.id == "" {
		chunk.id = uuid.NewString()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	part := u.pending[chunk.id]
	if part == nil {
		for i := range u.recent {
			r := &u.recent[i]
			if r.last.id == chunk.id && time.Now().Before(r.expires) {
				if r.last == chunk {
					return nil, r.result, nil
				}
				return nil, nil, errors.New("upload ID unavailable")
			}
		}
		if in.Offset != 0 {
			return nil, nil, errors.New("upload unknown or expired, restart at offset zero")
		}
		count := 0
		for _, p := range u.pending {
			if p.user == c.user.ID {
				count++
			}
		}
		if count >= 2 || len(u.pending) >= 8 {
			return nil, nil, errors.New("too many pending uploads, finish one or use cancel_upload")
		}
		if err := h.chargeUpload(c); err != nil {
			return nil, nil, err
		}
		f, err := os.CreateTemp("", "lumen-mcp-*")
		if err != nil {
			return nil, nil, errors.New("cannot stage upload")
		}
		part = &mcpPart{mcpChunk: chunk, deadline: time.Now().Add(time.Hour), file: f}
		// On Unix the open file then disappears even on a server crash.
		if os.Remove(f.Name()) != nil {
			part.cleanupPath = f.Name()
		}
		if u.pending == nil {
			u.pending = make(map[string]*mcpPart)
		}
		u.pending[part.id] = part
	} else {
		if part.key != c.key || part.user != c.user.ID || part.total != in.Total || part.name != in.Filename {
			return nil, nil, errors.New("unknown upload or mismatched filename or total_bytes")
		}
		if part.importing {
			return nil, nil, errors.New("import in progress, retry the final chunk later")
		}
		if !time.Now().Before(part.deadline) {
			u.closeLocked(part)
			return nil, nil, errors.New("upload expired, restart at offset zero")
		}
		if part.mcpChunk == chunk {
			// A lost acknowledgement must not append the same bytes twice.
			// A retry after a failed ingest starts a new, metered import.
			if part.written == part.total {
				if err := h.chargeUpload(c); err != nil {
					return nil, nil, err
				}
			}
			u.acceptLocked(part)
			return part, nil, nil
		}
		if part.written == part.total {
			return nil, nil, errors.New("retry with the same final chunk or use cancel_upload")
		}
		if part.written != in.Offset {
			return nil, nil, fmt.Errorf("unexpected chunk, next_offset is %d", part.written)
		}
	}
	if _, err := part.file.Write(data); err != nil {
		u.closeLocked(part)
		return nil, nil, errors.New("could not stage upload chunk")
	}
	part.offset, part.digest = chunk.offset, chunk.digest
	part.written += int64(len(data))
	u.acceptLocked(part)
	return part, nil, nil
}

func (u *mcpUploads) acceptLocked(part *mcpPart) {
	part.importing = part.written == part.total
	u.refreshLocked(part)
}

func (u *mcpUploads) refreshLocked(part *mcpPart) {
	if part.timer != nil {
		part.timer.Stop()
		part.timer = nil
	}
	if part.importing {
		return
	}
	// A stopped callback can already be waiting for the lock. A retry
	// refreshes the timer without advancing the offset, so compare timers.
	var timer *time.Timer
	timer = time.AfterFunc(min(mcpUploadIdle, time.Until(part.deadline)), func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.pending[part.id] == part && part.timer == timer {
			u.closeLocked(part)
		}
	})
	part.timer = timer
}

func (u *mcpUploads) finish(part *mcpPart, result *mcpUploadResult, retryable bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if result != nil {
		u.recent[u.next] = mcpReceipt{part.mcpChunk, result, time.Now().Add(mcpUploadIdle)}
		u.next = (u.next + 1) % len(u.recent)
	} else if retryable && time.Now().Before(part.deadline) {
		part.importing = false
		u.refreshLocked(part)
		return
	}
	u.closeLocked(part)
}

func (u *mcpUploads) closeLocked(part *mcpPart) {
	delete(u.pending, part.id)
	if part.timer != nil {
		part.timer.Stop()
	}
	_ = part.file.Close()
	if part.cleanupPath != "" {
		_ = os.Remove(part.cleanupPath)
	}
}
