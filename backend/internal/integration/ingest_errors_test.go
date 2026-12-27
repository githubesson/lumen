package integration

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/githubesson/lumen/internal/library"
)

func TestRescanKeepsCurrentErrorForInvalidSecondaryFilename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("invalid UTF-8 filenames cannot exist on Windows")
	}
	m := newMovedLibrary(t)
	m.addSongs(m.extra, "Good", 1)
	bad := filepath.Join(m.extra, "Tr\xffack.flac")
	if err := os.WriteFile(bad, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	for scan := 1; scan <= 3; scan++ {
		p := m.rescan()
		got, total, err := m.lib.ListIngestErrors(m.ctx, m.roots, 10)
		if err != nil || total != 1 || len(got) != 1 || !strings.Contains(got[0].Error, "UTF-8") || p.Pruned.Load() != 0 {
			t.Fatalf("scan %d: errors %+v, pruned %d, err %v", scan, got, p.Pruned.Load(), err)
		}
	}
	m.remove(bad)
	m.rescan()
	if _, total, err := m.lib.ListIngestErrors(m.ctx, m.roots, 10); err != nil || total != 0 {
		t.Fatalf("removed file: %d errors, %v", total, err)
	}
}

func TestListIngestErrorsOnePerFile(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	const root = "/ingest-errors-test"
	const a, b = root + "/a.flac", root + "/b.flac"
	// Outside the listed roots: a removed folder, and a sibling that only
	// shares the root's name as a prefix.
	const gone, sibling = "/ingest-errors-gone/c.flac", root + "-archive/d.flac"
	// Scans skip dot-directories, so this one is never retried; a dot *file*
	// is scanned like any other.
	const inDotDir, dotFile = root + "/.archive/e.flac", root + "/.f.flac"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM ingest_errors WHERE file_path LIKE '/ingest-errors-%'`)
	})

	lib := library.NewStore(pool)
	// Each rescan retries a broken file and records another row.
	for _, rec := range []struct{ path, msg string }{
		{a, "first"},
		{b, "only"},
		{a, "second"},
		{a, "third"},
		{gone, "removed root"},
		{sibling, "sibling"},
		{inDotDir, "dot dir"},
		{dotFile, "dot file"},
	} {
		if err := lib.RecordIngestError(ctx, rec.path, rec.msg); err != nil {
			t.Fatal(err)
		}
	}

	got, total, err := lib.ListIngestErrors(ctx, []string{root}, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d rows, want one per scanned file under the root: %+v", len(got), got)
	}
	// Newest first: the dot file was recorded last, and a's latest failure
	// after b's.
	if got[0].FilePath != dotFile {
		t.Errorf("first = %+v, want the dot file", got[0])
	}
	if got[1].FilePath != a || got[1].Error != "third" || got[1].Attempts != 3 {
		t.Errorf("second = %+v, want a's latest error with 3 attempts", got[1])
	}
	if got[2].FilePath != b || got[2].Attempts != 1 {
		t.Errorf("third = %+v, want b with 1 attempt", got[2])
	}
	if total != 3 {
		t.Errorf("total = %d, want the 3 scanned files under the root", total)
	}

	if _, total, err := lib.ListIngestErrors(ctx, []string{root + "/"}, 1); err != nil || total != 3 {
		t.Errorf("limited total = %d, %v; want the full count", total, err)
	}
	if got, total, err := lib.ListIngestErrors(ctx, nil, 10); err != nil || len(got) != 0 || total != 0 {
		t.Errorf("no roots = %+v (total %d), %v; want nothing", got, total, err)
	}
}
