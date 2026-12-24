package ingest

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
)

// What a rescan read ahead is dropped when the file is another one by the
// time it is ingested, or gone.
func TestStaleReadAheadIsDropped(t *testing.T) {
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	root := t.TempDir()
	svc := &Service{
		DB: pool, Library: library.NewStore(pool), Storage: storage.NewLocal(root), MusicRoot: root,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM tracks WHERE starts_with(file_path,$1)`, root)
	})
	title := func(out Outcome) string {
		t.Helper()
		var title string
		if out.Err != nil {
			t.Fatal(out.Err)
		}
		if err := pool.QueryRow(ctx, `SELECT title FROM tracks WHERE id=$1`, out.TrackID).Scan(&title); err != nil {
			t.Fatal(err)
		}
		return title
	}
	// Untagged files are titled after their name; the title tells which read
	// was used.
	read := func(path string) *source {
		t.Helper()
		if err := os.WriteFile(path, []byte(strings.Repeat(uuid.NewString(), 10)), 0o600); err != nil {
			t.Fatal(err)
		}
		stat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		src := readSource(ctx, path, stat)
		if src.err != nil {
			t.Fatal(src.err)
		}
		src.md.Title = "read ahead"
		return src
	}

	kept := filepath.Join(root, "kept.wav")
	src := read(kept)
	if got := title(svc.ingestFile(ctx, kept, nil, src)); got != "read ahead" {
		t.Fatalf("unchanged file was read again: %q", got)
	}

	replaced := filepath.Join(root, "replaced.wav")
	src = read(replaced)
	if err := os.WriteFile(replaced, []byte(strings.Repeat(uuid.NewString(), 11)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := title(svc.ingestFile(ctx, replaced, nil, src)); got != "replaced" {
		t.Fatalf("replaced file kept what was read before: %q", got)
	}

	removed := filepath.Join(root, "removed.wav")
	src = read(removed)
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}
	if out := svc.ingestFile(ctx, removed, nil, src); !out.Skipped || out.Err != nil {
		t.Fatalf("removed file = %+v", out)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM tracks WHERE file_path=$1`, removed).Scan(&n); err != nil || n != 0 {
		t.Fatalf("removed file left %d tracks, %v", n, err)
	}
}
