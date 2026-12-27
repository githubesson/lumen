package artistgrid

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/githubesson/lumen/internal/testdb"
	"github.com/githubesson/lumen/internal/testmedia"
	"github.com/google/uuid"
)

func TestPreviousStillPresentAfterDedup(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	store := NewStore(pool)
	pin, err := store.AddPin(ctx, AddPinInput{TrackerID: "test", RootPath: t.TempDir()})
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
			history, err := store.downloadsBySource(ctx, pin.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := scanner.previousStillPresent(ctx, &scanRun{history: history}, pin.ID, tc.SourceURL, &summary); got != tc.WantPresent {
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

// A download whose tags beat an existing copy's becomes that track's file,
// so the tracker's metadata applies to it as it would to a new track.
func TestIngestPathAppliesTrackerMetadataToAdoptedDownload(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	lib := library.NewStore(pool)
	root := t.TempDir()
	sfx := uuid.NewString()[:8]
	artist, album, era := "AG Artist "+sfx, "AG Album "+sfx, "AG Era "+sfx
	t.Cleanup(func() {
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path,$1)`, root)
		pool.Exec(bg, `DELETE FROM albums a WHERE title IN ($1,$2,'Others') AND NOT EXISTS(SELECT 1 FROM tracks t WHERE t.album_id=a.id)`, album, era)
		pool.Exec(bg, `DELETE FROM artists WHERE name = $1`, artist)
	})
	svc := &ingest.Service{
		DB: pool, Library: lib, Storage: storage.NewLocal(root), MusicRoot: root,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	scanner := Scanner{Ingest: svc, Library: lib}
	audio := "artistgrid-adopt-" + sfx
	og := filepath.Join(root, "og.flac")
	testmedia.WriteFLAC(t, og, audio)
	first := svc.IngestFile(ctx, og)
	if first.Err != nil || !first.Inserted {
		t.Fatalf("original ingest = %+v", first)
	}
	title := func() string {
		t.Helper()
		var got string
		if err := pool.QueryRow(ctx, `SELECT title FROM tracks WHERE id=$1`, first.TrackID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// No fuller than the original: stays an alias, so the tracker's metadata
	// isn't this track's to apply.
	bare := filepath.Join(root, "dl", "bare.flac")
	testmedia.WriteFLAC(t, bare, audio)
	if id, inserted := scanner.ingestPath(ctx, bare, TrackContext{Title: "Not applied"}, true); id == nil || *id != first.TrackID || inserted {
		t.Fatalf("bare download = %v, %v", id, inserted)
	}
	if got := title(); got != "og" {
		t.Fatalf("title after a non-adopted download = %q", got)
	}
	if _, err := os.Stat(bare); !os.IsNotExist(err) {
		t.Fatalf("the duplicate download is still on disk: %v", err)
	}
	// One that a scan finds on disk may be anyone's.
	testmedia.WriteFLAC(t, bare, audio)
	scanner.ingestPath(ctx, bare, TrackContext{}, false)
	if _, err := os.Stat(bare); err != nil {
		t.Fatalf("a file that was there already was removed: %v", err)
	}

	tagged := filepath.Join(root, "dl", "tagged.flac")
	testmedia.WriteFLAC(t, tagged, audio, "TITLE=Tagged", "ARTIST="+artist, "ALBUM="+album)
	id, inserted := scanner.ingestPath(ctx, tagged, TrackContext{Title: "Tracker title", Artist: artist, Album: era}, true)
	if id == nil || *id != first.TrackID || inserted {
		t.Fatalf("tagged download = %v, %v", id, inserted)
	}
	if got := title(); got != "Tracker title" {
		t.Fatalf("title after an adopted download = %q", got)
	}

	// One of several files a tracker link stood for: the row's title isn't
	// this file's, so the file keeps its own while the era still applies.
	listed := filepath.Join(root, "dl", "listed.flac")
	testmedia.WriteFLAC(t, listed, "artistgrid-listed-"+sfx, "TITLE=Second Song", "ARTIST="+artist)
	id, inserted = scanner.ingestPath(ctx, listed, TrackContext{Title: "Album Row", Artist: artist, Album: era, OneOfMany: true}, true)
	if id == nil || !inserted {
		t.Fatalf("listed download = %v, %v", id, inserted)
	}
	var gotTitle, gotAlbum string
	if err := pool.QueryRow(ctx, `SELECT t.title, a.title FROM tracks t JOIN albums a ON a.id = t.album_id WHERE t.id=$1`, *id).Scan(&gotTitle, &gotAlbum); err != nil {
		t.Fatal(err)
	}
	if gotTitle != "Second Song" || gotAlbum != era {
		t.Fatalf("listed download = %q on %q, want its own title on the era", gotTitle, gotAlbum)
	}
}

// A pin whose root is missing (an unmounted volume, say) fails the scan with
// the reason recorded, rather than recreating the root and writing into it.
func TestScanPinRefusesUnavailableRoot(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	store := NewStore(pool)
	missing := filepath.Join(t.TempDir(), "unmounted")
	pin, err := store.AddPin(ctx, AddPinInput{TrackerID: "unmounted", RootPath: missing, DestinationSubdir: "Leaks"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DeletePin(context.Background(), pin.ID) })
	scanner := Scanner{Store: store}
	if _, err := scanner.ScanPin(ctx, pin); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("scan err = %v", err)
	}
	got, err := store.GetPin(ctx, pin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.LastError, "not available") || got.LastSuccessAt != nil {
		t.Fatalf("pin after scan: last_error=%q last_success=%v", got.LastError, got.LastSuccessAt)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("scan created the missing root: %v", err)
	}
}

// A link recorded as skipped isn't resolved and requested again while the
// reason is about the link and still holds; any other skip is retried.
func TestRecordedSkipFinality(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	store := NewStore(pool)
	pin, err := store.AddPin(ctx, AddPinInput{TrackerID: "skips", RootPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DeletePin(context.Background(), pin.ID) })
	reasons := map[string]bool{
		"skipped host":                      true,
		`unsupported file extension ".zip"`: true,
		// Recorded when ingest couldn't read .flac yet.
		`unsupported file extension ".flac"`: false,
		"no file extension":                  false,
		"download URL host is not allowed":   false,
		"destination is read-only":           false,
		"unsupported file extension":         false,
	}
	for reason := range reasons {
		if err := store.RecordDownload(ctx, DownloadInput{PinID: pin.ID, SourceURL: "https://files.example/" + reason, Status: StatusSkipped, Error: reason}); err != nil {
			t.Fatal(err)
		}
	}
	history, err := store.downloadsBySource(ctx, pin.ID)
	if err != nil {
		t.Fatal(err)
	}
	scanner := Scanner{Store: store}
	for reason, final := range reasons {
		var summary ScanSummary
		if got := scanner.previousStillPresent(ctx, &scanRun{history: history}, pin.ID, "https://files.example/"+reason, &summary); got != final || (summary.Skipped == 1) != final {
			t.Errorf("%q: settled=%v skipped=%d, want final=%v", reason, got, summary.Skipped, final)
		}
	}
	// A skip recorded before pixeldrain support, when the page was fetched
	// and named after a row like "Song (prod. Metro)", gets another look; one
	// whose file came from a mirror stays settled.
	for link, want := range map[[2]string]bool{
		{"https://pixeldrain.com/u/old1", "https://pixeldrain.com/u/old1"}:                false,
		{"https://pixeldrain.com/u/new1", "https://cdn20.pixeldrain.eu.cc/api/file/new1"}: true,
	} {
		reason := `unsupported file extension ". Metro)"`
		if err := store.RecordDownload(ctx, DownloadInput{PinID: pin.ID, SourceURL: link[0], ResolvedURL: link[1], Status: StatusSkipped, Error: reason}); err != nil {
			t.Fatal(err)
		}
		history, err := store.downloadsBySource(ctx, pin.ID)
		if err != nil {
			t.Fatal(err)
		}
		var summary ScanSummary
		if got := scanner.previousStillPresent(ctx, &scanRun{history: history}, pin.ID, link[0], &summary); got != want {
			t.Errorf("%s resolved to %s: settled=%v, want %v", link[0], link[1], got, want)
		}
	}
}

// A download record that moves to another file keeps none of the old file's
// track; a record about the same file keeps it. Both the store and the scan's
// history follow the rule.
func TestRecordDownloadDropsTheTrackOfAFileItLeaves(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	store := NewStore(pool)
	root := t.TempDir()
	pin, err := store.AddPin(ctx, AddPinInput{TrackerID: "moves-" + uuid.NewString()[:8], RootPath: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DeletePin(context.Background(), pin.ID) })
	old := filepath.Join(root, "Song.mp3")
	trackID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO tracks(id,title,duration_ms,file_path,file_size,format,audio_sha256) VALUES($1,'Page',0,$2,5,'mp3',$3)`, trackID, old, trackID[:]); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM tracks WHERE id=$1`, trackID) })
	const link = "https://pixeldrain.com/u/page1"
	if err := store.RecordDownload(ctx, DownloadInput{PinID: pin.ID, SourceURL: link, ResolvedURL: link, FilePath: old, Status: StatusDownloaded, TrackID: &trackID}); err != nil {
		t.Fatal(err)
	}
	history, err := store.downloadsBySource(ctx, pin.ID)
	if err != nil {
		t.Fatal(err)
	}
	scanner := &Scanner{Store: store}
	check := func(when string, want *uuid.UUID) {
		t.Helper()
		stored, err := store.downloadsBySource(ctx, pin.ID)
		if err != nil {
			t.Fatal(err)
		}
		for where, got := range map[string]*uuid.UUID{"store": stored[link].TrackID, "history": history[link].TrackID} {
			if (got == nil) != (want == nil) || (got != nil && *got != *want) {
				t.Errorf("%s: %s has track %v, want %v", when, where, got, want)
			}
		}
	}
	run := &scanRun{history: history}
	scanner.record(ctx, run, DownloadInput{PinID: pin.ID, SourceURL: link, FilePath: old, Status: StatusFailed, Error: "download 503"})
	check("failed on the same file", &trackID)
	scanner.record(ctx, run, DownloadInput{PinID: pin.ID, SourceURL: link, Status: StatusFailed, Error: "download 503"})
	check("failed before a file", &trackID)
	scanner.record(ctx, run, DownloadInput{PinID: pin.ID, SourceURL: link, FilePath: filepath.Join(root, "Song-1.mp3"), Status: StatusDownloaded})
	check("saved to another file", nil)
}
