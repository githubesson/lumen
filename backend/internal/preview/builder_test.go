package preview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/safego"
)

func TestBuildArgsUseSelectedDuration(t *testing.T) {
	for _, cover := range []string{"", "/artwork.jpg"} {
		in := Input{CoverPath: cover, AudioPath: "/music/track.flac", StartSec: 12, DurationSec: 75}
		args := buildArgs(in, "/cache/out.mp4")
		audio := slices.Index(args, in.AudioPath)
		if audio < 1 || args[audio-1] != "-i" {
			t.Fatalf("missing audio input in %q", args)
		}
		// Each -i consumes the preceding input options. The bare preview
		// places a generated video input after the audio input.
		start, output := 0, audio+1
		for i, arg := range args {
			if arg == "-i" && i < audio-1 {
				start = i + 2
			}
			if arg == "-i" && i > audio {
				output = i + 2
			}
		}
		for scope, flags := range map[string][]string{
			"audio input": args[start : audio-1],
			"output":      args[output:],
		} {
			i := slices.Index(flags, "-t")
			if i < 0 || i+1 >= len(flags) || flags[i+1] != "75" || slices.Contains(flags[i+2:], "-t") {
				t.Errorf("%s flags = %q, want one -t 75", scope, flags)
			}
		}
	}
}

// A TIDAL track's audio file can begin partway into the track.
func TestAudioInputArgsSeekWithinPartialAudio(t *testing.T) {
	for _, tt := range []struct {
		start time.Duration
		want  string
	}{{0, "100"}, {96026122 * time.Microsecond, "3.973878"}} {
		args := audioInputArgs(Input{AudioPath: "/a.mp4", AudioStart: tt.start, StartSec: 100, DurationSec: 30})
		if i := slices.Index(args, "-ss"); i < 0 || args[i+1] != tt.want {
			t.Errorf("audio from %v: args = %q, want -ss %s", tt.start, args, tt.want)
		}
	}
}

func TestBuildAudioArgsCopyAudioIntoM4A(t *testing.T) {
	args := buildAudioArgs("/cache/track-12.mp4", "/cache/track-12-audio.m4a")
	for _, want := range [][]string{
		{"-i", "/cache/track-12.mp4"},
		{"-map", "0:a:0"},
		{"-c:a", "copy"},
		{"-f", "ipod"},
	} {
		i := slices.Index(args, want[0])
		if i < 0 || i+1 >= len(args) || args[i+1] != want[1] {
			t.Fatalf("audio args missing %v: %#v", want, args)
		}
	}
	if args[len(args)-1] != "/cache/track-12-audio.m4a" {
		t.Fatalf("output path must be last for the .part rewrite: %#v", args)
	}
}

func TestDurationAwareCachePathsPreserveDefaultNames(t *testing.T) {
	b := &Builder{CacheDir: t.TempDir()}
	if got, want := b.cachePath("track", 12, 30), filepath.Join(b.CacheDir, "track-12.mp4"); got != want {
		t.Fatalf("default cache path = %q, want %q", got, want)
	}
	if got, want := b.cachePath("track", 12, 75), filepath.Join(b.CacheDir, "track-12-75s.mp4"); got != want {
		t.Fatalf("duration cache path = %q, want %q", got, want)
	}
	if got, want := b.audioCachePath("track", 12, 30), filepath.Join(b.CacheDir, "track-12-audio.m4a"); got != want {
		t.Fatalf("audio cache path = %q, want %q", got, want)
	}
	if got, want := b.storyBackgroundCachePath("track", 12, 75), filepath.Join(b.CacheDir, "track-12-75s-story-bg-v4.mp4"); got != want {
		t.Fatalf("story cache path = %q, want %q", got, want)
	}
}

func TestNormalizeDurationDefaultsAndCaps(t *testing.T) {
	if got := normalizeDurationSec(0); got != 30 {
		t.Fatalf("default duration = %d, want 30", got)
	}
	if got := normalizeDurationSec(121); got != 120 {
		t.Fatalf("capped duration = %d, want 120", got)
	}
	if got := normalizeDurationSec(3); got != 3 {
		t.Fatalf("short-track duration = %d, want 3", got)
	}
}

func TestPruneCacheRemovesOnlyStaleFiles(t *testing.T) {
	dir := t.TempDir()
	b := &Builder{CacheDir: dir}
	stale := filepath.Join(dir, "stale.mp4")
	fresh := filepath.Join(dir, "fresh.mp4")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	removed, err := b.PruneCache(24 * time.Hour)
	if err != nil || removed != 1 {
		t.Fatalf("PruneCache = %d, %v; want 1, nil", removed, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale file still present: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh file removed: %v", err)
	}
}

// A render runs inside singleflight's DoChan, which re-raises a panic on a
// goroutine of its own: unguarded, this test would crash the test binary.
func TestEnsureBuiltSurvivesPanickingRender(t *testing.T) {
	b := &Builder{CacheDir: t.TempDir()}
	in := Input{TrackID: "track", AudioPath: "/music/x.mp3", DurationSec: 30}
	_, err := b.ensureBuilt(context.Background(), in, "test", b.cachePath("track", 0, 30),
		func(context.Context, Input, string) error {
			var m map[string]int
			m["boom"]++ // assignment to entry in nil map
			return nil
		})
	if !errors.Is(err, safego.ErrPanicked) {
		t.Fatalf("err = %v, want safego.ErrPanicked", err)
	}
}

// The audio input is an untrusted upload: ffmpeg must not be free to pick a
// playlist demuxer or a network protocol for it.
func TestBuildArgsRestrictAudioInput(t *testing.T) {
	for name, args := range map[string][]string{
		"preview":      buildArgs(Input{AudioPath: "/music/x.mp3", CoverPath: "/c.jpg"}, "/out.mp4"),
		"preview-bare": buildArgs(Input{AudioPath: "/music/x.mp3"}, "/out.mp4"),
	} {
		audio := slices.Index(args, "/music/x.mp3")
		if audio < 1 || args[audio-1] != "-i" {
			t.Fatalf("%s: audio input not found: %#v", name, args)
		}
		// Options between the previous input and this -i apply to this input.
		prevInput := -1
		for i := audio - 2; i >= 0; i-- {
			if args[i] == "-i" {
				prevInput = i
				break
			}
		}
		opts := args[prevInput+1 : audio-1]
		for _, want := range []string{"-protocol_whitelist", "-format_whitelist"} {
			if !slices.Contains(opts, want) {
				t.Fatalf("%s: %s missing before the audio input: %#v", name, want, args)
			}
		}
	}
}

// The cover comes from storage or TIDAL's CDN as bytes a temp file's
// extension only guesses at: ffmpeg must not be free to read it as a
// playlist either.
func TestBuildArgsRestrictCoverInput(t *testing.T) {
	args := buildArgs(Input{AudioPath: "/music/x.mp3", CoverPath: "/c.jpg"}, "/out.mp4")
	cover := slices.Index(args, "/c.jpg")
	if cover < 1 || args[cover-1] != "-i" || slices.Index(args, "-i") != cover-1 {
		t.Fatalf("cover is not the first input: %#v", args)
	}
	opts := args[:cover-1]
	for _, want := range []string{"-protocol_whitelist", "-format_whitelist"} {
		if !slices.Contains(opts, want) {
			t.Fatalf("%s missing before the cover input: %#v", want, args)
		}
	}
}

// Every format a cover is stored or fetched in must still pass the cover
// input's demuxer whitelist and render.
func TestPreviewRendersEachCoverFormat(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	ffmpeg := func(args ...string) error {
		out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error"}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w (%s)", err, out)
		}
		return nil
	}
	audio := filepath.Join(dir, "tone.flac")
	if err := ffmpeg("-f", "lavfi", "-i", "sine=duration=6", "-c:a", "flac", audio); err != nil {
		t.Fatal(err)
	}
	// Noise, so the JPEG is cover-sized: ffmpeg only sniffs a JPEG whose
	// end it sees in its first probe read, and goes by extension otherwise.
	src := image.NewRGBA(image.Rect(0, 0, 256, 256))
	_, _ = rand.NewChaCha8([32]byte{}).Read(src.Pix)
	covers := map[string]func(io.Writer) error{
		// JPEG as ingest stores covers (image2, by extension, and jpeg_pipe
		// without one); PNG as older covers were kept, also under a .jpg
		// name, since temp files take the key's or URL's extension.
		"cover.jpg":     func(w io.Writer) error { return jpeg.Encode(w, src, nil) },
		"cover":         func(w io.Writer) error { return jpeg.Encode(w, src, nil) },
		"cover.png":     func(w io.Writer) error { return png.Encode(w, src) },
		"png-cover.jpg": func(w io.Writer) error { return png.Encode(w, src) },
	}
	paths := map[string]string{}
	for name, encode := range covers {
		var buf bytes.Buffer
		if err := encode(&buf); err != nil {
			t.Fatal(err)
		}
		paths[name] = filepath.Join(dir, name)
		if err := os.WriteFile(paths[name], buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	webp := filepath.Join(dir, "cover.webp")
	if err := ffmpeg("-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", "-c:v", "libwebp", webp); err != nil {
		t.Logf("skipping WebP: ffmpeg can't write it here: %v", err)
	} else {
		paths["cover.webp"] = webp
	}
	for name, path := range paths {
		b := &Builder{CacheDir: filepath.Join(dir, "cache-"+name)}
		out, err := b.EnsureBuilt(context.Background(), Input{TrackID: "t", AudioPath: audio, CoverPath: path, DurationSec: 5})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if st, err := os.Stat(out); err != nil || st.Size() == 0 {
			t.Errorf("%s: no preview written: %v", name, err)
		}
	}
}

// probe returns ffprobe's answer for one stream of a file.
func probe(t *testing.T, path, stream, entries string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-count_packets", "-select_streams", stream,
		"-show_entries", entries, "-of", "csv=p=0", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s: %v (%s)", path, err, out)
	}
	return strings.TrimSpace(string(out))
}

// A story is one still frame, so however long the clip, only one GOP may go
// through the encoder. The rest repeats it, and the preview's audio is copied.
func TestStoryEncodesOneGOP(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not available")
		}
	}
	dir := t.TempDir()
	// An ffmpeg that notes its arguments, one run per line.
	runs := filepath.Join(dir, "runs")
	wrapper := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\necho \"$*\" >> '" + runs + "'\nexec ffmpeg \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(dir, "tone.flac")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=duration=22",
		"-c:a", "flac", audio).CombinedOutput(); err != nil {
		t.Fatalf("%v (%s)", err, out)
	}
	photo := filepath.Join(dir, "photo.jpg")
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 90, 160)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(photo, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name                         string
		start, length                int
		wantSec, wantFrames, encoded int
	}{
		{"longer than a GOP", 1, 20, 20, 600, 250},
		{"shorter than a GOP", 1, 5, 5, 150, 150},
		{"cut short by the end of the track", 12, 30, 10, 300, 250},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &Builder{CacheDir: t.TempDir(), FFmpegPath: wrapper}
			in := Input{TrackID: "t", AudioPath: audio, StartSec: tt.start, DurationSec: tt.length}
			preview, err := b.EnsureBuilt(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(runs)
			fromPreview := in
			fromPreview.AudioPath = preview
			story, err := b.EnsureStoryBackgroundBuilt(context.Background(), fromPreview)
			if err != nil {
				t.Fatal(err)
			}
			custom := filepath.Join(b.CacheDir, "custom.mp4")
			if err := b.BuildCustomStoryBackground(context.Background(), in, CustomBackground{ImagePath: photo}, custom); err != nil {
				t.Fatal(err)
			}

			log, err := os.ReadFile(runs)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(log)), "\n")
			encode, mux := "-frames:v "+strconv.Itoa(tt.encoded)+" ", " -c copy "
			// The custom one cuts its own audio first.
			want := []string{encode, mux, "-r 1 ", encode, mux}
			if len(lines) != len(want) {
				t.Fatalf("ffmpeg ran %d times for two stories, want %d:\n%s", len(lines), len(want), log)
			}
			for i, line := range lines {
				if !strings.Contains(line, want[i]) {
					t.Errorf("run %d has no %q: %s", i, want[i], line)
				}
			}

			previewAudio := probe(t, preview, "a", "packet=size,pts_time")
			for name, path := range map[string]string{"generated": story, "custom": custom} {
				want := fmt.Sprintf("1080,1920,30/1,%d.000000,%d", tt.wantSec, tt.wantFrames)
				if got := probe(t, path, "v", "stream=width,height,avg_frame_rate,duration,nb_read_packets"); got != want {
					t.Errorf("%s: video = %s, want %s", name, got, want)
				}
				if got := probe(t, path, "a", "packet=size,pts_time"); got != previewAudio {
					t.Errorf("%s: audio differs from the preview's", name)
				}
			}
			left, err := os.ReadDir(b.CacheDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(left) != 3 {
				t.Errorf("cache holds %v, want the preview and two stories", left)
			}
		})
	}
}

// A render that fails or is canceled at any step leaves nothing behind. Files
// for custom stories have names of their own, so no later render would replace
// them.
func TestFailedRendersLeaveNoFiles(t *testing.T) {
	photo := filepath.Join(t.TempDir(), "photo.jpg")
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 90, 160)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(photo, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	in := Input{TrackID: "t", AudioPath: "/music/x.flac", DurationSec: 5}
	for _, render := range []struct {
		name  string
		steps int // ffmpeg runs
		build func(context.Context, *Builder) error
	}{
		{"preview", 1, func(ctx context.Context, b *Builder) error {
			_, err := b.EnsureBuilt(ctx, in)
			return err
		}},
		{"story", 2, func(ctx context.Context, b *Builder) error {
			_, err := b.EnsureStoryBackgroundBuilt(ctx, in)
			return err
		}},
		{"custom story", 3, func(ctx context.Context, b *Builder) error {
			return b.BuildCustomStoryBackground(ctx, in, CustomBackground{ImagePath: photo}, filepath.Join(b.CacheDir, "custom.mp4"))
		}},
	} {
		for step := 1; step <= render.steps; step++ {
			for _, end := range []string{"exit 1", "exec sleep 60"} {
				t.Run(fmt.Sprintf("%s step %d %s", render.name, step, end), func(t *testing.T) {
					// An ffmpeg that writes something every time and ends badly
					// at this step.
					dir := t.TempDir()
					runs := filepath.Join(dir, "runs")
					script := fmt.Sprintf("#!/bin/sh\nfor out; do :; done\necho x > \"$out\"\necho x >> '%s'\n[ $(wc -l < '%s') -lt %d ] && exit 0\n%s\n",
						runs, runs, step, end)
					ffmpeg := filepath.Join(dir, "ffmpeg")
					if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
						t.Fatal(err)
					}
					b := &Builder{CacheDir: t.TempDir(), FFmpegPath: ffmpeg}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					done := make(chan error, 1)
					go func() { done <- render.build(ctx, b) }()
					if end != "exit 1" {
						for {
							if ran, _ := os.ReadFile(runs); len(ran) == 2*step {
								break
							}
							time.Sleep(5 * time.Millisecond)
						}
						cancel()
					}
					if err := <-done; err == nil {
						t.Fatal("render succeeded")
					}
					// A canceled caller of a cached render stops waiting before
					// the render has cleaned up.
					var left []os.DirEntry
					for range 200 {
						if left, _ = os.ReadDir(b.CacheDir); len(left) == 0 {
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
					t.Errorf("left behind: %v", left)
				})
			}
		}
	}
}

// A cover that can't be read costs a preview its picture, not its sound, and
// doesn't keep ffmpeg busy until it is stopped.
func TestPreviewWithUnreadableCover(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not available")
		}
	}
	dir := t.TempDir()
	audio := filepath.Join(dir, "tone.flac")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=duration=6",
		"-c:a", "flac", audio).CombinedOutput(); err != nil {
		t.Fatalf("%v (%s)", err, out)
	}
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 90, 160))); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"readable":  picture.Bytes(),
		"empty":     nil,
		"no image":  []byte("not a picture"),
		"cut short": picture.Bytes()[:60],
	} {
		t.Run(name, func(t *testing.T) {
			cover := filepath.Join(t.TempDir(), "cover.jpg")
			if err := os.WriteFile(cover, data, 0o644); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), buildTimeout/2)
			defer cancel()
			b := &Builder{CacheDir: t.TempDir()}
			out, err := b.EnsureBuilt(ctx, Input{TrackID: "t", AudioPath: audio, CoverPath: cover, DurationSec: 5})
			if err != nil {
				t.Fatal(err)
			}
			if got := probe(t, out, "v", "stream=width,height,avg_frame_rate,nb_read_packets"); got != "720,720,1/1,5" {
				t.Errorf("video = %s, want 720,720,1/1,5", got)
			}
			if got := probe(t, out, "a", "stream=duration"); got != "5.000000" {
				t.Errorf("audio lasts %s, want 5.000000", got)
			}
		})
	}
}

func TestCenterSquareOddDimensions(t *testing.T) {
	for bounds, want := range map[image.Rectangle]image.Rectangle{
		image.Rect(40, 50, 141, 150): image.Rect(40, 50, 140, 150),
		image.Rect(40, 50, 140, 153): image.Rect(40, 51, 140, 151),
	} {
		if got := centerSquare(bounds); got != want {
			t.Errorf("centerSquare(%v) = %v, want %v", bounds, got, want)
		}
	}
}
