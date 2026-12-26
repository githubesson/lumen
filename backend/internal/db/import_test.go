package db

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
)

// Each library gets fresh indexes and statistics, with no other test's rows.
func importLibrary(t testing.TB, tracks, titles int, withCodes bool) *pgxpool.Pool {
	t.Helper()
	ctx := t.Context()
	url := emptyDatabase(t, ctx)
	if err := Migrate(url); err != nil {
		t.Fatal(err)
	}
	pool, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `
		INSERT INTO tracks (id, title, duration_ms, file_path, file_size, format, audio_sha256, isrc)
		SELECT md5('track' || i)::uuid, 'Live, Vol. ' || (1 + (i-1) % $2) || ' (Remaster)',
		       180000, '/music/' || i || '.flac', 30000000, 'flac', sha256(i::text::bytea),
		       CASE WHEN $3 THEN 'USQAA' || lpad(i::text, 7, '0') END
		FROM generate_series(1, $1::int) i`, tracks, titles, withCodes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO artists (name) VALUES ('Recital');
		INSERT INTO track_artists (track_id, artist_id) SELECT t.id, a.id FROM tracks t CROSS JOIN artists a;
		ANALYZE tracks, track_artists, artists`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// At and above the limit, IDs must come from the complete set of visible
// matches. Neither probe order nor matching both keys can change the cutoff.
func TestImportCandidateLimit(t *testing.T) {
	ctx := t.Context()
	pool := importLibrary(t, 20000, 1, true)
	lib := library.NewStore(pool)
	viewer := uuid.New()
	check := func() {
		t.Helper()
		got, err := lib.ImportCandidates(ctx, viewer,
			[]string{"Live Vol 1 Remaster", "LIVE-VOL-1-REMASTER"},
			[]string{"USQAA0000001", "USQAA0000001"})
		if err != nil {
			t.Fatal(err)
		}
		var want []uuid.UUID
		if err := pool.QueryRow(ctx, `
			SELECT ARRAY(SELECT id FROM tracks WHERE library_visible ORDER BY id LIMIT 20000)`).
			Scan(&want); err != nil {
			t.Fatal(err)
		}
		if len(got) != 20000 || len(want) != 20000 {
			t.Fatalf("got %d candidates, %d expected IDs", len(got), len(want))
		}
		for i, c := range got {
			if c.ID != want[i] {
				t.Fatalf("candidate %d = %s, want %s", i, c.ID, want[i])
			}
		}
	}
	check()
	// Insert an early ID which matches only by code, and an even earlier
	// hidden track. The new match takes the place of the previous last ID.
	if _, err := pool.Exec(ctx, `
		INSERT INTO tracks (id, title, duration_ms, file_path, file_size, format, audio_sha256, isrc, library_visible)
		SELECT id::uuid, 'Other title', 180000, '/extra/' || id, 1, 'flac',
		       sha256(id::bytea), 'usqaa0000001', visible
		FROM (VALUES ('00000000-0000-0000-0000-000000000001', false),
		             ('00000000-0000-0000-0000-000000000002', true)) extra(id, visible)`); err != nil {
		t.Fatal(err)
	}
	check()
}

// Measure the ordinary indexed path, a page exactly at the limit (including
// tracks found by both keys), and many more matches than fit on the page.
func BenchmarkImportCandidates(b *testing.B) {
	for _, tc := range []struct {
		tracks, titles int
		codes          bool
	}{
		{1000, 1000, true},
		{100000, 100000, true},
		{100000, 5000, true},
		{100000, 500, false},
	} {
		b.Run(fmt.Sprintf("tracks=%d/titles=%d", tc.tracks, tc.titles), func(b *testing.B) {
			lib := library.NewStore(importLibrary(b, tc.tracks, tc.titles, tc.codes))
			viewer := uuid.New()
			for _, n := range []int{100, 1000} {
				b.Run(fmt.Sprintf("songs=%d", n), func(b *testing.B) {
					var titles, codes []string
					for i := 1; i <= n; i++ {
						titles = append(titles, fmt.Sprintf("Live Vol %d Remaster", i))
						if tc.codes {
							codes = append(codes, fmt.Sprintf("USQAA%07d", i))
						}
					}
					want := min(20000, n*(tc.tracks/tc.titles))
					for b.Loop() {
						got, err := lib.ImportCandidates(b.Context(), viewer, titles, codes)
						if err != nil || len(got) != want {
							b.Fatalf("got %d, want %d: %v", len(got), want, err)
						}
					}
				})
			}
		})
	}
}
