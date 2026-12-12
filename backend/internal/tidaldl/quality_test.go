package tidaldl

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/playlists"
	"github.com/githubesson/lumen/internal/tidal"
)

func TestHigherQuality(t *testing.T) {
	cd := ingest.AudioInfo{Codec: "flac", Channels: 2, SampleRate: 44100, BitDepth: 16}
	hires := ingest.AudioInfo{Codec: "flac", Channels: 2, SampleRate: 48000, BitDepth: 24}
	aac := ingest.AudioInfo{Codec: "aac", Channels: 2, SampleRate: 44100, Bitrate: 320000}
	for _, tc := range []struct {
		old, next ingest.AudioInfo
		want      bool
	}{
		{cd, hires, true}, {aac, cd, true}, {hires, cd, false}, {cd, aac, false}, {cd, cd, false},
		{hires, ingest.AudioInfo{Codec: "flac", Channels: 2, SampleRate: 96000, BitDepth: 24}, true},
		{hires, ingest.AudioInfo{Codec: "flac", Channels: 2, SampleRate: 96000, BitDepth: 16}, false},
		{cd, ingest.AudioInfo{Codec: "flac", Channels: 1, SampleRate: 48000, BitDepth: 24}, false},
		{cd, ingest.AudioInfo{Codec: "flac", Channels: 2, SampleRate: 96000}, false},
	} {
		if higherQuality(&tc.old, &tc.next) != tc.want {
			t.Errorf("%+v -> %+v want upgrade %v", tc.old, tc.next, tc.want)
		}
	}
	if mightImprove(&cd, "LOSSLESS") || !mightImprove(&cd, "HI_RES_LOSSLESS") {
		t.Fatal("server ceiling ignored")
	}
}

func TestPlaylistQualityCheck(t *testing.T) {
	pool := testPool(t)
	for _, cmd := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(cmd); err != nil {
			t.Skip(err)
		}
	}
	ctx := t.Context()
	root := t.TempDir()
	original := filepath.Join(root, "original.m4a")
	generate := func(path, format, depth, rate string) []byte {
		t.Helper()
		// The FLAC encoder can otherwise choose 24-bit for both noise sources.
		sampleFormat := "s32"
		if depth == "16" {
			sampleFormat = "s16"
		}
		out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=duration=1:sample_rate="+rate, "-c:a", "flac", "-sample_fmt", sampleFormat, "-bits_per_raw_sample", depth, "-strict", "-2", "-f", format, path).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	originalBytes := generate(original, "mp4", "16", "44100")
	replacement := generate(filepath.Join(t.TempDir(), "next.flac"), "flac", "24", "48000")
	hash, err := ingest.AudioSHA256(ctx, original)
	if err != nil {
		t.Fatal(err)
	}
	sha, _ := hex.DecodeString(hash)
	owner, local := uuid.New(), uuid.New()
	tid := uuid.NewString()
	pl := playlists.NewStore(pool)
	store := NewStore(pool)
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("INSERT INTO users(id,username,password_hash,role) VALUES($1,$2,'test','admin')", owner, tid)
	defer run("DELETE FROM users WHERE id=$1", owner)
	run(`INSERT INTO tracks(id,title,duration_ms,format,file_path,file_size,audio_sha256)
	  VALUES($1,'My edited title',1000,'m4a',$2,$3,$4)`, local, original, len(originalBytes), sha)
	defer run("DELETE FROM tracks WHERE id=$1", local)
	run(`INSERT INTO tidal_downloads(tidal_id,status,local_track_id,file_path,tidal_album_id)
	  VALUES($1,'downloaded',$2,$3,'-'),($4,'existing',$2,'','-')`, tid, local, original, tid+"-other")
	defer run("DELETE FROM tidal_downloads WHERE local_track_id=$1", local)
	playlist, err := pl.Create(ctx, owner, "check", "", playlists.VisibilityPrivate)
	if err != nil {
		t.Fatal(err)
	}
	defer run("DELETE FROM playlists WHERE id=$1", playlist.ID)
	if err := pl.AddTracks(ctx, playlist.ID, []uuid.UUID{local, local}, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := pl.CheckTIDALQuality(ctx, playlist.ID); !errors.Is(err, playlists.ErrAutoDownloadDisabled) {
		t.Fatal(err)
	}
	enable := func(on bool) {
		t.Helper()
		if err := pl.SetTIDALAutoDownload(ctx, playlist.ID, on); err != nil {
			t.Fatal(err)
		}
	}
	queue := func() {
		t.Helper()
		check, err := pl.CheckTIDALQuality(ctx, playlist.ID)
		if err != nil || check.Total != 1 || check.Pending != 1 {
			t.Fatalf("queue: %+v %v", check, err)
		}
	}
	enable(true)
	queue()
	enable(false)
	src := &fakeSource{tracks: map[string]tidal.Track{tid: {ID: tid, Title: "Track", MaxQuality: "HI_RES_LOSSLESS"}}, errs: map[string]error{}}
	worker := Worker{Store: store, Library: library.NewStore(pool), Ingest: &ingest.Service{DB: pool, MusicRoot: root}, source: src}
	// The existing M4A predates the bit_depth column.
	if err := worker.Ingest.BackfillBitDepth(ctx); err != nil {
		t.Fatal(err)
	}
	if detail, err := worker.Library.GetTrack(ctx, local, owner); err != nil || detail.BitDepth != 16 {
		t.Fatalf("original track detail %+v, %v", detail, err)
	}
	result := func(want playlists.QualityCheck) {
		t.Helper()
		worker.drain(ctx)
		tracks, q, err := pl.TracksWithQueue(ctx, playlist.ID, owner)
		if err != nil || q.Quality != want || len(tracks) != 2 || tracks[0].TrackID != local || tracks[1].TrackID != local || tracks[0].Title != "My edited title" {
			t.Fatalf("result %+v tracks %+v err %v", q, tracks, err)
		}
	}
	result(playlists.QualityCheck{})
	enable(true)
	queue()
	queue()
	src.errs[tid] = errors.New("upstream failed")
	result(playlists.QualityCheck{Total: 1, Failed: 1})
	if _, err := os.Stat(original); err != nil {
		t.Fatal(err)
	}
	delete(src.errs, tid)

	// The catalog ceiling rules out a 24-bit copy. No audio fetch needed.
	meta := src.tracks[tid]
	meta.MaxQuality = "LOSSLESS"
	src.tracks[tid] = meta
	src.body = func() io.Reader { t.Fatal("downloaded despite quality ceiling"); return nil }
	queue()
	result(playlists.QualityCheck{Total: 1})

	// Opting out during the network request must prevent a late swap.
	meta.MaxQuality = "HI_RES_LOSSLESS"
	src.tracks[tid] = meta
	src.body = func() io.Reader { enable(false); return bytes.NewReader(replacement) }
	queue()
	result(playlists.QualityCheck{})
	if _, err := os.Stat(original); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatalf("leftovers after cancellation: %v, %v", entries, err)
	}
	enable(true)
	calls := 0
	src.body = func() io.Reader { calls++; return bytes.NewReader(replacement) }
	queue()
	result(playlists.QualityCheck{Total: 1, Upgraded: 1})
	path, err := store.TrackFilePath(ctx, local)
	if err != nil || path == original || calls != 1 {
		t.Fatalf("path %q, calls %d, %v", path, calls, err)
	}
	if _, err := os.Stat(original); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old file still present: %v", err)
	}
	detail, err := worker.Library.GetTrack(ctx, local, owner)
	if err != nil || detail.BitDepth != 24 || detail.SampleRate != 48000 {
		t.Fatalf("upgraded track detail %+v, %v", detail, err)
	}
	audio, err := ingest.ProbeAudioStream(ctx, path)
	if err != nil || audio.BitDepth != 24 || audio.SampleRate != 48000 {
		t.Fatalf("audio %+v, %v", audio, err)
	}
	queue()
	result(playlists.QualityCheck{Total: 1})
	if again, err := store.TrackFilePath(ctx, local); err != nil || again != path {
		t.Fatalf("equal quality replaced the file: %q, %v", again, err)
	}
}
