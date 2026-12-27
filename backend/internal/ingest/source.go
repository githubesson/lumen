package ingest

import (
	"context"
	"os"

	"github.com/githubesson/lumen/internal/audiofile"
	"github.com/githubesson/lumen/internal/library"
)

// source is what ingest reads from a file before it touches the database.
type source struct {
	path     string
	stat     os.FileInfo // the file as it was before reading
	md       *Metadata
	identity audiofile.Identity
	info     *AudioInfo
	probeErr error
	err      error // the file can't be ingested; what was read of it is dropped

	coverPath string
	coverErr  error
}

// readSource reads a file's tags, audio hash and stream info. The caller
// stores the cover.
func readSource(ctx context.Context, path string, stat os.FileInfo) *source {
	src := &source{path: path, stat: stat}
	if src.md, src.err = ParseFile(path); src.err != nil {
		return src
	}
	if src.identity, src.err = audiofile.Identify(ctx, path); src.err != nil {
		src.md = nil // a rescan holds on to src for a while, and md to a picture
		return src
	}

	// Probe the audio stream for duration / bitrate / bit depth / sample rate / channels.
	// A failure here is non-fatal: the track still ingests, we just record
	// zeros and log — users can see the title, play it, etc. ErrProbeUnsupported
	// (formats without a native parser) is silently accepted.
	src.info, src.probeErr = ProbeAudio(ctx, path)
	if src.info == nil {
		src.info = &AudioInfo{}
	}

	// Catch-all: tracks that arrive with no artist metadata AND no album tag
	// get filed under an "Others" album so they don't vanish from the albums
	// view. Users can still re-tag them later via the track edit dialog.
	if len(src.md.Artists) == 0 && src.md.Album == "" {
		src.md.Album = library.CatchAllAlbum
	}
	return src
}
