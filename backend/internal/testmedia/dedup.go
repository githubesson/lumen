package testmedia

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/pinscan"
)

type DedupCase struct {
	SourceURL   string
	Original    string
	Status      string
	TrackID     *uuid.UUID
	WantPresent bool
}

// RunDedupCases sets up files and a possible canonical track, then
// checks that scanning the download left the canonical tags intact.
func RunDedupCases(t *testing.T, ctx context.Context, pool *pgxpool.Pool, scan func(*testing.T, DedupCase)) {
	t.Helper()
	for _, tc := range []struct {
		name      string
		status    string
		canonical string
		deleted   bool
		linked    bool
		original  bool
		want      bool
	}{
		{"downloaded duplicate", pinscan.StatusDownloaded, "audio", false, true, false, true},
		{"existing duplicate", pinscan.StatusExisting, "audio", false, true, false, true},
		{"missing canonical", pinscan.StatusDownloaded, "", false, true, false, false},
		{"empty canonical", pinscan.StatusDownloaded, "empty", false, true, false, false},
		{"deleted canonical", pinscan.StatusDownloaded, "audio", true, true, false, false},
		{"no track link", pinscan.StatusDownloaded, "audio", false, false, false, false},
		{"failed download", pinscan.StatusFailed, "audio", false, true, false, false},
		{"original file remains", pinscan.StatusExisting, "", false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			original := filepath.Join(dir, "duplicate.mp3")
			canonical := filepath.Join(dir, "canonical.mp3")
			if tc.canonical != "" {
				data := []byte("audio")
				if tc.canonical == "empty" {
					data = nil
				}
				if err := os.WriteFile(canonical, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.original {
				if err := os.WriteFile(original, []byte("audio"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			id := uuid.New()
			var trackID *uuid.UUID
			if tc.linked {
				_, err := pool.Exec(ctx, `
					INSERT INTO tracks(id, title, duration_ms, file_path, file_size, format, audio_sha256, deleted_at)
					VALUES ($1, 'Canonical title', 1000, $2, 5, 'mp3', $3, CASE WHEN $4 THEN NOW() END)`,
					id, canonical, id[:], tc.deleted)
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Exec(ctx, `DELETE FROM tracks WHERE id=$1`, id)
				trackID = &id
			}
			scan(t, DedupCase{
				SourceURL:   "https://files.example/" + id.String(),
				Original:    original,
				Status:      tc.status,
				TrackID:     trackID,
				WantPresent: tc.want,
			})
			if tc.linked {
				var title string
				if err := pool.QueryRow(ctx, `SELECT title FROM tracks WHERE id=$1`, id).Scan(&title); err != nil {
					t.Fatal(err)
				}
				if title != "Canonical title" {
					t.Fatalf("canonical metadata changed: %q", title)
				}
			}
		})
	}
}
