package filen

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/google/uuid"
)

func TestRetainedDownloadHistory(t *testing.T) {
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store := NewStore(pool)
	pin, err := store.AddPin(ctx, AddPinInput{RootPath: t.TempDir(), ShareURL: "https://drive.filen.io/f/test#key"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.DeletePin(ctx, pin.ID)
	scanner := Scanner{Store: store}
	canonical := filepath.Join(t.TempDir(), "canonical.mp3")
	if err := os.WriteFile(canonical, []byte("audio with tags"), 0600); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO tracks(id,title,duration_ms,file_path,file_size,format,audio_sha256) VALUES($1,'Canonical',1000,$2,15,'mp3',$3)`, id, canonical, id[:]); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, `DELETE FROM tracks WHERE id=$1`, id)
	original := filepath.Join(pin.RootPath, "duplicate.mp3")
	if err := store.RecordDownload(ctx, DownloadInput{PinID: pin.ID, SourcePath: "duplicate.mp3", FilePath: original, SizeBytes: 5, Status: StatusDownloaded, TrackID: &id}); err != nil {
		t.Fatal(err)
	}
	retained, err := store.retainedFiles(ctx, pin.ID, pin.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := retained["duplicate.mp3"]; got.Path != canonical || got.Size != 5 || got.FileSize != 15 {
		t.Fatalf("unexpected manifest: %+v", retained)
	}

	t.Run("helper receives history through stdin", func(t *testing.T) {
		node, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node unavailable")
		}
		script := filepath.Join(t.TempDir(), "helper.mjs")
		code := `
if (!process.argv.includes("--retained-stdin")) throw Error("missing manifest flag")
const chunks = []
for await (const chunk of process.stdin) chunks.push(chunk)
const manifest = JSON.parse(Buffer.concat(chunks).toString("utf8"))
if (manifest["duplicate.mp3"]?.fileSize !== 15) throw Error("missing canonical file")
console.log(JSON.stringify({event:"file",status:"existing",retained:true,relPath:"duplicate.mp3",size:5}))
`
		if err := os.WriteFile(script, []byte(code), 0600); err != nil {
			t.Fatal(err)
		}
		scanner.NodePath, scanner.ScriptPath = node, script
		summary := ScanSummary{}
		if err := scanner.scanPin(ctx, pin, &summary); err != nil {
			t.Fatal(err)
		}
		if summary.Seen != 1 || summary.Existing != 1 || summary.Downloaded != 0 || summary.Ingested != 0 {
			t.Fatalf("unexpected summary: %+v", summary)
		}
		history, err := store.ListDownloads(ctx, pin.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(history) != 1 || history[0].SourcePath != "duplicate.mp3" ||
			history[0].TrackID == nil || *history[0].TrackID != id || history[0].FilePath != original {
			t.Fatalf("history changed: %+v", history)
		}
	})

	files, err := store.retainedFiles(ctx, uuid.New(), pin.RootPath)
	if err != nil || len(files) != 0 {
		t.Fatalf("different pin: files=%v err=%v", files, err)
	}
	for _, status := range []string{StatusFailed, StatusSkipped, StatusExisting, StatusDownloaded} {
		if _, err := pool.Exec(ctx, `UPDATE filen_downloads SET status=$2 WHERE pin_id=$1`, pin.ID, status); err != nil {
			t.Fatal(err)
		}
		files, err := store.retainedFiles(ctx, pin.ID, pin.RootPath)
		if err != nil {
			t.Fatal(err)
		}
		want := status == StatusExisting || status == StatusDownloaded
		if (len(files) > 0) != want {
			t.Fatalf("status %s: manifest=%v", status, files)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE tracks SET deleted_at=NOW() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	files, err = store.retainedFiles(ctx, pin.ID, pin.RootPath)
	if err != nil || len(files) != 0 {
		t.Fatalf("deleted track: files=%v err=%v", files, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tracks SET deleted_at=NULL WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(canonical); err != nil {
		t.Fatal(err)
	}
	files, err = store.retainedFiles(ctx, pin.ID, pin.RootPath)
	if err != nil || len(files) != 0 {
		t.Fatalf("missing track: files=%v err=%v", files, err)
	}
}

func TestReadEventsRejectsInvalidRetainedFiles(t *testing.T) {
	canonical := filepath.Join(t.TempDir(), "canonical.mp3")
	if err := os.WriteFile(canonical, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	retained := map[string]retainedFile{
		"song.mp3":  {Path: canonical, Size: 10, FileSize: 5},
		"retry.mp3": {Path: canonical, Size: 5, FileSize: 5, RetryIngest: true},
	}
	for _, event := range []string{
		`{"event":"file","retained":true,"relPath":"unknown.mp3","status":"existing","size":10}`,
		`{"event":"file","retained":true,"relPath":"retry.mp3","status":"existing","size":5}`,
		`{"event":"file","retained":true,"relPath":"song.mp3","status":"downloaded","size":10}`,
		`{"event":"file","retained":true,"relPath":"song.mp3","status":"existing","size":11}`,
	} {
		summary := ScanSummary{}
		if err := (&Scanner{}).readEvents(context.Background(), Pin{}, t.TempDir(), strings.NewReader(event), &summary, retained); err == nil {
			t.Fatal("accepted invalid retained event")
		}
		if summary.Existing != 0 {
			t.Fatal("counted invalid retained event")
		}
	}
}

// A successful transfer can still fail ingest. A later scan should retry
// ingest on disk, unless the destination changed or the file is incomplete.
func TestScanRetriesUnlinkedDownloadFromDisk(t *testing.T) {
	scanner, pin := helperScanner(t, `
import { writeFile } from "node:fs/promises"
import path from "node:path"
const chunks = []
for await (const chunk of process.stdin) chunks.push(chunk)
const relPath = "broken.flac"
const prev = JSON.parse(Buffer.concat(chunks).toString("utf8"))[relPath]
const file = path.join(process.argv.at(-1), "broken-1.flac")
if (prev) {
  if (!prev.retryIngest || prev.path !== file || prev.size !== 4 || prev.fileSize !== 4) throw Error("wrong retry file")
} else {
  await writeFile(file, "fLaC", { flag: "wx" })
}
console.log(JSON.stringify({event:"file",status:prev ? "existing" : "downloaded",relPath,path:file,size:4}))
`)
	ctx, pool := t.Context(), scanner.Store.db
	scanner.Ingest = &ingest.Service{
		DB: pool, Library: library.NewStore(pool), Storage: storage.NewLocal(pin.RootPath), MusicRoot: pin.RootPath,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	file := filepath.Join(pin.RootPath, "broken-1.flac")
	t.Cleanup(func() { pool.Exec(context.Background(), "DELETE FROM ingest_errors WHERE file_path=$1", file) })
	for i := 0; i < 3; i++ {
		summary, err := scanner.ScanPin(ctx, pin)
		if err != nil || summary.Seen != 1 || summary.Ingested != 0 || summary.Failed != 0 ||
			(i == 0 && summary.Downloaded != 1) || (i > 0 && summary.Existing != 1) {
			t.Fatalf("scan %d: %+v, %v", i, summary, err)
		}
		// Deleting the error each time lets us verify that ingest ran again.
		result, err := pool.Exec(ctx, "DELETE FROM ingest_errors WHERE file_path=$1", file)
		if err != nil || result.RowsAffected() != 1 {
			t.Fatalf("scan %d: no fresh ingest error: %v", i, err)
		}
	}
	if files, err := scanner.Store.retainedFiles(ctx, pin.ID, t.TempDir()); err != nil || len(files) != 0 {
		t.Fatalf("retry outside new destination: %v, %v", files, err)
	}
	if err := os.Truncate(file, 2); err != nil {
		t.Fatal(err)
	}
	if files, err := scanner.Store.retainedFiles(ctx, pin.ID, pin.RootPath); err != nil || len(files) != 0 {
		t.Fatalf("retry of truncated download: %v, %v", files, err)
	}
}

// A download of a song the library has goes again. A file the helper finds on
// disk may be anyone's.
func TestOnlyADuplicateDownloadIsRemoved(t *testing.T) {
	url := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LUMEN_REVIEW_TEST_DATABASE_URL to an isolated PostgreSQL database")
	}
	if err := db.Migrate(url); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	root, store, lib := t.TempDir(), NewStore(pool), library.NewStore(pool)
	pin, err := store.AddPin(ctx, AddPinInput{RootPath: root, ShareURL: "https://drive.filen.io/f/test#key"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		store.DeletePin(context.Background(), pin.ID)
		pool.Exec(context.Background(), `DELETE FROM tracks WHERE starts_with(file_path,$1)`, root)
	})
	scanner := Scanner{Store: store, Ingest: &ingest.Service{
		DB: pool, Library: lib, Storage: storage.NewLocal(root), MusicRoot: root,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}}
	// An untagged FLAC: a stream info block, 16 bit stereo at 44.1 kHz, and
	// what counts as its audio.
	song := []byte("fLaC\x80\x00\x00\x22" + strings.Repeat("\x00", 10) + "\x0a\xc4\x42\xf0\x00\x01\x58\x88" + strings.Repeat("\x00", 16) + uuid.NewString())
	write := func(name string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, song, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if out := scanner.Ingest.IngestFile(ctx, write("song.flac")); !out.Inserted {
		t.Fatalf("ingest = %+v", out)
	}
	for status, removed := range map[string]bool{StatusExisting: false, StatusDownloaded: true} {
		again := write(status + ".flac")
		event := fmt.Sprintf(`{"event":"file","status":%q,"relPath":%q,"path":%q,"size":%d}`, status, status+".flac", again, len(song))
		summary := ScanSummary{}
		if err := scanner.readEvents(ctx, pin, root, strings.NewReader(event), &summary, nil); err != nil || summary.Failed != 0 {
			t.Fatalf("%s: %+v, %v", status, summary, err)
		}
		if _, err := os.Stat(again); os.IsNotExist(err) != removed {
			t.Errorf("%s: the duplicate: %v", status, err)
		}
	}
}
