package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRescanReportsUnusableRoots(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "regular")
	if err := os.WriteFile(file, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(root, "missing")} {
		p := &RescanProgress{}
		s := &Service{MusicRoot: path}
		err := s.Rescan(t.Context(), p)
		if err == nil || !p.Done.Load() || p.FailureMessage() != err.Error() {
			t.Errorf("%s returned %v, done %v, failure %q", path, err, p.Done.Load(), p.FailureMessage())
		}
	}
	// A usable empty directory can finish even with an optional drive away.
	s := &Service{MusicRoot: root, Roots: func(context.Context) []string { return []string{root, filepath.Join(root, "offline")} }}
	p := &RescanProgress{}
	if err := s.Rescan(t.Context(), p); err != nil || !p.Done.Load() || p.Errored.Load() == 0 {
		t.Fatalf("partial scan returned %v, done %v, errors %d", err, p.Done.Load(), p.Errored.Load())
	}
}

func TestRescanReportsReadFailure(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may read everything")
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	p := &RescanProgress{}
	s := &Service{MusicRoot: root}
	if err := s.Rescan(t.Context(), p); !errors.Is(err, os.ErrPermission) || !p.Done.Load() || p.FailureMessage() == "" {
		t.Fatalf("unreadable root returned %v, done %v, failure %q", err, p.Done.Load(), p.FailureMessage())
	}
}

func TestRescanReportsCanceledEmptyWalk(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := &Service{MusicRoot: t.TempDir()}
	p := &RescanProgress{}
	if err := s.Rescan(ctx, p); !errors.Is(err, context.Canceled) || !p.Done.Load() || p.FailureMessage() == "" {
		t.Fatalf("canceled scan returned %v, done %v, failure %q", err, p.Done.Load(), p.FailureMessage())
	}
}

func TestRescanReportsInterruptedPrune(t *testing.T) {
	l := newCatchUpLibrary(t)
	l.write("still.flac", "still")
	path := l.write("missing.flac", "missing")
	l.rescan()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The first roots lookup starts the walk. The second looks for copies
	// of the missing file during the final prune.
	calls := 0
	l.svc.Roots = func(context.Context) []string {
		calls++
		if calls == 2 {
			cancel()
		}
		return []string{l.root}
	}
	p := &RescanProgress{}
	if err := l.svc.Rescan(ctx, p); !errors.Is(err, context.Canceled) || !p.Done.Load() || p.FailureMessage() == "" {
		t.Fatalf("interrupted prune returned %v, done %v, failure %q", err, p.Done.Load(), p.FailureMessage())
	}
}
