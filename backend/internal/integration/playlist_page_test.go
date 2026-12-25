package integration

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/playlists"
)

type lastQuery struct{ pgx.TraceQueryStartData }

func (q *lastQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	q.TraceQueryStartData = data
	return ctx
}

func (*lastQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Every page is the matching part of the whole list, whatever the viewer
// can't see, and a late page looks up artists only for its own rows.
func TestPlaylistTrackPages(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	owner, viewer := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	query := &lastQuery{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = query
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)

	shared, own, theirs := redteamTrack(t, ctx, pool, nil, nil), redteamTrack(t, ctx, pool, &owner, nil), redteamTrack(t, ctx, pool, &viewer, nil)
	deleted := redteamTrack(t, ctx, pool, nil, nil)
	var entries []uuid.UUID
	for range 15 {
		entries = append(entries, own, shared, deleted, theirs, shared)
	}
	pls := playlists.NewStore(traced)
	p, err := pls.CreateWithTracks(ctx, owner, "Pages", entries)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM playlists WHERE id = $1`, p.ID) })
	mustExec(t, pool, `UPDATE tracks SET deleted_at = now() WHERE id = $1`, deleted)
	// Positions can have gaps, also at the start.
	mustExec(t, pool, `DELETE FROM playlist_tracks WHERE playlist_id = $1 AND position IN (0, 1, 31, 32, 33)`, p.ID)

	const limit = 4
	for _, user := range []uuid.UUID{owner, viewer} {
		all, _, err := pls.TracksWithQueue(ctx, p.ID, user)
		if err != nil {
			t.Fatal(err)
		}
		if len(all) < 40 || all[0].Position == 0 {
			t.Fatalf("%d entries from position %d", len(all), all[0].Position)
		}
		for offset := 0; offset <= len(all)+1; offset++ {
			page, err := pls.TrackPage(ctx, p.ID, user, limit, offset)
			if err != nil {
				t.Fatal(err)
			}
			want := all[min(offset, len(all)):min(offset+limit, len(all))]
			if !slices.EqualFunc(page, want, func(a, b playlists.TrackDetail) bool {
				return a.Position == b.Position && a.TrackID == b.TrackID && a.Title == b.Title
			}) {
				t.Fatalf("offset %d: %+v, want %+v", offset, page, want)
			}
		}
	}

	if _, err := pls.TrackPage(ctx, p.ID, owner, limit, 30); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query.SQL, query.Args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	type node struct {
		Relation string  `json:"Relation Name"`
		Loops    float64 `json:"Actual Loops"`
		Plans    []node
	}
	var plan []struct{ Plan node }
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	lookups := 0.0
	var walk func(node)
	walk = func(n node) {
		if n.Relation == "track_artists" {
			lookups += n.Loops
		}
		for _, child := range n.Plans {
			walk(child)
		}
	}
	walk(plan[0].Plan)
	if lookups == 0 || lookups > limit {
		t.Fatalf("looked up artists %v times for %d rows: %s", lookups, limit, raw)
	}
}
