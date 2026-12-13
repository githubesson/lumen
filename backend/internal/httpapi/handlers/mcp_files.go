package handlers

import (
	"bytes"
	"context"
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
	"github.com/githubesson/lumen/internal/trackref"
)

// A base64-encoded chunk and its JSON envelope fit in the 1 MiB request cap.
const mcpChunkBytes = 512 << 10

type mcpFile struct {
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
		return tidalDownload(ref.ID, in)
	}
	t, err := h.Tracks.Library.GetTrackPlayback(ctx, ref.LocalID, c.user.ID)
	if err != nil {
		return nil, mcpStoreError(err)
	}
	if t.Source == trackref.SourceTIDAL {
		return tidalDownload(t.ExternalID, in)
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
	path := "/api/tracks/" + ref.LocalID.String() + "/stream"
	out := map[string]any{
		"filename": filepath.Base(t.FilePath), "content_type": audioContentType(t.Format, t.FilePath),
		"file_size": info.Size(), "download_path": path + "?download=1", "stream_path": path,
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
	end := in.Offset + int64(len(buf))
	out["data_base64"] = base64.StdEncoding.EncodeToString(buf)
	out["next_offset"] = end
	out["complete"] = end == info.Size()
	return out, nil
}

func tidalDownload(id string, in mcpFile) (any, error) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil || n == 0 {
		return nil, errors.New("invalid TIDAL track ID")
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
	ID       string `json:"upload_id,omitempty" jsonschema:"Omit on the first call. Use the returned upload_id thereafter."`
	Offset   int64  `json:"offset,omitempty" jsonschema:"Zero on the first call. Use the returned next_offset thereafter."`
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
	if in.Total == 0 && in.ID == "" {
		in.Total = size
	}
	if in.Total <= 0 || in.Total > maxUploadFileBytes || in.Offset < 0 || in.Offset > in.Total-size || (in.ID == "") != (in.Offset == 0) {
		return nil, errors.New("invalid offset or total_bytes, maximum file size is 512 MiB")
	}
	if in.ID == "" {
		if ok, retry := h.AllowUpload(c.request); !ok {
			return nil, fmt.Errorf("upload rate limit reached, retry in %d seconds", retry)
		}
		if h.Library.UploadQuotaBytes > 0 && c.user.Role != models.RoleAdmin && in.Total > h.Library.UploadQuotaBytes {
			return nil, errors.New("storage quota exceeded")
		}
	}
	var reader io.Reader = bytes.NewReader(data)
	if in.Total != size {
		part, err := h.uploads.append(c, in, data)
		if err != nil {
			return nil, err
		}
		if in.Offset+size < in.Total {
			return map[string]any{"complete": false, "upload_id": part.id, "next_offset": in.Offset + size}, nil
		}
		defer h.uploads.discard(part)
		reader = io.NewSectionReader(part.file, 0, in.Total)
	}
	file := uploadFile{in.Filename, in.Total, func() (io.ReadCloser, error) { return io.NopCloser(reader), nil }}
	results, _, err := h.Library.uploadFiles(ctx, c.user, "personal", []uploadFile{file})
	if err != nil {
		return nil, err
	}
	result := results[0]
	if result.Error == "storage quota exceeded" {
		return nil, errors.New(result.Error)
	}
	if result.Error != "" || result.Skipped || result.TrackID == "" {
		return nil, errors.New("could not import this audio file")
	}
	return map[string]any{"complete": true, "track_id": result.TrackID, "inserted": result.Inserted, "dedup": result.Dedup}, nil
}

// Incomplete files stay outside every watched music directory. Keep a slot
// occupied through ingest, so parallel final chunks cannot bypass the cap.
type mcpUploads struct {
	mu      sync.Mutex
	pending map[string]*mcpPart
}

type mcpPart struct {
	id, name       string
	key, user      uuid.UUID
	total, written int64
	file           *os.File
	timer          *time.Timer
	cleanupPath    string
}

func (u *mcpUploads) append(c *mcpCaller, in mcpUpload, data []byte) (*mcpPart, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	part := u.pending[in.ID]
	if in.ID == "" {
		count := 0
		for _, p := range u.pending {
			if p.user == c.user.ID {
				count++
			}
		}
		if count >= 2 || len(u.pending) >= 8 {
			return nil, errors.New("too many pending uploads, finish one or wait for expiry")
		}
		f, err := os.CreateTemp("", "lumen-mcp-*")
		if err != nil {
			return nil, errors.New("cannot stage upload")
		}
		part = &mcpPart{id: uuid.NewString(), name: in.Filename, key: c.key, user: c.user.ID, total: in.Total, file: f}
		// On Unix the open file then disappears even on a server crash.
		if os.Remove(f.Name()) != nil {
			part.cleanupPath = f.Name()
		}
		if u.pending == nil {
			u.pending = make(map[string]*mcpPart)
		}
		u.pending[part.id] = part
	}
	if part == nil || part.key != c.key || part.user != c.user.ID || part.total != in.Total || part.name != in.Filename || part.written != in.Offset {
		return nil, errors.New("unknown upload or mismatched filename, total_bytes or offset")
	}
	if _, err := part.file.Write(data); err != nil {
		u.closeLocked(part)
		return nil, errors.New("could not stage upload chunk")
	}
	part.written += int64(len(data))
	if part.timer != nil {
		part.timer.Stop()
	}
	if part.written < part.total {
		at := part.written
		part.timer = time.AfterFunc(10*time.Minute, func() {
			u.mu.Lock()
			defer u.mu.Unlock()
			if u.pending[part.id] == part && part.written == at {
				u.closeLocked(part)
			}
		})
	}
	return part, nil
}

func (u *mcpUploads) discard(part *mcpPart) {
	u.mu.Lock()
	defer u.mu.Unlock()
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
