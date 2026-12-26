package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/library"
)

// emptyDatabase creates a database for one test and returns its URL.
func emptyDatabase(t testing.TB, ctx context.Context) string {
	t.Helper()
	base := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })
	name := "lumen_migration_" + uuid.NewString()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanupCtx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop migration test database: %v", err)
		}
	})
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	target.Path, target.RawPath = "/"+name, ""
	return target.String()
}

func TestConcurrentMigrateBuildsIndexesWithoutDeadlocks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	migrationURL := emptyDatabase(t, ctx)
	const starters = 8
	start, results := make(chan struct{}), make(chan error, starters)
	for range starters {
		go func() {
			<-start
			results <- Migrate(migrationURL)
		}()
	}
	close(start)
	for range starters {
		select {
		case err := <-results:
			if err != nil {
				t.Errorf("concurrent migration: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("concurrent migrations did not finish: ", ctx.Err())
		}
	}
	conn, err := pgx.Connect(ctx, migrationURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	indexes := []string{
		"track_artists_artist_track_idx", "tracks_visible_recent_idx",
		"tracks_visible_title_idx", "tracks_visible_duration_idx", "user_track_stats_recent_idx",
		"tracks_file_path_idx", "track_aliases_file_path_idx", "ingest_errors_file_path_idx",
		"filen_downloads_track_idx", "artistgrid_downloads_track_idx",
		"user_track_stats_favorite_order_idx", "tracks_import_title_idx", "tracks_import_isrc_idx",
	}
	var valid int
	if err := conn.QueryRow(ctx, `
		SELECT COUNT(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indisvalid AND c.relname = ANY($1::text[])`, indexes).Scan(&valid); err != nil || valid != len(indexes) {
		t.Fatalf("valid concurrent indexes = %d, want %d: %v", valid, len(indexes), err)
	}
}

// A path can have 4,095 bytes, more than a B-tree entry holds. One already in
// the library mustn't stop the migrations (the server would exit at every
// start), and new ones must still go in and be found by file and by folder.
func TestMigrationsTakePathsOfAnyLength(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	migrationURL := emptyDatabase(t, ctx)
	src, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, "pgx5"+migrationURL[strings.Index(migrationURL, "://"):])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	const beforePathIndexes = 40
	if err := m.Migrate(beforePathIndexes); err != nil {
		t.Fatal(err)
	}
	pool, err := Open(ctx, migrationURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	lib := library.NewStore(pool)

	// Random, so Postgres can't compress it, in folders a file system allows.
	longPath := func() string {
		p := "/music"
		for len(p) < 3900 {
			name := make([]byte, 150)
			rand.Read(name)
			p += "/" + base64.RawURLEncoding.EncodeToString(name)
		}
		return p[:3900] + ".mp3"
	}
	add := func(path string) {
		t.Helper()
		sha := sha256.Sum256([]byte(path))
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, _, _, err := library.InsertTrack(ctx, tx, library.TrackInsert{
				Title: "Long path", DurationMS: 1000, FilePath: path, FileSize: 1, Format: "mp3", AudioSHA256: sha[:],
			})
			return err
		}); err != nil {
			t.Fatalf("add a track with a path of %d bytes: %v", len(path), err)
		}
		if err := lib.RecordIngestError(ctx, path, "broken"); err != nil {
			t.Fatalf("record an error for a path of %d bytes: %v", len(path), err)
		}
	}
	before := []string{longPath(), longPath()}
	for _, path := range before {
		add(path)
	}
	if err := Migrate(migrationURL); err != nil {
		t.Fatalf("migrate with long paths in the library: %v", err)
	}
	after := []string{longPath(), longPath()}
	for _, path := range after {
		add(path)
	}
	for _, path := range slices.Concat(before, after) {
		if inUse, err := lib.FilePathInUse(ctx, path); err != nil || !inUse {
			t.Fatalf("long path in use = %v, %v", inUse, err)
		}
		if inUse, err := lib.FilePathInUse(ctx, path[:len(path)-1]); err != nil || inUse {
			t.Fatalf("a path one byte shorter in use = %v, %v", inUse, err)
		}
	}
	for _, paths := range [][]string{before, after} {
		if err := lib.HardDeleteByPath(ctx, paths[0]); err != nil {
			t.Fatal(err)
		}
		folder := paths[1][:strings.LastIndex(paths[1], "/")+1]
		if n, err := lib.SoftDeleteTracksUnderPath(ctx, folder); err != nil || n != 1 {
			t.Fatalf("soft-deleted %d tracks under a long folder, %v; want 1", n, err)
		}
	}
	var tracks, live, failures int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COUNT(*) FILTER (WHERE deleted_at IS NULL), (SELECT COUNT(*) FROM ingest_errors)
		FROM tracks`).Scan(&tracks, &live, &failures); err != nil || tracks != 2 || live != 0 || failures != 2 {
		t.Fatalf("left %d tracks, %d live, %d errors, %v; want 2, 0, 2", tracks, live, failures, err)
	}
}

// pool_max_conns belongs to the pool: the migration connections used to pass
// it on to Postgres, which refused them, so the server never started.
func TestPoolSettingsInURL(t *testing.T) {
	const plain = "postgres://u:p%40ss@h:5432/d?sslmode=disable"
	if got := withoutPoolParams(plain); got != plain {
		t.Errorf("a URL without pool settings became %q", got)
	}
	if got := withoutPoolParams("postgres://u:p%40ss@h:5432/d?pool_max_conns=9&sslmode=disable&pool_min_conns=1"); got != plain {
		t.Errorf("without pool settings = %q, want %q", got, plain)
	}
	if got := withoutPoolParams("postgres://h/d?pool_max_conns=9"); got != "postgres://h/d" {
		t.Errorf("with only a pool setting = %q", got)
	}
	// Dropping a parameter that can't be read would migrate a database other
	// than the one the app then fails to open.
	for _, odd := range []string{"postgres://h/d?dbname=music%zz", "postgres://h/d?dbname=a;b"} {
		if got := withoutPoolParams(odd + "&pool_max_conns=9"); got != odd {
			t.Errorf("without pool settings = %q, want %q", got, odd)
		}
	}

	base := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	malformed := *target
	malformed.RawQuery += "&dbname=music%zz&pool_max_conns=7"
	if err := Migrate(malformed.String()); err == nil {
		t.Error("migrated with a malformed URL")
	}
	q := target.Query()
	q.Set("pool_max_conns", "7")
	target.RawQuery = q.Encode()
	if err := Migrate(target.String()); err != nil {
		t.Fatal(err)
	}
	pool, err := Open(context.Background(), target.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if n := pool.Config().MaxConns; n != 7 {
		t.Errorf("pool size = %d, want 7", n)
	}
}
