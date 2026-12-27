package ingest

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"github.com/githubesson/lumen/internal/audiofile"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/pathsafe"
)

// An alias row alone says nothing about the file there now. Remember only
// copies we read successfully, and only as a hint for ordinary rescans.
// Restarting or evicting an entry costs another read.
const maxKnownAliases = 4096

type knownAlias struct {
	library.IngestedAlias
	original, copy os.FileInfo
}

type aliasCache struct {
	mu    sync.Mutex
	files map[string]*knownAlias
}

func (c *aliasCache) get(path string) *knownAlias {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.files[path]
}

func (c *aliasCache) set(path string, a *knownAlias) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if a == nil {
		delete(c.files, path)
		return
	}
	if c.files == nil {
		c.files = make(map[string]*knownAlias)
	}
	if len(c.files) >= maxKnownAliases {
		// Evict one arbitrary entry. A FIFO would miss every time on a
		// library with just one more copy than fits.
		for old := range c.files {
			delete(c.files, old)
			break
		}
	}
	c.files[path] = a
}

// Check at the writer, in walk order. Even a copy that hasn't changed may
// need to take over for an original that went away while it was queued.
func (s *Service) unchangedAlias(ctx context.Context, path string, a *knownAlias, fingerprints map[string]library.IngestFingerprint) bool {
	abs, err := filepath.Abs(a.OriginalPath)
	fp, ok := fingerprints[abs]
	if err != nil || !ok || fp.Size != a.original.Size() || fp.MTimeNS != a.original.ModTime().UnixNano() {
		return false
	}
	roots := s.AllRoots(ctx)
	if !pathsafe.WithinAnyRoot(roots, a.OriginalPath) || !pathsafe.WithinAnyRoot(roots, path) {
		return false
	}
	current, err := s.Library.AliasCurrent(ctx, path, a.IngestedAlias, fp)
	if err != nil || !current {
		return false // let the normal ingest handle any failure
	}
	stillThere := func(path string, before os.FileInfo) bool {
		now, err := os.Lstat(path)
		return err == nil && now.Mode().IsRegular() && sameFile(before, now) && audiofile.SameChangeTime(before, now) && !s.gone.has(path)
	}
	return stillThere(path, a.copy) && stillThere(a.OriginalPath, a.original) && s.aliases.get(path) == a
}
