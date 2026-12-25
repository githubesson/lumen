package handlers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/models"
	"github.com/githubesson/lumen/internal/pathsafe"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/storage"
)

type Library struct {
	Ingest     *ingest.Service
	Library    *library.Store
	Background context.Context
	StartJob   func(func())
	// UploadQuotaBytes caps a non-admin user's total personal uploads; 0
	// disables the cap.
	UploadQuotaBytes int64

	mu     sync.Mutex
	rescan *ingest.RescanProgress

	// uploadLocks holds one single-slot channel per user. A quota-limited upload
	// holds its user's lock from the usage check through ingest, so
	// concurrent requests cannot all pass the check against the same usage.
	// In-process only: run one backend replica, or put the check behind a
	// shared lock, if you scale out.
	uploadLocks sync.Map
}

const (
	maxUploadBytes       int64 = 512 << 20
	maxUploadFileBytes   int64 = 512 << 20
	maxMultipartMemBytes int64 = 32 << 20
)

// log returns the handler's structured logger, falling back to the slog
// default so call sites never need a nil check.
func (h *Library) log() *slog.Logger {
	if h.Ingest != nil && h.Ingest.Logger != nil {
		return h.Ingest.Logger
	}
	return slog.Default()
}

// Upload accepts multipart audio files and ingests them. The `scope` form
// field picks the destination:
//
//   - scope=personal (default) — stored under MUSIC_ROOT/.users/<user-id>/,
//     owned by the uploader, only visible to them.
//   - scope=global — stored under MUSIC_ROOT/uploads/, part of the shared
//     library. Admin-only.
func (h *Library) Upload(w http.ResponseWriter, r *http.Request) {
	u, ok := requireUser(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxMultipartMemBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			h.log().Warn("upload rejected: body exceeds size limit",
				"user", u.ID, "limit_bytes", maxUploadBytes, "err", err)
			http.Error(w, "upload too large", http.StatusRequestEntityTooLarge)
			return
		}
		h.log().Warn("upload rejected: malformed multipart form", "user", u.ID, "err", err)
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	scope := strings.TrimSpace(r.FormValue("scope"))
	if scope == "" {
		scope = "personal"
	}
	var files []uploadFile
	for _, part := range r.MultipartForm.File["files"] {
		files = append(files, uploadFile{part.Filename, part.Size, func() (io.ReadCloser, error) { return part.Open() }})
	}
	results, status, err := h.uploadFiles(r.Context(), u, scope, files)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// Let the timeout middleware supply the 504 after cancellation cleanup.
		return
	}
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, http.StatusOK, results)
}

type uploadFile struct {
	Filename string
	Size     int64
	Open     func() (io.ReadCloser, error)
}

type uploadResult struct {
	File     string `json:"file"`
	Inserted bool   `json:"inserted"`
	// Promoted: a shared upload that took over someone's personal copy
	// of the same audio. Inserted into the shared library, but the track
	// isn't new, so a cancel must not delete it. Always sent, false
	// included: a client can then tell this server from an older one
	// that doesn't say, and leave a shared upload's tracks alone there.
	Promoted bool   `json:"promoted"`
	Dedup    bool   `json:"dedup,omitempty"`
	Skipped  bool   `json:"skipped,omitempty"`
	Error    string `json:"error,omitempty"`
	TrackID  string `json:"track_id,omitempty"`
}

// uploadFiles applies the same scope, quota lock, ingest and cancellation
// rules to multipart uploads and completed MCP transfers.
func (h *Library) uploadFiles(ctx context.Context, u *models.User, scope string, files []uploadFile) ([]uploadResult, int, error) {
	var (
		ownerID *uuid.UUID
		destDir string
	)
	switch scope {
	case "global":
		if u.Role != models.RoleAdmin {
			h.log().Warn("upload rejected: non-admin requested global scope", "user", u.ID)
			return nil, http.StatusForbidden, errors.New("admin required for global scope")
		}
		destDir = filepath.Join(h.Ingest.MusicRoot, "uploads")
	case "personal":
		uid := u.ID
		ownerID = &uid
		destDir = filepath.Join(h.Ingest.MusicRoot, ".users", u.ID.String())
	default:
		h.log().Warn("upload rejected: invalid scope", "user", u.ID, "scope", scope)
		return nil, http.StatusBadRequest, errors.New("scope must be personal or global")
	}

	if len(files) == 0 {
		h.log().Warn("upload rejected: no files in request", "user", u.ID, "scope", scope)
		return nil, http.StatusBadRequest, errors.New("no files")
	}
	h.log().Info("upload starting",
		"user", u.ID, "scope", scope, "files", len(files), "dest_dir", destDir)

	results := make([]uploadResult, 0, len(files))

	enforceQuota := ownerID != nil && u.Role != models.RoleAdmin && h.UploadQuotaBytes > 0
	if enforceQuota {
		v, _ := h.uploadLocks.LoadOrStore(u.ID, make(chan struct{}, 1))
		lock := v.(chan struct{})
		select {
		case lock <- struct{}{}:
			defer func() { <-lock }()
		case <-ctx.Done():
			return nil, http.StatusServiceUnavailable, errors.New("upload cancelled")
		}
	}

	// Tracks this request added, undone if the client goes away mid-request.
	// A failed shared upload keeps its file, cancelled or not: the watcher
	// ingests it a moment later and may promote a user's personal copy of the
	// same audio onto it, which removing the file under it would leave
	// pointing at nothing (ingest's dropIfVanished covers new rows only). A
	// cancel doesn't cut a shared ingest short (below), so this is rare.
	var added []uuid.UUID
	for _, fh := range files {
		if ctx.Err() != nil {
			break // the client cancelled: nothing after this file is wanted
		}
		name := filepath.Base(fh.Filename)
		if !ingest.IsSupported(name) {
			results = append(results, uploadResult{File: fh.Filename, Skipped: true})
			continue
		}
		if fh.Size > maxUploadFileBytes {
			results = append(results, uploadResult{File: fh.Filename, Error: "file too large"})
			continue
		}
		if enforceQuota {
			used, err := h.Library.PersonalUploadBytes(ctx, u.ID)
			if err != nil {
				h.log().Error("upload: quota lookup failed", "user", u.ID, "err", err)
				results = append(results, uploadResult{File: fh.Filename, Error: "internal error"})
				continue
			}
			if used+fh.Size > h.UploadQuotaBytes {
				h.log().Warn("upload: personal storage quota exceeded",
					"user", u.ID, "file", fh.Filename, "used_bytes", used, "quota_bytes", h.UploadQuotaBytes)
				results = append(results, uploadResult{File: fh.Filename, Error: "storage quota exceeded"})
				continue
			}
		}
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			h.log().Error("upload: could not create destination directory — check filesystem permissions on the music volume",
				"user", u.ID, "file", fh.Filename, "dir", destDir, "err", err)
			results = append(results, uploadResult{File: fh.Filename, Error: err.Error()})
			continue
		}
		src, err := fh.Open()
		if err != nil {
			h.log().Error("upload: could not open the uploaded file part",
				"user", u.ID, "file", fh.Filename, "err", err)
			results = append(results, uploadResult{File: fh.Filename, Error: err.Error()})
			continue
		}
		dst, _, copyErr := writeUniqueUpload(ctx, destDir, name, src, maxUploadFileBytes)
		_ = src.Close()
		if copyErr != nil {
			if errors.Is(copyErr, errFileTooLarge) {
				h.log().Warn("upload: file exceeds per-file size limit",
					"user", u.ID, "file", fh.Filename, "limit_bytes", maxUploadFileBytes)
				results = append(results, uploadResult{File: fh.Filename, Error: "file too large"})
				continue
			}
			h.log().Error("upload: writing the uploaded file to disk failed",
				"user", u.ID, "file", fh.Filename, "dst", dst, "err", copyErr)
			results = append(results, uploadResult{File: fh.Filename, Error: copyErr.Error()})
			continue
		}

		// A shared file's ingest isn't cut short by a cancel: one left
		// half-done stays in uploads/ for the watcher, which would add it
		// (or promote a user's copy of it) after the dialog said it was
		// undone. Finished, its outcome is known and the undo below takes
		// back a new track and leaves a promoted one. A cancel waits for at
		// most this one file. A personal upload's failed file is removed
		// instead, so it can stop at once.
		ingestCtx, stop := ctx, context.CancelFunc(func() {})
		if ownerID == nil {
			ingestCtx, stop = context.WithTimeout(context.WithoutCancel(ctx), sharedIngestTimeout)
		}
		res := h.Ingest.IngestFileAs(ingestCtx, dst, ownerID, true)
		stop()
		// res.Skipped must be honoured: a file that vanished between write and
		// stat comes back Inserted=false, Err=nil, and was reported as
		// `dedup: true` — a success. The nil track id likewise has to stay out of
		// the response; omitempty cannot suppress an all-zeroes UUID string.
		rr := uploadResult{
			File:     fh.Filename,
			Inserted: res.Inserted,
			Promoted: res.Promoted,
			Skipped:  res.Skipped,
			Dedup:    !res.Inserted && !res.Skipped && res.Err == nil,
		}
		if res.TrackID != uuid.Nil {
			rr.TrackID = res.TrackID.String()
			if addedByUpload(res) {
				added = append(added, res.TrackID)
			}
		}
		if res.Err != nil {
			h.log().Error("upload: ingest failed after the file was written to disk",
				"user", u.ID, "file", fh.Filename, "dst", dst, "err", res.Err)
			rr.Error = res.Err.Error()
			// .users/ is outside the watcher, so nothing would ever retry or
			// clean up a failed personal upload; don't let junk accumulate.
			if ownerID != nil {
				removeFailedUpload(h.log(), res.Path, dst)
			}
		}
		results = append(results, rr)
	}

	if ctx.Err() != nil {
		// Nobody will see the results, so nothing this request added may stay
		// behind taking up space (and quota) the user didn't mean to use.
		h.undoCancelledUpload(context.WithoutCancel(ctx), u.ID, ownerID, destDir, added)
		return nil, 0, ctx.Err()
	}

	// Summary line: one glance at the logs shows whether an upload batch went
	// cleanly or partially failed, without grepping the per-file lines above.
	var inserted, dedup, skipped, failed int
	for _, rr := range results {
		switch {
		case rr.Error != "":
			failed++
		case rr.Skipped:
			skipped++
		case rr.Inserted:
			inserted++
		default:
			dedup++
		}
	}
	level := slog.LevelInfo
	if failed > 0 {
		level = slog.LevelWarn
	}
	h.log().Log(ctx, level, "upload finished",
		"user", u.ID, "scope", scope, "total", len(results),
		"inserted", inserted, "dedup", dedup, "skipped", skipped, "failed", failed)

	return results, http.StatusOK, nil
}

// Rescan starts a background scan, optionally forcing unchanged files to be read.
// Missing files in a folder whose drive seems to be away stay in the library;
// gone=<folder>, which can be repeated, says that they are gone for good.
// Calling it while a scan is in progress returns 409.
func (h *Library) Rescan(w http.ResponseWriter, r *http.Request) {
	options := ingest.RescanOptions{Gone: r.URL.Query()["gone"]}
	for _, folder := range options.Gone {
		if !pathsafe.WithinAnyRoot(h.Ingest.AllRoots(r.Context()), folder) {
			http.Error(w, "gone must be a music folder", http.StatusBadRequest)
			return
		}
	}
	if raw := r.URL.Query().Get("force"); raw != "" {
		var err error
		options.Force, err = strconv.ParseBool(raw)
		if err != nil {
			http.Error(w, "invalid force", http.StatusBadRequest)
			return
		}
	}
	h.mu.Lock()
	if h.rescan != nil && !h.rescan.Done.Load() {
		h.mu.Unlock()
		http.Error(w, "rescan already in progress", http.StatusConflict)
		return
	}
	p := &ingest.RescanProgress{}
	h.rescan = p
	h.mu.Unlock()

	// Detach from the request: the handler returns immediately with 202, and
	// the goroutine needs a context that outlives the response. Keep request
	// values (for tracing) but drop the cancel signal.
	scanCtx := h.Background
	if scanCtx == nil {
		scanCtx = context.WithoutCancel(r.Context())
	}
	job := func() {
		if err := h.Ingest.RescanWithOptions(scanCtx, p, options); err != nil {
			msg := err.Error()
			p.Failure.Store(&msg)
			h.log().Error("library rescan failed", "err", err)
		}
	}
	if h.StartJob != nil {
		h.StartJob(job)
	} else {
		safego.Go("library rescan", job)
	}
	w.WriteHeader(http.StatusAccepted)
}

// RescanStatus returns the progress of the most recent rescan.
func (h *Library) RescanStatus(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	p := h.rescan
	h.mu.Unlock()
	if p == nil {
		writeJSON(w, http.StatusOK, map[string]any{"running": false})
		return
	}
	status := map[string]any{
		"running":   !p.Done.Load(),
		"total":     p.Total.Load(),
		"processed": p.Processed.Load(),
		"inserted":  p.Inserted.Load(),
		"dedup":     p.Dedup.Load(),
		"unchanged": p.Unchanged.Load(),
		"errored":   p.Errored.Load(),
		"pruned":    p.Pruned.Load(),
	}
	if msg := p.FailureMessage(); msg != "" {
		status["error"] = msg
	}
	if kept := p.Kept.Load(); kept != nil && len(*kept) > 0 {
		status["kept"] = *kept
	}
	writeJSON(w, http.StatusOK, status)
}

type ingestErrorsResp struct {
	Errors []library.IngestError `json:"errors"`
	Total  int                   `json:"total"`
}

// Errors lists files that failed to import under the folders being scanned
// now: the latest error per file, with the total number of failing files for
// when there are more than fit.
func (h *Library) Errors(w http.ResponseWriter, r *http.Request) {
	errs, total, err := h.Library.ListIngestErrors(r.Context(), h.Ingest.AllRoots(r.Context()), 200)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, ingestErrorsResp{Errors: errs, Total: total})
}

// sharedIngestTimeout bounds a shared upload's per-file ingest, which a
// cancel doesn't interrupt (see Upload).
const sharedIngestTimeout = 5 * time.Minute

// addedByUpload reports whether a cancelled upload should take this file's
// track back: a new track only. A dedup hit, or a promotion (a shared upload
// taking over a user's personal row of the same audio), was already there.
func addedByUpload(res ingest.Outcome) bool {
	return res.Inserted && !res.Promoted && res.Err == nil && res.TrackID != uuid.Nil
}

// undoCancelledUpload removes the tracks an upload request added before its
// client went away: their rows, then their files, but only files inside this
// upload's own destination directory (never another user's or a library
// file that a row also points at).
func (h *Library) undoCancelledUpload(ctx context.Context, userID uuid.UUID, ownerID *uuid.UUID, destDir string, added []uuid.UUID) {
	removed := 0
	for _, id := range added {
		var paths []string
		if ownerID != nil {
			p, err := h.Library.DeletePersonalTrack(ctx, id, *ownerID)
			if err != nil {
				h.log().Warn("cancelled upload: removing an added personal track failed", "track", id, "user", userID, "err", err)
				continue
			}
			paths = []string{p}
		} else {
			ps, err := h.Library.DeleteGlobalTrack(ctx, id)
			if err != nil {
				h.log().Warn("cancelled upload: removing an added track failed", "track", id, "user", userID, "err", err)
				continue
			}
			paths = ps
		}
		for _, p := range paths {
			if inDest, _ := pathsafe.WithinRoot(destDir, p); !inDest || p == "" {
				continue
			}
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				h.log().Warn("cancelled upload: removing a file failed", "path", p, "err", err)
			}
		}
		removed++
	}
	h.log().Info("upload cancelled by the client; undid what it added",
		"user", userID, "added", len(added), "removed", removed)
}

// removeFailedUpload deletes a personal upload whose ingest failed. Ingest
// may have renamed the file (invalid UTF-8 names), so prefer its final path.
func removeFailedUpload(log *slog.Logger, ingestedPath, written string) {
	p := written
	if ingestedPath != "" {
		p = ingestedPath
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warn("upload: removing failed upload", "path", p, "err", err)
	}
}

// createUniqueUpload atomically reserves a destination name and returns the
// open file. O_EXCL is essential here: checking with Stat and opening later
// lets concurrent uploads choose and truncate the same path.
func createUniqueUpload(dir, name string) (string, *os.File, error) {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 0; i < 10000; i++ {
		candidateName := name
		if i > 0 {
			candidateName = base + "-" + strconv.Itoa(i) + ext
		}
		candidate := filepath.Join(dir, candidateName)
		f, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return candidate, f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
	}
	return "", nil, os.ErrExist
}

// writeUniqueUpload owns cleanup of the exclusively-created destination. A
// short read, write failure, close failure, size violation, or cancellation
// cannot leave a partial file behind for a later rescan to ingest.
func writeUniqueUpload(ctx context.Context, dir, name string, src io.Reader, maxBytes int64) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	dst, out, err := createUniqueUpload(dir, name)
	if err != nil {
		return "", 0, err
	}
	written, copyErr := copyFileLimited(out, storage.ContextReader(ctx, src), maxBytes)
	if copyErr == nil {
		copyErr = ctx.Err()
	}
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr == nil {
		copyErr = ctx.Err()
	}
	if copyErr != nil {
		_ = os.Remove(dst)
		return "", written, copyErr
	}
	return dst, written, nil
}
