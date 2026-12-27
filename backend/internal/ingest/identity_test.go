package ingest

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/ffsafe"
)

func TestStableRecordingAcrossFFmpegFailures(t *testing.T) {
	if runtime.GOOS == "windows" || !ffsafe.HasFFmpeg() {
		t.Skip("requires a POSIX ffmpeg stand-in")
	}
	ctx := t.Context()
	svc, pool := dbService(t, ctx)
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	command := filepath.Join(bin, "ffmpeg")
	available := func(sum string) {
		t.Helper()
		script := "#!/bin/sh\nexit 1\n"
		if sum != "" {
			script = "#!/bin/sh\necho SHA256=" + sum + "\n"
		}
		if err := os.WriteFile(command, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, start := range []string{"ffmpeg", "fallback", "legacy", "old stream"} {
		t.Run(start, func(t *testing.T) {
			audio := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
			data := m4aFile(mp4Atom("mdat", []byte(audio)))
			path := filepath.Join(svc.MusicRoot, start+".m4a")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			var id uuid.UUID
			switch start {
			case "ffmpeg":
				available(audio)
			case "fallback":
				available("")
			case "legacy", "old stream":
				sum := audio
				if start == "legacy" {
					var err error
					sum, err = tagSum(bytes.NewReader(data))
					if err != nil {
						t.Fatal(err)
					}
				}
				old, err := hex.DecodeString(sum)
				if err != nil {
					t.Fatal(err)
				}
				id = uuid.New()
				if _, err := pool.Exec(ctx, "INSERT INTO tracks(id,title,duration_ms,file_path,file_size,format,audio_sha256) VALUES($1,'Legacy',1000,$2,$3,'M4A',$4)", id, path, len(data), old); err != nil {
					t.Fatal(err)
				}
				if start == "old stream" {
					available("")
					if got := svc.IngestFile(ctx, path); got.Err == nil || got.Inserted {
						t.Fatalf("unverified old stream was accepted %+v", got)
					}
				}
				available(audio)
			}
			for _, next := range []string{"", audio, "", audio} {
				got := svc.IngestFile(ctx, path)
				if got.Err != nil || got.TrackID == uuid.Nil {
					t.Fatalf("ingest failed %+v", got)
				}
				if id == uuid.Nil {
					id = got.TrackID
				} else if got.TrackID != id || got.Inserted {
					t.Fatalf("recording %v became %+v", id, got)
				}
				available(next)
			}
			var count int
			var stored string
			if err := pool.QueryRow(ctx, "SELECT COUNT(*), MIN(encode(audio_sha256,'hex')) FROM tracks WHERE file_path=$1", path).Scan(&count, &stored); err != nil || count != 1 || stored != audio {
				t.Errorf("found %d rows with %s, error %v", count, stored, err)
			}
			available("")
			p := &RescanProgress{}
			if err := svc.RescanWithOptions(ctx, p, RescanOptions{Force: true}); err != nil || p.Errored.Load() != 0 || p.Inserted.Load() != 0 {
				t.Fatalf("forced scan inserted %d with %d errors, %v", p.Inserted.Load(), p.Errored.Load(), err)
			}
			if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM tracks WHERE file_path=$1", path).Scan(&count); err != nil || count != 1 {
				t.Errorf("forced scan left %d records, error %v", count, err)
			}
		})
	}
}
