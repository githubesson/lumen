package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
)

func TestUpdateAlbumDuringDeletion(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	lib := library.NewStore(pool)
	album := redteamAlbum(t, ctx, pool, "", nil)
	if err := lib.UpdateAlbum(ctx, album, library.AlbumPatch{}); err != nil {
		t.Fatal(err)
	}
	// The preflight query can still see the album until the delete commits.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "DELETE FROM albums WHERE id=$1", album); err != nil {
		t.Fatal(err)
	}
	edited := make(chan error, 1)
	go func() {
		title := "New title"
		edited <- lib.UpdateAlbum(ctx, album, library.AlbumPatch{Title: &title})
	}()
	if err := waitUntilBlocking(pool, tx.Conn()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-edited; !errors.Is(err, library.ErrNotFound) {
		t.Errorf("edit returned %v, want ErrNotFound", err)
	}
	if err := lib.UpdateAlbum(ctx, album, library.AlbumPatch{}); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("empty patch returned %v, want ErrNotFound", err)
	}
}

type beforeAlbumCommit func(*pgx.Conn)

func (hook beforeAlbumCommit) TraceQueryStart(ctx context.Context, conn *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(q.SQL, "commit") {
		hook(conn)
	}
	return ctx
}

func (beforeAlbumCommit) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestConcurrentFirstTIDALAlbumSavesMergeTracks(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	lib := library.NewStore(pool)
	id := uuid.NewString()
	t.Cleanup(func() { pool.Exec(ctx, "DELETE FROM tidal_albums WHERE tidal_id=$1", id) })
	first := tidal.Album{ID: id, Title: "Record", ReleaseDate: "2020-03-01", ReleaseYear: 2020, Copyright: "Label", Tracks: []tidal.Track{
		{ID: "1", Title: "Original", ISRC: "keep", TrackNo: 1},
		{ID: "2", Title: "Dropped", TrackNo: 2},
	}}
	later := tidal.Album{ID: id, Tracks: []tidal.Track{{ID: "1", Title: "Renamed"}}}
	// Start the second save while the first row is still invisible. Its
	// write must wait for the first transaction and merge the committed row.
	var saved chan error
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = beforeAlbumCommit(func(conn *pgx.Conn) {
		saved = make(chan error, 1)
		go func() { saved <- lib.SaveTIDALAlbum(ctx, later) }()
		if err := waitUntilBlocking(pool, conn); err != nil {
			t.Error(err)
		}
	})
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	if err := library.NewStore(traced).SaveTIDALAlbum(ctx, first); err != nil {
		t.Fatal(err)
	}
	if saved == nil {
		t.Fatal("the first write did not trigger a concurrent save")
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	got, _, err := lib.TIDALAlbum(ctx, id)
	if err != nil || got.Title != first.Title || got.ReleaseDate != first.ReleaseDate || got.Copyright != first.Copyright ||
		len(got.Tracks) != 2 || got.Tracks[0].Title != "Renamed" ||
		got.Tracks[0].ISRC != "keep" || got.Tracks[1].ID != "2" || !got.Tracks[1].Removed {
		t.Fatalf("merged release = %+v, %v", got, err)
	}
}
