package tidaldl

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type afterInsert func()

func (afterInsert) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (f afterInsert) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.CommandTag.Insert() {
		f()
	}
}

func TestAdoptKeepsFirstListenerWriteDuringStatsMove(t *testing.T) {
	pool := testPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tid := "late" + uuid.NewString()[:8]
	pl, rows := optedInPlaylist(t, pool, tid)
	remote, local := rows[0], uuid.New()
	var listener uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT owner_id FROM playlists WHERE id = $1`, pl).Scan(&listener); err != nil {
		t.Fatal(err)
	}
	root, path := libraryFile(t)
	if _, err := pool.Exec(ctx, `INSERT INTO tracks(id, title, duration_ms, file_path, file_size, format, audio_sha256)
		VALUES($1, 'Local', 1000, $2, 5, 'flac', $3)`, local, path, local[:]); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM tracks WHERE id = $1`, local) })
	w := testWorker(t, pool, root, &fakeSource{})
	if err := w.Library.RecordPlay(ctx, listener, local, 1); err != nil {
		t.Fatal(err)
	}
	if err := w.Store.RecordSaved(ctx, tid, local, StatusExisting, path, "Local", ""); err != nil {
		t.Fatal(err)
	}

	// With the mapping already saved, Adopt's only INSERT is the stats merge.
	// Commit the listener's first remote writes on a second connection as soon
	// as that statement finishes, before the old separate DELETE could run.
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = afterInsert(func() {
		if err := w.Library.SetFavorite(ctx, listener, remote, true); err != nil {
			t.Fatal(err)
		}
		if err := w.Library.RecordPlay(ctx, listener, remote, 0.5); err != nil {
			t.Fatal(err)
		}
	})
	adopter, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adopter.Close)
	in := Adoption{RowID: remote, LocalID: local, TIDALID: tid}
	if err := NewStore(adopter).Adopt(ctx, in); err != nil {
		t.Fatal(err)
	}

	// Late stats must survive for the next sweep, even if play history
	// already moved. Another sweep must not count the play twice.
	w.sweepRetired(ctx)
	w.sweepRetired(ctx)
	var plays, history int
	var favorite bool
	if err := pool.QueryRow(ctx, `
		SELECT play_count, favorited AND favorited_at IS NOT NULL,
		       (SELECT COUNT(*) FROM play_history WHERE user_id = $1 AND track_id = $2)
		FROM user_track_stats WHERE user_id = $1 AND track_id = $2`, listener, local).
		Scan(&plays, &favorite, &history); err != nil {
		t.Fatal(err)
	}
	if plays != 2 || !favorite || history != 2 {
		t.Fatalf("local plays = %d, favorite = %v, history = %d; want 2, true, 2", plays, favorite, history)
	}
}
