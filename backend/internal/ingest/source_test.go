package ingest

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
)

func dbService(t *testing.T, ctx context.Context) (*Service, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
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
	return svc, pool
}

// What a rescan read ahead is dropped when the file is another one by the
// time it is ingested, or gone.
func TestStaleReadAheadIsDropped(t *testing.T) {
	ctx := context.Background()
	svc, pool := dbService(t, ctx)
	root := svc.MusicRoot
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
	if got := title(svc.ingestFile(ctx, kept, nil, false, src)); got != "read ahead" {
		t.Fatalf("unchanged file was read again: %q", got)
	}

	replaced := filepath.Join(root, "replaced.wav")
	src = read(replaced)
	if err := os.WriteFile(replaced, []byte(strings.Repeat(uuid.NewString(), 11)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := title(svc.ingestFile(ctx, replaced, nil, false, src)); got != "replaced" {
		t.Fatalf("replaced file kept what was read before: %q", got)
	}

	// The same, but looking untouched.
	hidden := filepath.Join(root, "hidden.wav")
	src = read(hidden)
	if err := os.WriteFile(hidden, []byte(strings.Repeat(uuid.NewString(), 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(hidden, time.Time{}, src.stat.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got := title(svc.ingestFile(ctx, hidden, nil, false, src)); got != "hidden" && runtime.GOOS == "linux" {
		t.Fatalf("overwritten file kept what was read before: %q", got)
	}

	removed := filepath.Join(root, "removed.wav")
	src = read(removed)
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}
	if out := svc.ingestFile(ctx, removed, nil, false, src); !out.Skipped || out.Err != nil {
		t.Fatalf("removed file = %+v", out)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM tracks WHERE file_path=$1`, removed).Scan(&n); err != nil || n != 0 {
		t.Fatalf("removed file left %d tracks, %v", n, err)
	}
}

// Where a file system keeps no change times, nothing shows that a queued file
// was overwritten. It must still not be taken for a copy of a track that it no
// longer is, as that deletes a file.
func TestDuplicateIsReadAgainBeforeRemoval(t *testing.T) {
	ctx := context.Background()
	svc, pool := dbService(t, ctx)
	var user uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ($1,'x','user') RETURNING id`,
		"reread_"+uuid.NewString()[:8]).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, user) })

	for _, tc := range []struct {
		name  string
		owner *uuid.UUID // of the track the library already has
		tags  []string   // of the queued file
	}{
		{name: "duplicate"},
		{name: "fuller duplicate", tags: []string{"TITLE=Full", "ARTIST=Somebody", "ALBUM=Something"}},
		{name: "promoted upload", owner: &user},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write := func(name, audio string, tags ...string) string {
				t.Helper()
				data, err := os.ReadFile(writeVorbisFLAC(t, tags...))
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(svc.MusicRoot, tc.name, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(data, audio...), 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			audio := uuid.NewString()
			known, queued := write("known.flac", audio), write("queued.flac", audio, tc.tags...)
			if out := svc.IngestFileAs(ctx, known, tc.owner, false); !out.Inserted {
				t.Fatalf("known file = %+v", out)
			}
			stat, err := os.Stat(queued)
			if err != nil {
				t.Fatal(err)
			}
			src := readSource(ctx, queued, stat)
			write("queued.flac", uuid.NewString(), tc.tags...)
			if src.stat, err = os.Stat(queued); err != nil {
				t.Fatal(err)
			}

			if out := svc.ingestFile(ctx, queued, nil, false, src); !out.Inserted || out.Promoted {
				t.Errorf("queued file = %+v", out)
			}
			for _, path := range []string{known, queued} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("file lost: %v", err)
				}
			}
			var tracks int
			if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM tracks WHERE file_path IN ($1,$2)`, known, queued).Scan(&tracks); err != nil || tracks != 2 {
				t.Errorf("%d tracks for two recordings, %v", tracks, err)
			}
		})
	}
}

// A rescan counts the pictures it holds only for files it can ingest, so one
// that fails after its tags were read may not keep its picture.
func TestFailedReadKeepsNoPicture(t *testing.T) {
	path := writeVorbisFLAC(t, "TITLE=Song", "ALBUM=Album")
	if md, err := ParseFile(path); err != nil || md.Album != "Album" {
		t.Fatalf("tags = %+v, %v", md, err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, stat.Size()-int64(len("audio"))); err != nil {
		t.Fatal(err)
	}
	if src := readSource(context.Background(), path, stat); src.err == nil || src.md != nil {
		t.Fatalf("a file without audio = %+v, %v", src.md, src.err)
	}
}
