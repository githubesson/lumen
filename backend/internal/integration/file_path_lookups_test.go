package integration

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
)

// Finding tracks by file and deleting them reads only the rows involved. The
// watcher does it once per removed file and an account delete once per upload,
// so a single full scan in there multiplies by the size of the folder.
func TestFilePathLookupsNeverScanTheLibrary(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	root := "/lookups-" + uuid.NewString() + "/"
	filenPin, gridPin := uuid.New(), uuid.New()
	t.Cleanup(func() {
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path, $1)`, root)
		pool.Exec(bg, `DELETE FROM ingest_errors WHERE starts_with(file_path, $1)`, root)
		pool.Exec(bg, `DELETE FROM filen_share_pins WHERE id = $1`, filenPin)
		pool.Exec(bg, `DELETE FROM artistgrid_tracker_pins WHERE id = $1`, gridPin)
	})
	// Enough rows that a scan costs the planner more than the indexes do.
	const files = 4000
	path := func(i int) string { return fmt.Sprintf("%sd%d/%d.mp3", root, i/10, i) }
	exec(`INSERT INTO tracks(title, duration_ms, file_path, file_size, format, audio_sha256)
		SELECT 'Lookup', 1000, $1 || 'd' || i/10 || '/' || i || '.mp3', 1, 'mp3', sha256(convert_to($1 || i, 'UTF8'))
		FROM generate_series(0, $2::int - 1) i`, root, files)
	exec(`INSERT INTO track_aliases(track_id, file_path)
		SELECT id, file_path || '.copy' FROM tracks WHERE starts_with(file_path, $1)`, root)
	exec(`INSERT INTO ingest_errors(file_path, error)
		SELECT $1 || 'broken/' || i, 'broken' FROM generate_series(1, $2::int) i`, root, files)
	exec(`INSERT INTO filen_share_pins(id, root_path, share_url) VALUES ($1, $2, 'https://example.invalid')`, filenPin, root)
	exec(`INSERT INTO filen_downloads(pin_id, source_path, status, track_id)
		SELECT $1, file_path, 'downloaded', id FROM tracks WHERE starts_with(file_path, $2)`, filenPin, root)
	exec(`INSERT INTO artistgrid_tracker_pins(id, root_path, tracker_id) VALUES ($1, $2, 'lookups')`, gridPin, root)
	exec(`INSERT INTO artistgrid_downloads(pin_id, source_url, status, track_id)
		SELECT $1, file_path, 'downloaded', id FROM tracks WHERE starts_with(file_path, $2)`, gridPin, root)
	// Repeated runs delete the fixtures. Vacuum can then shrink the heap
	// but leave the path index large enough to favor a scan even for a
	// selective folder lookup. Cost this fixture with a fresh index.
	exec(`REINDEX INDEX tracks_file_path_idx`)
	exec(`ANALYZE tracks, track_aliases, ingest_errors, filen_downloads, artistgrid_downloads`)

	// One connection, so its statistics can be flushed. Generic plans, which
	// Postgres may settle on for a statement it has run a few times: they
	// can't look at the path, so a lookup they index is indexed always.
	cfg := pool.Config().Copy()
	cfg.MaxConns = 1
	cfg.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_generic_plan"
	own, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(own.Close)
	lib := library.NewStore(own)
	scans := func() map[string]int64 {
		t.Helper()
		if _, err := own.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		rows, err := pool.Query(ctx, `
			SELECT relname, seq_scan FROM pg_stat_user_tables
			WHERE relname IN ('tracks', 'track_aliases', 'ingest_errors', 'filen_downloads', 'artistgrid_downloads')`)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int64{}
		var table string
		var n int64
		if _, err := pgx.ForEachRow(rows, []any{&table, &n}, func() error { out[table] = n; return nil }); err != nil {
			t.Fatal(err)
		}
		if len(out) != 5 {
			t.Fatalf("statistics for %d tables, want 5", len(out))
		}
		return out
	}

	// A watcher burst should probe the file path index even for a list of
	// folders. Count only scans of tracks here: for a folder, the planner
	// can reasonably join the matching tracks to a scan of track_aliases.
	checkLookup := func(name string, want int, lookup func(i int) (int, error)) {
		t.Helper()
		before := scans()["tracks"]
		for i := range 8 {
			if got, err := lookup(i * 10); err != nil || got != want {
				t.Fatalf("%s: got %d rows, %v, want %d", name, got, err, want)
			}
		}
		if n := scans()["tracks"] - before; n != 0 {
			t.Errorf("%s: %d full scans of tracks in 8 runs, want none", name, n)
		}
	}
	folder := func(i int) string { return fmt.Sprintf("%sd%d/", root, i/10) }
	checkLookup("OtherCopies: files", 2, func(i int) (int, error) {
		rows, err := lib.OtherCopies(ctx, []string{path(i), path(i + 1)}, nil)
		return len(rows), err
	})
	checkLookup("OtherCopies: folders", 20, func(i int) (int, error) {
		rows, err := lib.OtherCopies(ctx, nil, []string{folder(i), folder(i + 10)})
		return len(rows), err
	})
	checkLookup("TrackFilesAt: files", 2, func(i int) (int, error) {
		rows, err := lib.TrackFilesAt(ctx, []string{path(i), path(i + 1)}, nil)
		return len(rows), err
	})
	checkLookup("TrackFilesAt: files and folders", 11, func(i int) (int, error) {
		rows, err := lib.TrackFilesAt(ctx, []string{path(i), path(i + 10)}, []string{folder(i)})
		return len(rows), err
	})

	next := 0 // each run takes a folder of its own
	for _, op := range []struct {
		name string
		run  func(i int) error
	}{
		{"watcher: a file goes", func(i int) error {
			if err := lib.SoftDeleteByPath(ctx, path(i)); err != nil {
				return err
			}
			_, err := lib.SoftDeleteTracksUnderPath(ctx, path(i)+"/")
			return err
		}},
		{"watcher: a folder goes", func(i int) error {
			n, err := lib.SoftDeleteTracksUnderPath(ctx, folder(i))
			if err == nil && n != 10 {
				err = fmt.Errorf("soft-deleted %d tracks, want 10", n)
			}
			return err
		}},
		{"rescan: prune a missing file", func(i int) error { return lib.HardDeleteByPath(ctx, path(i)) }},
		{"ingest: clear a file's errors", func(i int) error { return lib.ClearIngestErrorsForPath(ctx, path(i)) }},
		{"admin: delete a track", func(i int) error {
			var id uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM tracks WHERE file_path = $1`, path(i)).Scan(&id); err != nil {
				return err
			}
			_, err := lib.DeleteGlobalTrack(ctx, id)
			return err
		}},
		{"account delete: is an upload in use", func(i int) error {
			for p, want := range map[string]bool{path(i): true, path(i) + ".copy": true, path(i) + ".none": false} {
				if got, err := lib.FilePathInUse(ctx, p); err != nil || got != want {
					return fmt.Errorf("%s in use = %v, %v; want %v", p, got, err, want)
				}
			}
			return nil
		}},
	} {
		before := scans()
		for range 8 {
			if err := op.run(next); err != nil {
				t.Fatalf("%s: %v", op.name, err)
			}
			next += 10
		}
		for table, n := range scans() {
			if n != before[table] {
				t.Errorf("%s: %d full scans of %s in 8 runs, want none", op.name, n-before[table], table)
			}
		}
	}
}

// Deleting any track of a linked group waits for a lock on any other: the
// whole group is locked first, the soft-deleted tracks included. Tracks
// outside the group aren't.
func TestDeletesLockTheWholeLinkedGroup(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	lib := library.NewStore(pool)
	var ids [5]uuid.UUID
	var paths [5]string
	for i := range ids {
		ids[i] = redteamTrack(t, ctx, pool, nil, nil)
		if err := pool.QueryRow(ctx, `SELECT file_path FROM tracks WHERE id = $1`, ids[i]).Scan(&paths[i]); err != nil {
			t.Fatal(err)
		}
	}
	const shown, hidden, other, gone, outside = 0, 1, 2, 3, 4
	for _, i := range []int{hidden, other, gone} {
		if s, err := lib.LinkTracks(ctx, ids[shown], ids[i]); err != nil || s != ids[shown] {
			t.Fatalf("link = %v, %v", s, err)
		}
	}
	if err := lib.SoftDeleteByPath(ctx, paths[gone]); err != nil {
		t.Fatal(err)
	}

	cfg := pool.Config().Copy()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "100ms"
	impatient, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(impatient.Close)
	waiting := library.NewStore(impatient)
	for _, target := range []int{shown, hidden, gone} {
		for held := range ids {
			if held == target || held == outside {
				continue
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `SELECT 1 FROM tracks WHERE id = $1 FOR NO KEY UPDATE`, ids[held]); err != nil {
				tx.Rollback(ctx) // or closing the pool waits for it
				t.Fatal(err)
			}
			err = waiting.HardDeleteByPath(ctx, paths[target])
			tx.Rollback(ctx)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" { // lock_not_available
				t.Errorf("deleting track %d while track %d is locked = %v, want a lock timeout", target, held, err)
			}
		}
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tracks WHERE id = $1 FOR NO KEY UPDATE`, ids[outside]); err != nil {
		t.Fatal(err)
	}
	if err := waiting.HardDeleteByPath(ctx, paths[hidden]); err != nil {
		t.Fatalf("deleting a track while one outside its group is locked = %v", err)
	}
}
