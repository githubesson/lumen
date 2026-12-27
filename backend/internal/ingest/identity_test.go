package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/ffsafe"
)

func ffmpegStandIn(t *testing.T) func(string) {
	t.Helper()
	if runtime.GOOS == "windows" || !ffsafe.HasFFmpeg() {
		t.Skip("requires a POSIX ffmpeg stand-in")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	command := filepath.Join(bin, "ffmpeg")
	return func(sum string) {
		t.Helper()
		script := "#!/bin/sh\nexit 1\n"
		if sum != "" {
			script = "#!/bin/sh\necho SHA256=" + sum + "\n"
		}
		if err := os.WriteFile(command, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStableRecordingAcrossFFmpegFailures(t *testing.T) {
	ctx := t.Context()
	svc, pool := dbService(t, ctx)
	available := ffmpegStandIn(t)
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

func taggedM4A(t *testing.T, path, title string, fragments ...string) {
	t.Helper()
	name := mp4Atom("\xa9nam", mp4Atom("data", []byte{0, 0, 0, 1}, make([]byte, 4), []byte(title)))
	atoms := [][]byte{mp4Atom("moov", mp4Atom("udta", mp4Atom("meta", make([]byte, 4), mp4Atom("ilst", name))))}
	for _, fragment := range fragments {
		atoms = append(atoms, mp4Atom("mdat", []byte(fragment)))
	}
	if err := os.WriteFile(path, m4aFile(atoms...), 0600); err != nil {
		t.Fatal(err)
	}
}

// rememberRecording gives the original track listener history and returns a
// check that this exact row is still the only one live at its path.
func rememberRecording(t *testing.T, pool *pgxpool.Pool, path string) (uuid.UUID, func()) {
	t.Helper()
	ctx := t.Context()
	var id uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM tracks WHERE file_path=$1 AND deleted_at IS NULL", path).Scan(&id); err != nil {
		t.Fatal(err)
	}
	user, playlist := uuid.New(), uuid.New()
	t.Cleanup(func() {
		pool.Exec(context.Background(), "DELETE FROM playlists WHERE id=$1", playlist)
		pool.Exec(context.Background(), "DELETE FROM users WHERE id=$1", user)
		pool.Exec(context.Background(), "DELETE FROM ingest_errors WHERE file_path=$1", path)
	})
	if _, err := pool.Exec(ctx, `
		WITH u AS (
			INSERT INTO users(id,username,password_hash,role) VALUES($1,$2,'test','user') RETURNING id
		), p AS (
			INSERT INTO playlists(id,owner_id,name) SELECT $3,id,'Saved' FROM u RETURNING id
		), s AS (
			INSERT INTO user_track_stats(user_id,track_id,play_count) SELECT id,$4,3 FROM u
		)
		INSERT INTO playlist_tracks(playlist_id,position,track_id) SELECT id,0,$4 FROM p`,
		user, "identity-"+user.String(), playlist, id); err != nil {
		t.Fatal(err)
	}
	return id, func() {
		t.Helper()
		var live, plays, entries int
		if err := pool.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM tracks WHERE file_path=$1 AND deleted_at IS NULL),
			       (SELECT play_count FROM user_track_stats WHERE track_id=$2 AND user_id=$3),
			       (SELECT count(*) FROM playlist_tracks WHERE playlist_id=$4 AND track_id=$2)
			FROM tracks WHERE id=$2 AND file_path=$1 AND deleted_at IS NULL`,
			path, id, user, playlist).Scan(&live, &plays, &entries); err != nil || live != 1 || plays != 3 || entries != 1 {
			t.Fatalf("original %s at %s: %d live, %d plays, %d playlist entries, err %v", id, path, live, plays, entries, err)
		}
	}
}

func TestWatcherFFmpegFailureAfterRemoveAndCreate(t *testing.T) {
	available := ffmpegStandIn(t)
	l := watchLibrary(t)
	path := filepath.Join(l.primary, "song.m4a")
	stream := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	available(stream)
	taggedM4A(t, path, "First title", stream)
	l.until("the original is ingested", func() bool { return len(l.live()) == 1 })
	l.settle()
	id, check := rememberRecording(t, l.pool, path)
	// Pre-upgrade recording. The media hash can't be compared to its stream.
	l.exec("DELETE FROM track_audio_files WHERE track_id=$1", id)
	available("")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	taggedM4A(t, path, "Corrected title", stream)
	l.settle()
	check()
	p := &RescanProgress{}
	if err := l.svc.Rescan(l.ctx, p); err != nil || p.Errored.Load() != 1 {
		t.Fatalf("unverifiable file should be retried: errors=%d, %v", p.Errored.Load(), err)
	}
	check()
	available(stream)
	if err := l.svc.Rescan(l.ctx, &RescanProgress{}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestRescanFFmpegFailureAfterMissingFile(t *testing.T) {
	ctx := t.Context()
	available := ffmpegStandIn(t)
	svc, pool := dbService(t, ctx)
	path := filepath.Join(svc.MusicRoot, "song.webm")
	stream := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	data := []byte("WebM file " + stream)
	write := func() {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	available(stream)
	write()
	if got := svc.IngestFile(ctx, path); got.Err != nil {
		t.Fatal(got.Err)
	}
	id, check := rememberRecording(t, pool, path)
	if _, err := pool.Exec(ctx, "DELETE FROM track_audio_files WHERE track_id=$1", id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	p := &RescanProgress{}
	if err := svc.RescanWithOptions(ctx, p, RescanOptions{Gone: []string{svc.MusicRoot}}); err != nil || p.Pruned.Load() != 1 {
		t.Fatalf("missing file: pruned=%d, %v", p.Pruned.Load(), err)
	}
	available("")
	write()
	p = &RescanProgress{}
	if err := svc.Rescan(ctx, p); err != nil || p.Inserted.Load() != 0 || p.Errored.Load() != 1 {
		t.Fatalf("returned file: inserts=%d, errors=%d, %v", p.Inserted.Load(), p.Errored.Load(), err)
	}
	available(stream)
	if err := svc.Rescan(ctx, &RescanProgress{}); err != nil {
		t.Fatal(err)
	}
	check()

	// Earlier versions could already have created a provisional row while
	// the original was deleted. Recovery must not give it the stream hash.
	if _, err := pool.Exec(ctx, "UPDATE tracks SET deleted_at=now() WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	fallback := sha256.Sum256(data)
	if _, err := pool.Exec(ctx, `
		INSERT INTO tracks(title,duration_ms,file_path,file_size,format,audio_sha256)
		VALUES('Fallback',1000,$1,$2,'WEBM',$3)`, path, len(data), fallback[:]); err != nil {
		t.Fatal(err)
	}
	if err := svc.RescanWithOptions(ctx, &RescanProgress{}, RescanOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestM4ARetagsAndFragmentsWithoutFFmpeg(t *testing.T) {
	ctx := t.Context()
	svc, pool := dbService(t, ctx)
	available := ffmpegStandIn(t)
	available("")
	path := filepath.Join(svc.MusicRoot, "original.m4a")
	intro, song := uuid.NewString(), uuid.NewString()
	taggedM4A(t, path, "First title", intro, song)
	if got := svc.IngestFile(ctx, path); got.Err != nil {
		t.Fatal(got.Err)
	}
	id, check := rememberRecording(t, pool, path)
	taggedM4A(t, path, "Corrected title", intro, song)
	if err := svc.Rescan(ctx, &RescanProgress{}); err != nil {
		t.Fatal(err)
	}
	check()
	var title string
	if err := pool.QueryRow(ctx, "SELECT title FROM tracks WHERE id=$1", id).Scan(&title); err != nil || title != "Corrected title" {
		t.Fatalf("retagged title %q, %v", title, err)
	}
	copyPath := filepath.Join(svc.MusicRoot, "copy.m4a")
	taggedM4A(t, copyPath, "Another title", intro, song)
	if got := svc.IngestFile(ctx, copyPath); got.Err != nil || got.TrackID != id || got.Inserted {
		t.Fatalf("retagged copy: %+v", got)
	}
	other := filepath.Join(svc.MusicRoot, "other.m4a")
	taggedM4A(t, other, "Another song", intro, uuid.NewString())
	if got := svc.IngestFile(ctx, other); got.Err != nil || got.TrackID == id || !got.Inserted {
		t.Fatalf("different recording sharing an intro: %+v", got)
	}
	// A successful stream read can supersede the fallback even after
	// another tag edit. Both copies must keep matching when it fails again.
	stream := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	available(stream)
	taggedM4A(t, path, "Final title", intro, song)
	if got := svc.IngestFile(ctx, path); got.Err != nil || got.TrackID != id {
		t.Fatalf("ffmpeg recovery: %+v", got)
	}
	available("")
	if got := svc.IngestFile(ctx, copyPath); got.Err != nil || got.TrackID != id {
		t.Fatalf("copy after second outage: %+v", got)
	}
	check()
}

func TestMovedLegacyM4AWithoutFFmpeg(t *testing.T) {
	ctx := t.Context()
	svc, pool := dbService(t, ctx)
	ffmpegStandIn(t)("")
	original := filepath.Join(svc.MusicRoot, "original.m4a")
	moved := filepath.Join(svc.MusicRoot, "moved.m4a")
	taggedM4A(t, original, "Old", uuid.NewString())
	sum, err := legacyAudioSum(ctx, original)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(original)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tracks(id,title,duration_ms,file_path,file_size,format,audio_sha256,ingested_file_size,ingested_mtime_ns)
		VALUES($1,'Legacy',1000,$2,$3,'M4A',decode($4,'hex'),$3,$5)`, id, original, stat.Size(), sum, stat.ModTime().UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(original, moved); err != nil {
		t.Fatal(err)
	}
	if got := svc.IngestFile(ctx, moved); got.Err != nil || got.TrackID != id || got.Inserted {
		t.Fatalf("moved legacy recording %s: %+v", id, got)
	}
}

func TestLegacyIntroAloneCannotClaimAnotherRecording(t *testing.T) {
	ctx := t.Context()
	svc, pool := dbService(t, ctx)
	ffmpegStandIn(t)("")
	path := filepath.Join(svc.MusicRoot, "fragmented.m4a")
	intro := uuid.NewString()
	taggedM4A(t, path, "First song", intro, uuid.NewString())
	legacy, err := legacyAudioSum(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tracks(id,title,duration_ms,file_path,file_size,format,audio_sha256)
		VALUES($1,'Legacy',1000,$2,$3,'M4A',decode($4,'hex'))`, id, path, stat.Size(), legacy); err != nil {
		t.Fatal(err)
	}
	taggedM4A(t, path, "Other song", intro, uuid.NewString())
	if sum, err := legacyAudioSum(ctx, path); err != nil || sum != legacy {
		t.Fatalf("fixture should share its legacy checksum: %q, %v", sum, err)
	}
	if got := svc.IngestFile(ctx, path); got.Err != nil || got.TrackID == id || !got.Inserted {
		t.Fatalf("different recording inherited an old checksum: %+v", got)
	}
}
