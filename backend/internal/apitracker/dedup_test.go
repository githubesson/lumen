package apitracker

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/testdb"
	"github.com/githubesson/lumen/internal/testmedia"
)

func TestPreviousStillPresentAfterDedup(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	store := NewStore(pool)
	pin, err := store.AddPin(ctx, AddPinInput{APIBaseURL: "https://tracker.example/api", TrackerID: 1, RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.DeletePin(ctx, pin.ID)
	scanner := Scanner{Store: store, Library: library.NewStore(pool)}
	testmedia.RunDedupCases(t, ctx, pool, func(t *testing.T, tc testmedia.DedupCase) {
		if err := store.RecordDownload(ctx, DownloadInput{
			PinID: pin.ID, SourceURL: tc.SourceURL, FilePath: tc.Original, Status: tc.Status, TrackID: tc.TrackID,
		}); err != nil {
			t.Fatal(err)
		}
		// Existing history retains the now-deleted duplicate path. Repeated scans
		// must use its canonical link without recreating or retagging either file.
		for i := 0; i < 2; i++ {
			summary := ScanSummary{}
			run := loadRun(t, store, pin, &summary)
			if got := scanner.previousStillPresent(ctx, run, tc.SourceURL, json.RawMessage(`{"title":"Wrong title"}`), TrackContext{Title: "Wrong title"}); got != tc.WantPresent {
				t.Fatalf("present = %v, want %v", got, tc.WantPresent)
			}
			wantExisting := 0
			if tc.WantPresent {
				wantExisting = 1
			}
			if summary.Existing != wantExisting || summary.Downloaded != 0 || summary.Ingested != 0 {
				t.Fatalf("unexpected summary: %+v", summary)
			}
		}
	})
}

// loadRun starts a scan's state the way scanPin does.
func loadRun(t *testing.T, store *Store, pin Pin, summary *ScanSummary) *scanRun {
	t.Helper()
	history, err := store.downloadsBySource(context.Background(), pin.ID)
	if err != nil {
		t.Fatal(err)
	}
	return &scanRun{pin: pin, history: history, settled: map[string]bool{}, covers: eraCovers{keys: map[int64]string{}}, summary: summary}
}
