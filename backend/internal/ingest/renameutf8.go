package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/pathsafe"
)

// A secondary root can be nested inside the managed tree. Even the primary
// root's pre-pass must leave that subtree alone.
func (s *Service) canRename(ctx context.Context, path string) bool {
	if !s.inPrimaryRoot(path) {
		return false
	}
	for _, root := range s.AllRoots(ctx)[1:] {
		if !s.inPrimaryRoot(root) {
			continue
		}
		if in, err := pathsafe.WithinRoot(root, path); err != nil || in {
			return false
		}
	}
	return true
}

// fixInvalidUTF8Path renames any path segments PostgreSQL cannot store
// (invalid UTF-8 or NUL bytes), stripping the offending bytes, and returns
// the resulting path. Only names below the managed root may be repaired.
func (s *Service) fixInvalidUTF8Path(ctx context.Context, path string) string {
	if dbtext.Valid(path) || !s.canRename(ctx, path) {
		return path
	}
	cur := s.MusicRoot
	if filepath.IsAbs(path) {
		cur, _ = filepath.Abs(cur)
	}
	rel, err := filepath.Rel(cur, path)
	if err != nil || rel == "." {
		return path
	}
	segs := strings.Split(rel, string(filepath.Separator))
	for i, seg := range segs {
		from := filepath.Join(cur, seg)
		if dbtext.Valid(seg) {
			cur = from
			continue
		}
		to, err := s.renameInvalid(ctx, from, cur, seg)
		if err != nil {
			return filepath.Join(append([]string{cur}, segs[i:]...)...)
		}
		cur = to
	}
	return cur
}

// renameInvalid renames the entry at from (directory dir, base name name) to
// its cleaned, collision-free variant and clears any stale ingest_errors row
// recorded under the old path.
func (s *Service) renameInvalid(ctx context.Context, from, dir, name string) (string, error) {
	to, err := renameUnique(from, filepath.Join(dir, cleanPathSegment(name)))
	if err != nil {
		s.log().Warn("rename of non-UTF-8 path failed",
			"path", dbtext.Clean(from), "err", err)
		return "", err
	}
	s.log().Info("renamed non-UTF-8 path",
		"from", dbtext.Clean(from), "to", to)
	if s.Library != nil {
		if cerr := s.Library.ClearIngestErrorsForPath(ctx, from); cerr != nil {
			s.log().Warn("clearing ingest errors failed", "path", dbtext.Clean(from), "err", cerr)
		}
	}
	return to, nil
}

// sanitizeTree renames every file and directory under root whose name is not
// storable as PostgreSQL text (invalid UTF-8 or NUL bytes). Run before the
// ingest walk enumerates the tree: when a directory is renamed, the walk
// continues inside the renamed directory immediately, so its contents are
// ingested in the same rescan pass instead of the next one.
func (s *Service) sanitizeTree(ctx context.Context, root string) {
	if !s.inPrimaryRoot(root) {
		return
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if path == root {
			return nil
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), ".") {
			return filepath.SkipDir
		}
		if dbtext.Valid(d.Name()) || !s.canRename(ctx, path) {
			return nil
		}
		to, rerr := s.renameInvalid(ctx, path, filepath.Dir(path), d.Name())
		if rerr != nil {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			// The walker would descend into the now-stale old path; walk the
			// renamed directory ourselves and skip the old one.
			s.sanitizeTree(ctx, to)
			return filepath.SkipDir
		}
		return nil
	})
}

// cleanPathSegment strips bytes PostgreSQL rejects from one path segment,
// falling back to "untitled" when nothing legible remains.
func cleanPathSegment(seg string) string {
	cleaned := strings.ReplaceAll(strings.ToValidUTF8(seg, ""), "\x00", "")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "untitled"
	}
	return cleaned
}

// renameUnique tries the cleaned name, then numbered variants before the
// extension. A watcher callback or rescan can be repairing another path to
// the same name, so the move itself must refuse an occupied destination.
func renameUnique(from, p string) (string, error) {
	ext := filepath.Ext(p)
	stem := strings.TrimSuffix(p, ext)
	for i := 0; i <= 99; i++ {
		cand := p
		if i > 0 {
			cand = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		if err := renameNoReplace(from, cand); err == nil {
			return cand, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", &os.LinkError{Op: "rename", Old: from, New: cand, Err: err}
		}
	}
	return "", fmt.Errorf("no unused sanitized path for %q: %w", p, os.ErrExist)
}
