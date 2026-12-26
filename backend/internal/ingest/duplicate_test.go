package ingest

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// hookContext calls at when something asks for its error the nth time, as
// hashing a file does before each read.
type hookContext struct {
	context.Context
	n  int
	at func()
}

func (c *hookContext) Err() error {
	if c.n--; c.n == 0 {
		c.at()
	}
	return c.Context.Err()
}

// Either file may be swapped for another recording while they are compared.
// Whatever the moment, no recording may go.
func TestRemovingADuplicateWhileAFileIsReplaced(t *testing.T) {
	flac, err := os.ReadFile(writeVorbisFLAC(t))
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, audio string) string {
		t.Helper()
		if err := os.WriteFile(path, slices.Concat(flac, bytes.Repeat([]byte(audio), 1<<16)), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, name := range []string{"kept.flac", "duplicate.flac"} {
		t.Run(name, func(t *testing.T) {
			moments := 0
			for n := 1; ; n++ {
				dir := t.TempDir()
				kept, duplicate := write(filepath.Join(dir, "kept.flac"), "song"), write(filepath.Join(dir, "duplicate.flac"), "song")
				if err := os.Chtimes(duplicate, time.Unix(1e9, 0), time.Unix(1e9, 0)); err != nil {
					t.Fatal(err)
				}
				other := write(filepath.Join(t.TempDir(), "other.flac"), "else")
				song, err := AudioSHA256(context.Background(), kept)
				if err != nil {
					t.Fatal(err)
				}
				another, err := AudioSHA256(context.Background(), other)
				if err != nil {
					t.Fatal(err)
				}
				svc := &Service{MusicRoot: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
				swapped := false
				ctx := &hookContext{Context: context.Background(), n: n, at: func() {
					swapped = true
					if err := os.Rename(other, filepath.Join(dir, name)); err != nil {
						t.Fatal(err)
					}
				}}
				svc.removeDuplicate(ctx, duplicate, kept, uuid.New(), song)
				left := map[string]bool{}
				for _, path := range []string{kept, duplicate} {
					if sum, err := AudioSHA256(context.Background(), path); err == nil {
						left[sum] = true
					}
				}
				if !swapped {
					if !left[song] || moments < 4 {
						t.Fatalf("undisturbed: song left = %v after %d moments", left[song], moments)
					}
					if _, err := os.Stat(duplicate); !os.IsNotExist(err) {
						t.Fatalf("the duplicate is still there: %v", err)
					}
					return
				}
				moments++
				// With the duplicate swapped the song is still in kept.
				if !left[song] || !left[another] {
					t.Errorf("swapped at moment %d: song left = %v, other recording left = %v", n, left[song], left[another])
				}
			}
		})
	}
}
