package integration

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
)

// smallPool opens the test database again with only size connections, so work
// that waits for a second connection while holding one hangs until its
// context ends.
func smallPool(t *testing.T, ctx context.Context, from *pgxpool.Pool, size int32, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	cfg := from.Config()
	cfg.MaxConns, cfg.MinConns = size, 0
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// poolIngest is an ingest service on pool whose rows are removed afterwards
// through db, along with artists and albums named with tag.
func poolIngest(t *testing.T, db, pool *pgxpool.Pool, tag string) (*ingest.Service, string) {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() {
		bg := context.Background()
		db.Exec(bg, `DELETE FROM ingest_errors WHERE starts_with(file_path, $1)`, root)
		db.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path, $1)`, root)
		db.Exec(bg, `DELETE FROM albums WHERE starts_with(title, $1)`, tag)
		db.Exec(bg, `DELETE FROM artists WHERE starts_with(name, $1)`, tag)
	})
	return &ingest.Service{
		DB: pool, Library: library.NewStore(pool), Storage: storage.NewLocal(root), MusicRoot: root,
		Roots:  func(context.Context) []string { return []string{root} },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, root
}

// Six files at once (what the watcher runs) that all fail in the database
// used to hold every connection of a small pool while each waited for one
// more to record its error, stopping the whole server for good.
func TestFailingIngestsLeaveThePoolUsable(t *testing.T) {
	ctx, db := openRedteamDB(t)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool := smallPool(t, ctx, db, 2, failAlbums{})
	tag := "Pool " + uuid.NewString()[:8]
	svc, root := poolIngest(t, db, pool, tag)

	const files, workers = 24, 6
	paths := make(chan string, files)
	for range files {
		path := filepath.Join(root, uuid.NewString()+".flac")
		writeFLAC(t, path, path, "TITLE=T", "ARTIST="+tag, "ALBUM="+tag)
		paths <- path
	}
	close(paths)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for path := range paths {
				if out := svc.IngestFile(ctx, path); out.Err == nil || !strings.Contains(out.Err.Error(), "upsert album") {
					t.Errorf("ingest = %+v, want the album to fail", out)
				}
			}
		})
	}
	wg.Wait()

	var rows, distinct, tracks int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COUNT(DISTINCT file_path),
			(SELECT COUNT(*) FROM tracks WHERE starts_with(file_path, $1))
		FROM ingest_errors WHERE starts_with(file_path, $1)`, root).Scan(&rows, &distinct, &tracks); err != nil {
		t.Fatal(err)
	}
	if rows != files || distinct != files || tracks != 0 {
		t.Errorf("recorded %d errors for %d files and %d tracks, want one error for each of %d files and no track", rows, distinct, tracks, files)
	}
	if n := pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("%d connections still held", n)
	}
}

// failAlbums fails every insert of an album.
type failAlbums struct{}

func (failAlbums) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "INSERT INTO albums") {
		return ctx
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return ctx
}

func (failAlbums) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// failNth fails the nth statement sent after it is set, once.
type failNth struct{ n int }

func (f *failNth) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if f.n--; f.n != 0 {
		return ctx
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return ctx
}

func (*failNth) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Whichever statement of an ingest fails, one connection is enough to give up
// and record why.
func TestIngestNeedsOneConnectionToFail(t *testing.T) {
	ctx, db := openRedteamDB(t)
	tag := "Steps " + uuid.NewString()[:8]
	full := []string{"TITLE=T", "ARTIST=" + tag, "ALBUMARTIST=" + tag + " Band", "ALBUM=" + tag, "ISRC=USRC17607839"}
	for _, tc := range []struct {
		name            string
		first, incoming []string // tags of the file already in the library, if any, and of the failing one
	}{
		{"new track", nil, full},
		{"alias of a fuller track", full, []string{"TITLE=T"}},
		{"replaces a barer track", []string{"TITLE=T"}, full},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			fail := &failNth{}
			pool := smallPool(t, ctx, db, 1, fail)
			svc, root := poolIngest(t, db, pool, tag)
			if tc.first != nil {
				path := filepath.Join(root, "first.flac")
				writeFLAC(t, path, tag+tc.name, tc.first...)
				if out := svc.IngestFile(ctx, path); out.Err != nil {
					t.Fatal(out.Err)
				}
			}
			path := filepath.Join(root, "incoming.flac")
			writeFLAC(t, path, tag+tc.name, tc.incoming...)

			failed := 0
			for ; ; failed++ {
				fail.n = failed + 1
				out := svc.IngestFile(ctx, path)
				if out.Err == nil {
					if out.TrackID == uuid.Nil || out.Inserted != (tc.first == nil) {
						t.Errorf("ingest = %+v", out)
					}
					break
				}
				fail.n = 0
				if ctx.Err() != nil {
					t.Fatalf("hung after statement %d failed: %v", failed+1, out.Err)
				}
				var errs int
				if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM ingest_errors WHERE file_path = $1`, path).Scan(&errs); err != nil || errs != failed+1 {
					t.Fatalf("%d errors recorded after %d failures (last %v), %v", errs, failed+1, out.Err, err)
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("a failed ingest removed its file: %v", err)
				}
			}
			// Begin, commit and the statements every ingest runs between them.
			if failed < 6 {
				t.Errorf("only %d statements were made to fail", failed)
			}
		})
	}
}

// The playable roots can be read from the database too, so looking them up
// while a query's rows are open took a second connection.
func TestAlbumLookupsNeedOneConnection(t *testing.T) {
	ctx, db := openRedteamDB(t)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pool := smallPool(t, ctx, db, 1, nil)
	lib := library.NewStore(pool)
	lookups := 0
	lib.PlayableRoots = func(ctx context.Context) []string {
		if _, err := pool.Exec(ctx, `SELECT path FROM music_roots`); err != nil {
			t.Errorf("reading the roots: %v", err)
		}
		lookups++
		return nil
	}
	if _, err := lib.AlbumTrackKeys(ctx, uuid.New(), uuid.New()); err != nil {
		t.Errorf("AlbumTrackKeys: %v", err)
	}
	if _, err := lib.SavedTIDALCopies(ctx, []string{"1"}, uuid.New()); err != nil {
		t.Errorf("SavedTIDALCopies: %v", err)
	}
	if lookups != 2 {
		t.Errorf("roots were read %d times, want 2", lookups)
	}
}
