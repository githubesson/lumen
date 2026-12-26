package handlers

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/mediaembed"
)

// maxDownloadCoverBytes bounds a stored album cover read for embedding.
// Stored covers are normalized to at most 1024 px, far below this.
const maxDownloadCoverBytes = 16 << 20

// tagSlots bounds concurrent ffmpeg remuxes of downloads, local and TIDAL:
// each holds an ffmpeg process and a temp copy of the file.
var tagSlots = make(chan struct{}, 4)

// serveTaggedLocal answers a download of a local track with a copy of its
// file carrying the library's metadata, the way TIDAL downloads carry
// TIDAL's: title, artists, album, album artist, year, numbering, genre,
// composer, comment, ISRC, and the album cover the viewer sees. The audio
// is stream-copied in its own container, and the file's other tags stay.
//
// It reports whether it served the request. It serves nothing when the
// format can't be retagged in place, ffmpeg is missing, or the remux fails;
// the caller then serves the file as stored.
func (h *Tracks) serveTaggedLocal(w http.ResponseWriter, r *http.Request, trackID, viewerID uuid.UUID, path string) bool {
	hint, ok := mediaembed.HintFromPath(path)
	if !ok || !mediaembed.Available() {
		return false
	}
	if r.Method == http.MethodHead {
		// The tagged file is built on GET. Its length and validators
		// cannot be inferred from the file on disk.
		w.Header().Set("Content-Type", mediaembed.ContentType(hint))
		w.Header().Set("Cache-Control", "private, max-age=0")
		w.WriteHeader(http.StatusOK)
		return true
	}
	ctx := r.Context()
	tags, err := h.Library.TrackTags(ctx, trackID, viewerID)
	if err != nil {
		h.log().Warn("download: track tags unavailable; serving the file as stored", "track", trackID, "err", err)
		return false
	}
	cover := h.downloadCover(ctx, trackID, tags.CoverPath)

	select {
	case tagSlots <- struct{}{}:
		defer func() { <-tagSlots }()
	case <-ctx.Done():
		return true // the client left
	}
	tagged, err := mediaembed.EmbedFile(ctx, path, cover, mediaembed.Metadata{
		Title:       tags.Title,
		Artist:      strings.Join(tags.Performers, "; "),
		Album:       tags.Album,
		AlbumArtist: tags.AlbumArtist,
		Year:        tags.Year,
		TrackNo:     tags.TrackNo,
		DiscNo:      tags.DiscNo,
		ISRC:        tags.ISRC,
		Genre:       tags.Genre,
		Composer:    tags.Composer,
		Comment:     tags.Comment,
	}, hint)
	if err != nil {
		if ctx.Err() != nil {
			return true
		}
		h.log().Warn("download: retagging failed; serving the file as stored", "track", trackID, "err", err)
		return false
	}
	defer tagged.Cleanup()
	h.log().Info("download: local track served with library metadata",
		"track", trackID, "size", tagged.Size, "format", tagged.Format, "cover", cover != nil)
	serveDownloadFile(w, r, tagged.File, mediaembed.ContentType(hint), "track"+tagged.Ext)
	return true
}

// fileState is what stat tells of a file's content. A rewrite or replacement
// may keep the size and modification time, but not the rest (fileChange).
type fileState struct {
	size, modified int64
	inode          uint64
	changed        int64
}

func stateOf(info os.FileInfo) fileState {
	inode, changed := fileChange(info)
	return fileState{info.Size(), info.ModTime().UnixNano(), inode, changed}
}

// etag names the file at path in this state. The path counts too: a linked
// song can switch playback files between requests. It is empty when the change
// time is unknown, as another file could then pass for this one: a download
// that was cut off starts over.
func (s fileState) etag(path string) string {
	if s.changed == 0 {
		return ""
	}
	return fmt.Sprintf(`"%x"`, sha256.Sum256(fmt.Appendf(nil, "%s:%v", path, s)))
}

// unchangedFile fails reads once the file is no longer in state. Tag editors
// rewrite files in place, and a client saving one meanwhile would keep a mix
// of both versions. Cut off, it asks again and starts over.
//
// The file isn't embedded: net would find it and use sendfile, past Read.
type unchangedFile struct {
	f     *os.File
	state fileState
}

func (f *unchangedFile) Seek(offset int64, whence int) (int64, error) {
	return f.f.Seek(offset, whence)
}

func (f *unchangedFile) Read(p []byte) (int, error) {
	n, err := f.f.Read(p)
	now, statErr := f.f.Stat()
	if statErr != nil || stateOf(now) != f.state {
		return 0, errors.New("audio file changed while it was served")
	}
	return n, err
}

// serveDownloadFile serves a download's file with Range support. It has no
// modification time: its tags follow the library or TIDAL, not the file's.
// It is built anew for every request, so its ETag is a hash of its bytes: an
// interrupted download resumes only when the rebuilt file is the same.
func serveDownloadFile(w http.ResponseWriter, r *http.Request, f io.ReadSeeker, contentType, name string) {
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err == nil {
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sum.Sum(nil)))
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, max-age=0")
	http.ServeContent(w, r, name, time.Time{}, f)
}

// downloadCover reads a stored album cover for embedding; nil when there is
// none or it can't be read, and the file's own art stays.
func (h *Tracks) downloadCover(ctx context.Context, trackID uuid.UUID, key string) []byte {
	if key == "" || h.Storage == nil {
		return nil
	}
	rc, _, err := h.Storage.Get(ctx, key)
	if err != nil {
		h.log().Warn("download: album cover unavailable; keeping the file's art", "track", trackID, "err", err)
		return nil
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxDownloadCoverBytes+1))
	if err != nil || len(data) > maxDownloadCoverBytes {
		h.log().Warn("download: album cover unreadable; keeping the file's art", "track", trackID, "err", err)
		return nil
	}
	return data
}
