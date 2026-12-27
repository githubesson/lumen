//go:build linux || darwin

package ingest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRenameOnMountWithoutExclusiveFlag(t *testing.T) {
	root := t.TempDir()
	from, to := filepath.Join(root, "bad"), filepath.Join(root, "clean")
	if err := os.WriteFile(from, []byte("song"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := finishRename(from, to, unix.EACCES); err != unix.EACCES {
		t.Fatalf("unexpected fallback on permission error: %v", err)
	}
	if err := os.WriteFile(to, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := finishRename(from, to, unix.EINVAL); !errors.Is(err, os.ErrExist) {
		t.Fatalf("occupied destination: %v", err)
	}
	if got, err := os.ReadFile(to); err != nil || string(got) != "other" {
		t.Fatalf("overwrote destination: %q, %v", got, err)
	}
	to += " (1)"
	if err := finishRename(from, to, unix.EOPNOTSUPP); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(to); err != nil || string(got) != "song" {
		t.Fatalf("missing recording: %q, %v", got, err)
	}
	if _, err := os.Lstat(from); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old path still present: %v", err)
	}
	// A previous attempt linked the file but exited before unlinking it.
	if err := os.Link(to, from); err != nil {
		t.Fatal(err)
	}
	if err := finishRename(from, to, unix.ENOSYS); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(from); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted rename left both paths: %v", err)
	}
}

func TestDirectoryRenameOnMountWithoutExclusiveFlag(t *testing.T) {
	root := t.TempDir()
	from, to := filepath.Join(root, "bad"), filepath.Join(root, "clean")
	for _, p := range []string{from, to} {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(from, "track"), []byte("song"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := finishRename(from, to, unix.EINVAL); !errors.Is(err, os.ErrExist) {
		t.Fatalf("occupied empty directory: %v", err)
	}
	if err := finishRename(from, to+" (1)", unix.EINVAL); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(to+" (1)", "track")); err != nil || string(got) != "song" {
		t.Fatalf("missing recording: %q, %v", got, err)
	}
}
