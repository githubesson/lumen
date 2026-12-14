package integration

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/trackref"
)

// Commit an edit on a separate connection after the membership rows have
// been consumed, before the shelf query can start. No timing assumptions.
type favoriteEditTracer struct {
	readQueryCounter
	afterSelect func()
}

func (tr *favoriteEditTracer) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.Err == nil && data.CommandTag.Select() && tr.afterSelect != nil {
		edit := tr.afterSelect
		tr.afterSelect = nil
		edit()
	}
}

func TestFavoriteSummarySnapshot(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	writer := library.NewStore(pool)
	viewer, other := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	local := redteamTrack(t, ctx, pool, &viewer, nil)
	private := redteamTrack(t, ctx, pool, &other, nil)
	deleted := redteamTrack(t, ctx, pool, nil, nil)
	external := uuid.NewString()
	remote, err := writer.UpsertRemoteTrack(ctx, library.RemoteTrackInput{
		Source: trackref.SourceTIDAL, ExternalID: external, Title: "Remote favorite",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, `DELETE FROM tracks WHERE id=$1`, remote)
	for _, id := range []uuid.UUID{local, private, deleted, remote} {
		if err := writer.SetFavorite(ctx, viewer, id, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE tracks SET deleted_at=NOW() WHERE id=$1`, deleted); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE user_track_stats SET favorited_at=NULL WHERE user_id=$1 AND track_id=$2`, viewer, local); err != nil {
		t.Fatal(err)
	}

	var editErr error
	tracer := &favoriteEditTracer{afterSelect: func() {
		editErr = writer.ClearFavorite(ctx, viewer, remote)
	}}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tracer
	reader, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	store := library.NewStore(reader)
	ids, tracks, err := store.FavoriteSummary(ctx, viewer, "today")
	if err != nil || editErr != nil || tracer.afterSelect != nil {
		t.Fatalf("snapshot: %v, concurrent edit: %v, edit pending: %t", err, editErr, tracer.afterSelect != nil)
	}
	if !slices.Equal(ids, []string{trackref.Remote(trackref.SourceTIDAL, external), trackref.Local(local)}) {
		t.Fatalf("unexpected membership or ordering: %v", ids)
	}
	if len(tracks) != 2 || !slices.ContainsFunc(tracks, func(track library.TrackListItem) bool {
		return track.ID == remote && track.Title == "Remote favorite"
	}) {
		t.Fatalf("shelf observed the concurrent unfavorite: %+v", tracks)
	}

	// Ordinary pagination should see the committed removal without paying
	// for a transaction or additional reads.
	tracer.queries.Store(0)
	page, err := store.ListFavorites(ctx, viewer, 10, 0)
	if err != nil || len(page) != 1 || page[0].ID != local || tracer.queries.Load() != 1 {
		t.Fatalf("favorites after edit: %+v, queries: %d, err: %v", page, tracer.queries.Load(), err)
	}
	ids, tracks, err = store.FavoriteSummary(ctx, other, "today")
	if err != nil || ids == nil || tracks == nil || len(ids)+len(tracks) != 0 {
		t.Fatalf("empty account should return two empty arrays: %#v, %#v, %v", ids, tracks, err)
	}
}
