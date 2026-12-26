// Package preview builds variable-length MP4 snippets (album cover + audio slice)
// that Discord — and any chat app honoring og:video — can autoplay inline as
// link previews. Generation is lazy (first /api/public/previews/... request
// builds the file and caches it on disk), so tracks that are never shared
// cost nothing.
package preview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	_ "golang.org/x/image/webp"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"github.com/githubesson/lumen/internal/ffsafe"
	"github.com/githubesson/lumen/internal/imagesafe"
	"github.com/githubesson/lumen/internal/safego"
)

const (
	// MinimumPreviewDuration is the shortest selectable snippet for tracks
	// that are at least this long. Shorter tracks are shared in full.
	MinimumPreviewDuration = 5 * time.Second
	// DefaultPreviewDuration preserves the original share-link behaviour and
	// is also used by already-issued links that do not carry a duration.
	DefaultPreviewDuration = 30 * time.Second
	// MaximumPreviewDuration bounds generated media size and ffmpeg work.
	MaximumPreviewDuration = 120 * time.Second
)

// buildTimeout bounds a single ffmpeg invocation. The upper end of the
// selectable range is four times the original 30-second render, and story
// videos render substantially more frames than square previews.
const buildTimeout = 3 * time.Minute

const defaultFFmpegConcurrency = 2

var (
	defaultFFmpegSemOnce sync.Once
	defaultFFmpegSem     *semaphore.Weighted
)

// Builder owns the preview cache directory + an in-flight dedupe group so
// concurrent requests for the same (track, startSec, durationSec) only run
// ffmpeg once.
type Builder struct {
	// CacheDir is where generated MP4s live. Created on first use.
	CacheDir string
	// FFmpegPath is the path/name of the ffmpeg binary. Empty = "ffmpeg"
	// on $PATH (the backend container installs ffmpeg via apk).
	FFmpegPath string

	group singleflight.Group

	mu       sync.Mutex
	ensureOK bool // cached "CacheDir exists" to avoid mkdir on every call
}

// Input describes a single preview build request.
type Input struct {
	TrackID     string        // used to name the cache file
	AudioPath   string        // absolute path to the source audio file on disk
	AudioStart  time.Duration // where in the track AudioPath begins; zero unless it holds only part of the track
	CoverPath   string        // absolute path to the album cover image on disk; empty → no image (audio-only MP4, still works)
	StartSec    int           // seconds into the track at which the slice begins
	DurationSec int           // slice length; zero uses DefaultPreviewDuration
	Title       string        // optional; used by story renders
	Artist      string        // optional; used by story renders
}

// Crop is a normalized source-image rectangle. Values are fractions of the
// source image dimensions, where (0, 0, 1, 1) means the full image.
type Crop struct {
	X      float64
	Y      float64
	Width  float64
	Height float64
}

// CustomBackground describes a caller-supplied image to use as the 9:16 story
// video background.
type CustomBackground struct {
	ImagePath string
	Crop      Crop
}

// EnsureBuilt builds the preview MP4 for `in` if it isn't cached, and
// returns the path to the cached file. Safe for concurrent calls with the
// same input — only one ffmpeg process runs.
func (b *Builder) EnsureBuilt(ctx context.Context, in Input) (string, error) {
	in = normalizeInput(in)
	return b.ensureBuilt(ctx, in, "preview", b.cachePath(in.TrackID, in.StartSec, in.DurationSec), b.run)
}

// CachedPreview returns the path of an already-built preview MP4 for
// (trackID, startSec, durationSec), or ok=false when a build would be required. Lets
// callers skip materializing the audio source (expensive for streamed
// tracks) when the output is already on disk.
func (b *Builder) CachedPreview(trackID string, startSec, durationSec int) (string, bool) {
	return b.cachedOutput(b.cachePath(trackID, startSec, normalizeDurationSec(durationSec)))
}

// CachedStory is CachedPreview for the story variant.
func (b *Builder) CachedStory(trackID string, startSec, durationSec int) (string, bool) {
	return b.cachedOutput(b.storyCachePath(trackID, startSec, normalizeDurationSec(durationSec)))
}

// CachedStoryBackground is CachedPreview for the background-only story variant.
func (b *Builder) CachedStoryBackground(trackID string, startSec, durationSec int) (string, bool) {
	return b.cachedOutput(b.storyBackgroundCachePath(trackID, startSec, normalizeDurationSec(durationSec)))
}

func (b *Builder) cachedOutput(path string) (string, bool) {
	if b == nil || b.CacheDir == "" {
		return "", false
	}
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		return path, true
	}
	return "", false
}

// EnsureAudioBuilt extracts the audio of an already-built preview MP4
// (previewPath) into a standalone M4A, for "download audio" on the share page.
// It is a stream copy — a remux, not a second encode — and never needs the
// source audio, which for TIDAL tracks would mean another full download.
func (b *Builder) EnsureAudioBuilt(ctx context.Context, trackID string, startSec, durationSec int, previewPath string) (string, error) {
	in := normalizeInput(Input{
		TrackID:     trackID,
		AudioPath:   previewPath,
		StartSec:    startSec,
		DurationSec: durationSec,
	})
	return b.ensureBuilt(ctx, in, "audio", b.audioCachePath(in.TrackID, in.StartSec, in.DurationSec), b.runAudio)
}

// CachedAudio is CachedPreview for the extracted M4A.
func (b *Builder) CachedAudio(trackID string, startSec, durationSec int) (string, bool) {
	return b.cachedOutput(b.audioCachePath(trackID, startSec, normalizeDurationSec(durationSec)))
}

// EnsureStoryBuilt builds the Instagram-story-shaped MP4 for `in` if it isn't
// cached. The story variant is 1080x1920 with a textured color background,
// artwork card, title/artist text, and the same selected audio window.
// in.AudioPath is the window's preview MP4 (see EnsureBuilt), whose audio is
// copied, so a story needs neither the source audio nor a second encode of it.
func (b *Builder) EnsureStoryBuilt(ctx context.Context, in Input) (string, error) {
	in = normalizeInput(in)
	return b.ensureBuilt(ctx, in, "story-v12", b.storyCachePath(in.TrackID, in.StartSec, in.DurationSec), b.runStory)
}

// EnsureStoryBackgroundBuilt builds a background-only Instagram story MP4.
// The mobile app can pass this as backgroundVideo and render the sticker
// separately so text is not baked into the compressed video. in.AudioPath is
// the window's preview MP4, as for EnsureStoryBuilt.
func (b *Builder) EnsureStoryBackgroundBuilt(ctx context.Context, in Input) (string, error) {
	in = normalizeInput(in)
	return b.ensureBuilt(ctx, in, "story-bg-v4", b.storyBackgroundCachePath(in.TrackID, in.StartSec, in.DurationSec), b.runStoryBackground)
}

// BuildCustomStoryBackground builds a one-off background-only Instagram story
// MP4 from a caller-supplied image. The caller owns outPath and can remove it
// after streaming; this deliberately does not cache personal photo uploads.
func (b *Builder) BuildCustomStoryBackground(ctx context.Context, in Input, bg CustomBackground, outPath string) error {
	if b == nil || b.CacheDir == "" {
		return errors.New("preview builder not configured")
	}
	if in.TrackID == "" {
		return errors.New("track id required")
	}
	if in.AudioPath == "" {
		return errors.New("audio path required")
	}
	if bg.ImagePath == "" {
		return errors.New("background image required")
	}
	if outPath == "" {
		return errors.New("output path required")
	}
	if in.StartSec < 0 {
		in.StartSec = 0
	}
	in = normalizeInput(in)
	if err := b.ensureCacheDir(); err != nil {
		return err
	}
	return b.runCustomStoryBackground(ctx, in, bg, outPath)
}

func (b *Builder) ensureBuilt(
	ctx context.Context,
	in Input,
	kind string,
	outPath string,
	run func(context.Context, Input, string) error,
) (string, error) {
	if b == nil || b.CacheDir == "" {
		return "", errors.New("preview builder not configured")
	}
	if in.TrackID == "" {
		return "", errors.New("track id required")
	}
	if in.AudioPath == "" {
		return "", errors.New("audio path required")
	}
	if in.StartSec < 0 {
		in.StartSec = 0
	}
	if err := b.ensureCacheDir(); err != nil {
		return "", err
	}

	// Fast path: already built. stat is cheap compared to an ffmpeg run.
	if st, err := os.Stat(outPath); err == nil && st.Size() > 0 {
		return outPath, nil
	}

	key := kind + "|" + in.TrackID + "@" + strconv.Itoa(in.StartSec) + "+" + strconv.Itoa(in.DurationSec)
	ch := b.group.DoChan(key, func() (any, error) {
		// DoChan re-raises a panic on a goroutine nothing can recover, which
		// would take the whole process down with this one render.
		return safego.Call("preview build", func() (any, error) {
			// Re-check inside the singleflight in case another goroutine
			// finished the work between our stat and the singleflight entry.
			if st, err := os.Stat(outPath); err == nil && st.Size() > 0 {
				return outPath, nil
			}
			if err := run(ctx, in, outPath); err != nil {
				// Best-effort cleanup of partial output so the next call retries.
				_ = os.Remove(outPath)
				return "", err
			}
			return outPath, nil
		})
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		return res.Val.(string), nil
	}
}

// PruneCache deletes cached renders last written more than maxAge ago.
// Outputs are keyed by (track, start, duration) and any user can mint new
// share links, so without pruning the directory only ever grows; a pruned
// entry is rebuilt on its next request.
func (b *Builder) PruneCache(maxAge time.Duration) (int, error) {
	if b == nil || b.CacheDir == "" || maxAge <= 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(b.CacheDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(b.CacheDir, e.Name())); err == nil {
			removed++
		}
	}
	return removed, nil
}

func (b *Builder) ensureCacheDir() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ensureOK {
		return nil
	}
	if err := os.MkdirAll(b.CacheDir, 0o755); err != nil {
		return fmt.Errorf("create preview cache dir: %w", err)
	}
	b.ensureOK = true
	return nil
}

func (b *Builder) cachePath(trackID string, startSec, durationSec int) string {
	// Keep the original filename for 30-second clips so existing cache entries
	// remain useful after the duration parameter is introduced.
	name := trackID + "-" + strconv.Itoa(startSec) + durationCacheSuffix(durationSec) + ".mp4"
	return filepath.Join(b.CacheDir, name)
}

func (b *Builder) audioCachePath(trackID string, startSec, durationSec int) string {
	name := trackID + "-" + strconv.Itoa(startSec) + durationCacheSuffix(durationSec) + "-audio.m4a"
	return filepath.Join(b.CacheDir, name)
}

func (b *Builder) storyCachePath(trackID string, startSec, durationSec int) string {
	name := trackID + "-" + strconv.Itoa(startSec) + durationCacheSuffix(durationSec) + "-story-v12.mp4"
	return filepath.Join(b.CacheDir, name)
}

func (b *Builder) storyBackgroundCachePath(trackID string, startSec, durationSec int) string {
	name := trackID + "-" + strconv.Itoa(startSec) + durationCacheSuffix(durationSec) + "-story-bg-v4.mp4"
	return filepath.Join(b.CacheDir, name)
}

func normalizeInput(in Input) Input {
	in.DurationSec = normalizeDurationSec(in.DurationSec)
	return in
}

func normalizeDurationSec(durationSec int) int {
	if durationSec <= 0 {
		return int(DefaultPreviewDuration / time.Second)
	}
	return min(durationSec, int(MaximumPreviewDuration/time.Second))
}

func durationCacheSuffix(durationSec int) string {
	if durationSec == int(DefaultPreviewDuration/time.Second) {
		return ""
	}
	return "-" + strconv.Itoa(durationSec) + "s"
}

// run invokes ffmpeg. Uses a temp file next to the output so readers never
// see a truncated MP4 if ffmpeg is killed mid-write.
func (b *Builder) run(parent context.Context, in Input, outPath string) error {
	err := b.runFFmpeg(parent, buildArgs(in, outPath), outPath)
	// If ffmpeg gave up by itself (an exit code, not a signal), try without the
	// cover, in case that is what it can't read.
	var exit *exec.ExitError
	if in.CoverPath == "" || !errors.As(err, &exit) || exit.ExitCode() < 0 {
		return err
	}
	in.CoverPath = ""
	if b.runFFmpeg(parent, buildArgs(in, outPath), outPath) != nil {
		return err
	}
	slog.Warn("preview built without its unreadable cover", "track_id", in.TrackID, "err", err)
	return nil
}

func (b *Builder) runAudio(parent context.Context, in Input, outPath string) error {
	return b.runFFmpeg(parent, buildAudioArgs(in.AudioPath, outPath), outPath)
}

func (b *Builder) runStory(parent context.Context, in Input, outPath string) error {
	return b.runFrame(parent, in, outPath, func() (*image.RGBA, error) {
		return buildStoryFrame(parent, in)
	})
}

func (b *Builder) runStoryBackground(parent context.Context, in Input, outPath string) error {
	return b.runFrame(parent, in, outPath, func() (*image.RGBA, error) {
		return buildStoryBackgroundFrame(parent, in)
	})
}

func (b *Builder) runCustomStoryBackground(parent context.Context, in Input, bg CustomBackground, outPath string) error {
	// No cover: only the audio of this preview is used.
	in.CoverPath = ""
	previewPath := outPath + ".preview.mp4"
	defer os.Remove(previewPath)
	if err := b.run(parent, in, previewPath); err != nil {
		return err
	}
	in.AudioPath = previewPath
	return b.runFrame(parent, in, outPath, func() (*image.RGBA, error) {
		return buildCustomStoryBackgroundFrame(parent, bg)
	})
}

// runFrame renders a story video over the one still frame draw returns, with
// the audio of the preview MP4 at in.AudioPath. As every frame of the video is
// the same, only a single group of pictures (GOP) is encoded, beside outPath,
// and then repeated without encoding for as long as the audio lasts. Drawing is
// inside the ffmpeg slot because it costs CPU and memory like an encode does.
func (b *Builder) runFrame(parent context.Context, in Input, outPath string, draw func() (*image.RGBA, error)) error {
	return withFFmpegSlot(parent, func() error {
		img, err := draw()
		if err != nil {
			return err
		}
		gopPath := outPath + ".gop.mp4"
		defer os.Remove(gopPath)
		if err := b.ffmpeg(parent, buildStoryGOPArgs(img.Bounds(), in.DurationSec, gopPath), bytes.NewReader(img.Pix), gopPath); err != nil {
			return err
		}
		return b.ffmpeg(parent, buildStoryArgs(in, gopPath, outPath), nil, outPath)
	})
}

func (b *Builder) runFFmpeg(parent context.Context, args []string, outPath string) error {
	return withFFmpegSlot(parent, func() error {
		return b.ffmpeg(parent, args, nil, outPath)
	})
}

func withFFmpegSlot(ctx context.Context, run func() error) error {
	sem := defaultPreviewFFmpegSemaphore()
	if err := sem.Acquire(ctx, 1); err != nil {
		return err
	}
	defer sem.Release(1)
	return run()
}

// ffmpeg runs one ffmpeg command writing outPath, feeding it stdin if that
// isn't nil. Callers hold an ffmpeg slot.
func (b *Builder) ffmpeg(parent context.Context, args []string, stdin io.Reader, outPath string) error {
	ctx, cancel := context.WithTimeout(parent, buildTimeout)
	defer cancel()

	tmp := outPath + ".part"
	// In case a previous run was killed and left a .part behind.
	_ = os.Remove(tmp)
	// Once renamed it is gone; after a failure nothing else would remove it.
	defer os.Remove(tmp)
	args = rewriteOutputPath(args, outPath, tmp)

	bin := b.FFmpegPath
	if bin == "" {
		bin = "ffmpeg"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	// Suppress ffmpeg's huge stderr output; we only care about exit code.
	// Capture a small tail for error reporting if it fails.
	stderr := ffsafe.NewTail(2048)
	cmd.Stdin = stdin
	cmd.Stderr = stderr
	cmd.Stdout = io.Discard

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg failed: %w (stderr tail: %s)", err, stderr.String())
	}

	if st, err := os.Stat(tmp); err != nil {
		return fmt.Errorf("ffmpeg produced no output: %w", err)
	} else if st.Size() == 0 {
		return errors.New("ffmpeg produced empty output")
	}

	if err := os.Rename(tmp, outPath); err != nil {
		return fmt.Errorf("publish preview: %w", err)
	}
	return nil
}

func rewriteOutputPath(args []string, oldOutPath string, tmp string) []string {
	if len(args) == 0 || args[len(args)-1] != oldOutPath {
		return args
	}
	next := append([]string(nil), args[:len(args)-1]...)
	return append(next, tmp)
}

func defaultPreviewFFmpegSemaphore() *semaphore.Weighted {
	defaultFFmpegSemOnce.Do(func() {
		defaultFFmpegSem = semaphore.NewWeighted(defaultFFmpegConcurrency)
	})
	return defaultFFmpegSem
}

// buildArgs constructs the ffmpeg argv. Two input tracks (static image +
// audio slice) muxed to H.264/AAC MP4 at 720x720. 1 fps + -tune stillimage
// keeps the encoded video a few kilobytes; most of the MP4 size is audio.
func buildArgs(in Input, outPath string) []string {
	dur := strconv.Itoa(normalizeDurationSec(in.DurationSec))
	args := []string{
		"-y",
		"-hide_banner",
		"-loglevel", "error",
	}
	hasCover := in.CoverPath != ""
	if hasCover {
		args = append(args, "-framerate", "1")
		args = append(args, ffsafe.ImageInputArgs()...)
		args = append(args, "-i", in.CoverPath)
	}
	// Fast seek on the audio input via pre-input -ss. Accurate enough for
	// a short preview and much faster than post-input seeking on long files.
	args = append(args, audioInputArgs(in)...)
	if hasCover {
		// Video from input 0, audio from input 1.
		args = append(args,
			"-map", "0:v:0",
			"-map", "1:a:0",
			"-c:v", "libx264",
			"-pix_fmt", "yuv420p",
			"-tune", "stillimage",
			"-preset", "veryfast",
			"-vf", "scale=720:720:force_original_aspect_ratio=decrease,pad=720:720:(ow-iw)/2:(oh-ih)/2:color=black,setsar=1,"+
				// Repeating the decoded picture, not the input: ffmpeg would
				// read one it can't decode over and over until buildTimeout.
				"loop=loop=-1:size=1:start=0",
			"-r", "1",
		)
	} else {
		// Audio-only (no cover available). Produce a tiny black frame so
		// Discord still treats it as an og:video.
		args = append(args,
			"-f", "lavfi",
			"-i", "color=c=black:s=720x720:r=1",
			"-map", "1:v:0",
			"-map", "0:a:0",
			"-c:v", "libx264",
			"-pix_fmt", "yuv420p",
			"-tune", "stillimage",
			"-preset", "veryfast",
			"-r", "1",
		)
	}
	args = append(args,
		"-c:a", "aac",
		"-b:a", "128k",
		"-ac", "2",
		"-shortest",
		"-t", dur,
		"-movflags", "+faststart",
		// Force MP4 muxer explicitly. The output path is a `.part` temp
		// during write, and ffmpeg refuses to auto-detect the format from
		// that extension.
		"-f", "mp4",
		outPath,
	)
	return args
}

// buildAudioArgs copies the AAC track out of a preview MP4 into an M4A.
func buildAudioArgs(previewPath string, outPath string) []string {
	return []string{
		"-y",
		"-hide_banner",
		"-loglevel", "error",
		"-i", previewPath,
		"-map", "0:a:0",
		"-vn",
		"-c:a", "copy",
		"-movflags", "+faststart",
		// The ipod muxer writes an .m4a (M4A brand). Forced for the same
		// reason as the MP4 muxer above: the output path ends in `.part`.
		"-f", "ipod",
		outPath,
	}
}

// audioInputArgs reads the selected window of the source audio.
func audioInputArgs(in Input) []string {
	start := time.Duration(in.StartSec)*time.Second - in.AudioStart
	args := []string{
		"-ss", strconv.FormatFloat(start.Seconds(), 'f', -1, 64),
		"-t", strconv.Itoa(normalizeDurationSec(in.DurationSec)),
	}
	args = append(args, ffsafe.InputArgs()...)
	return append(args, "-i", in.AudioPath)
}

const (
	storyFPS = 30
	storyGOP = 250 // frames per keyframe, x264's default
)

// buildStoryGOPArgs encodes one GOP of a still frame that arrives as raw RGBA
// on stdin. What shapes the keyframe is set as high as it goes; what looks
// for motion or a better frame order is off, as there is none to find. The
// constant quantizer needs no lookahead, which would hold 50 frames in
// memory, and without B-frames the GOP can be repeated and cut anywhere.
func buildStoryGOPArgs(frame image.Rectangle, durationSec int, outPath string) []string {
	return []string{
		"-y",
		"-hide_banner",
		"-loglevel", "error",
		"-f", "rawvideo",
		"-pixel_format", "rgba",
		"-video_size", strconv.Itoa(frame.Dx()) + "x" + strconv.Itoa(frame.Dy()),
		"-framerate", strconv.Itoa(storyFPS),
		"-i", "pipe:0",
		// Convert the frame once and give the encoder that one every time.
		"-vf", "format=yuv420p,loop=loop=-1:size=1:start=0",
		"-frames:v", strconv.Itoa(min(storyGOP, storyFPS*normalizeDurationSec(durationSec))),
		"-c:v", "libx264",
		"-profile:v", "high",
		"-preset", "slow",
		"-tune", "stillimage",
		"-qp", "4",
		"-g", strconv.Itoa(storyGOP),
		"-bf", "0",
		"-refs", "1",
		"-me_method", "dia",
		"-weightp", "0",
		"-rc-lookahead", "0",
		// By default x264's memory grows with the number of cores.
		"-threads", "4",
		"-f", "mp4",
		outPath,
	}
}

// buildStoryArgs repeats the GOP in gopPath under the audio of the preview MP4
// at in.AudioPath. Both are copied, which also keeps them in step as they are
// read: with audio still to be encoded, ffmpeg can be so far ahead with the
// video by the time the audio ends that -shortest cuts it too late.
func buildStoryArgs(in Input, gopPath, outPath string) []string {
	return []string{
		"-y",
		"-hide_banner",
		"-loglevel", "error",
		"-i", in.AudioPath,
		"-stream_loop", "-1",
		"-i", gopPath,
		"-map", "1:v:0",
		"-map", "0:a:0",
		"-c", "copy",
		"-t", strconv.Itoa(normalizeDurationSec(in.DurationSec)),
		"-shortest",
		"-movflags", "+faststart",
		"-f", "mp4",
		outPath,
	}
}

func buildStoryFrame(ctx context.Context, in Input) (*image.RGBA, error) {
	img, err := buildStoryBackgroundFrame(ctx, in)
	if err != nil {
		return nil, err
	}
	drawStoryCard(ctx, img, in)
	return img, nil
}

func buildStoryBackgroundFrame(ctx context.Context, in Input) (*image.RGBA, error) {
	const (
		w = 1080
		h = 1920
	)
	img := image.NewRGBA(image.Rect(0, 0, w, h))

	if !withImageFile(ctx, in.CoverPath, func(cover image.Image) {
		drawSampledStoryBackground(ctx, img, cover)
	}) {
		drawStoryGradientBackground(img, in)
	}

	return img, nil
}

func buildCustomStoryBackgroundFrame(ctx context.Context, bg CustomBackground) (*image.RGBA, error) {
	const (
		w = 1080
		h = 1920
	)
	src, release, err := decodeImageFile(ctx, bg.ImagePath)
	if err != nil {
		return nil, err
	}
	defer release()
	srcRect := normalizedCropRect(src.Bounds(), bg.Crop)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, srcRect, xdraw.Over, nil)
	return dst, nil
}

func normalizedCropRect(bounds image.Rectangle, crop Crop) image.Rectangle {
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 {
		return bounds
	}

	x := clamp01(crop.X)
	y := clamp01(crop.Y)
	cw := clamp01(crop.Width)
	ch := clamp01(crop.Height)
	if cw <= 0 || ch <= 0 {
		return centerAspectCrop(bounds, 9.0/16.0)
	}
	targetNormAspect := (9.0 / 16.0) * float64(h) / float64(w)
	if current := cw / ch; current > targetNormAspect {
		next := ch * targetNormAspect
		x += (cw - next) / 2
		cw = next
	} else if current < targetNormAspect {
		next := cw / targetNormAspect
		y += (ch - next) / 2
		ch = next
	}
	if x+cw > 1 {
		x = max(0, 1-cw)
	}
	if y+ch > 1 {
		y = max(0, 1-ch)
	}

	minX := bounds.Min.X + int(math.Round(x*float64(w)))
	minY := bounds.Min.Y + int(math.Round(y*float64(h)))
	maxX := bounds.Min.X + int(math.Round((x+cw)*float64(w)))
	maxY := bounds.Min.Y + int(math.Round((y+ch)*float64(h)))
	if maxX <= minX || maxY <= minY {
		return centerAspectCrop(bounds, 9.0/16.0)
	}
	return image.Rect(minX, minY, min(maxX, bounds.Max.X), min(maxY, bounds.Max.Y))
}

func centerAspectCrop(bounds image.Rectangle, aspect float64) image.Rectangle {
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 || aspect <= 0 {
		return bounds
	}
	srcAspect := float64(w) / float64(h)
	if srcAspect > aspect {
		nextW := max(1, int(math.Round(float64(h)*aspect)))
		x0 := bounds.Min.X + (w-nextW)/2
		return image.Rect(x0, bounds.Min.Y, x0+nextW, bounds.Max.Y)
	}
	nextH := max(1, int(math.Round(float64(w)/aspect)))
	y0 := bounds.Min.Y + (h-nextH)/2
	return image.Rect(bounds.Min.X, y0, bounds.Max.X, y0+nextH)
}

func drawSampledStoryBackground(ctx context.Context, dst *image.RGBA, cover image.Image) {
	drawBGGenBackground(ctx, dst, cover, 7)
}

func drawStoryGradientBackground(dst *image.RGBA, in Input) {
	bounds := dst.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	palette := gradientStoryPalette()
	rng := seededFloat(in.TrackID)
	noiseSeed := hashSeed(in.TrackID)
	for y := 0; y < h; y++ {
		fy := float64(y) / float64(h)
		for x := 0; x < w; x++ {
			fx := float64(x) / float64(w)
			c := palette.base
			c = mixRGB(c, palette.a, radial(fx, fy, 0.15+rng*0.08, 0.42, 0.55, 0.82), 0.92)
			c = mixRGB(c, palette.b, radial(fx, fy, 0.83, 0.09+rng*0.08, 0.62, 0.42), 0.78)
			c = mixRGB(c, palette.a2, radial(fx, fy, 0.62, 0.52, 0.72, 0.66), 0.62)
			c = mixRGB(c, palette.b2, radial(fx, fy, 0.55, 0.91, 0.66, 0.55), 0.5)
			texture := 0.045*math.Sin(float64(x)*0.015+float64(y)*0.002) +
				0.026*math.Sin(float64(x)*0.004-float64(y)*0.018) +
				0.018*hashNoise(x, y, noiseSeed)
			c = adjustRGB(c, texture)
			dst.SetRGBA(x, y, color.RGBA{R: byte(clamp255(c.r)), G: byte(clamp255(c.g)), B: byte(clamp255(c.b)), A: 255})
		}
	}
}

func drawStoryCard(ctx context.Context, dst *image.RGBA, in Input) {
	scale := max(1, dst.Bounds().Dx()/1080)
	sc := func(v int) int { return v * scale }

	cardW := sc(720)
	cardH := sc(925)
	cardX := (dst.Bounds().Dx() - cardW) / 2
	cardY := (dst.Bounds().Dy() - cardH) / 2
	cardR := sc(34)
	cardPad := sc(45)
	coverSize := cardW - cardPad*2
	coverX := cardX + cardPad
	coverY := cardY + cardPad
	coverR := sc(9)
	textX := coverX
	textTop := coverY + coverSize + sc(31)
	textW := coverSize
	artistTop := textTop + sc(58)
	brandTop := artistTop + sc(76)

	drawRoundedRect(dst, cardX, cardY, cardW, cardH, cardR, color.RGBA{255, 255, 255, 255})

	if !withImageFile(ctx, in.CoverPath, func(cover image.Image) {
		drawRoundedImage(dst, cover, coverX, coverY, coverSize, coverSize, coverR)
	}) {
		drawRoundedRect(dst, coverX, coverY, coverSize, coverSize, coverR, color.RGBA{232, 233, 238, 255})
	}

	titleFace, titleErr := storyFontFace([]string{
		"SF-Pro-Display-Bold.otf",
		"SF-Pro-Text-Bold.otf",
		"DejaVuSans-Bold.ttf",
	}, float64(sc(50)))
	artistFace, artistErr := storyFontFace([]string{
		"SF-Pro-Text-Regular.otf",
		"SF-Pro-Display-Regular.otf",
		"DejaVuSans.ttf",
	}, float64(sc(44)))
	brandFace, brandErr := storyFontFace([]string{
		"SF-Pro-Text-Semibold.otf",
		"SF-Pro-Display-Semibold.otf",
		"DejaVuSans-Bold.ttf",
	}, float64(sc(36)))
	if titleErr != nil || artistErr != nil || brandErr != nil {
		return
	}

	title := defaultString(in.Title, "Untitled track")
	artist := defaultString(in.Artist, "Unknown artist")
	drawTextTop(dst, titleFace, ellipsizeText(titleFace, title, textW), textX, textTop, color.RGBA{5, 5, 5, 255})
	drawTextTop(dst, artistFace, ellipsizeText(artistFace, artist, textW), textX, artistTop, color.RGBA{16, 16, 20, 255})
	drawLumenBrand(dst, brandFace, textX, brandTop)
}

func drawRoundedImage(dst *image.RGBA, src image.Image, x, y, w, h, r int) {
	square := centerSquare(src.Bounds())
	scaled := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), src, square, xdraw.Over, nil)
	for py := 0; py < h; py++ {
		for px := 0; px < w; px++ {
			if !insideRoundedRect(px, py, w, h, r) {
				continue
			}
			dst.SetRGBA(x+px, y+py, scaled.RGBAAt(px, py))
		}
	}
}

func centerSquare(r image.Rectangle) image.Rectangle {
	w := r.Dx()
	h := r.Dy()
	if w == h {
		return r
	}
	if w > h {
		d := (w - h) / 2
		return image.Rect(r.Min.X+d, r.Min.Y, r.Max.X-d, r.Max.Y)
	}
	d := (h - w) / 2
	return image.Rect(r.Min.X, r.Min.Y+d, r.Max.X, r.Max.Y-d)
}

func drawRoundedRect(dst *image.RGBA, x, y, w, h, r int, c color.RGBA) {
	bounds := dst.Bounds()
	minX := max(x, bounds.Min.X)
	minY := max(y, bounds.Min.Y)
	maxX := min(x+w, bounds.Max.X)
	maxY := min(y+h, bounds.Max.Y)
	for py := minY; py < maxY; py++ {
		for px := minX; px < maxX; px++ {
			if insideRoundedRect(px-x, py-y, w, h, r) {
				blendRGBA(dst, px, py, c)
			}
		}
	}
}

func insideRoundedRect(px, py, w, h, r int) bool {
	if px < 0 || py < 0 || px >= w || py >= h {
		return false
	}
	if r <= 0 {
		return true
	}
	cx := px
	if px >= w-r {
		cx = w - px - 1
	}
	cy := py
	if py >= h-r {
		cy = h - py - 1
	}
	if cx >= r || cy >= r {
		return true
	}
	dx := float64(r - cx - 1)
	dy := float64(r - cy - 1)
	return dx*dx+dy*dy <= float64(r*r)
}

func blendRGBA(dst *image.RGBA, x, y int, src color.RGBA) {
	if src.A == 255 {
		dst.SetRGBA(x, y, src)
		return
	}
	if src.A == 0 {
		return
	}
	d := dst.RGBAAt(x, y)
	a := float64(src.A) / 255
	dst.SetRGBA(x, y, color.RGBA{
		R: uint8(float64(src.R)*a + float64(d.R)*(1-a)),
		G: uint8(float64(src.G)*a + float64(d.G)*(1-a)),
		B: uint8(float64(src.B)*a + float64(d.B)*(1-a)),
		A: 255,
	})
}

func storyFontFace(names []string, size float64) (font.Face, error) {
	path, err := storyFontFile(names)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	tt, err := opentype.Parse(data)
	if err != nil {
		return nil, err
	}
	return opentype.NewFace(tt, &opentype.FaceOptions{
		Size:    size,
		DPI:     72,
		Hinting: font.HintingFull,
	})
}

func drawTextTop(dst *image.RGBA, face font.Face, text string, x, y int, c color.RGBA) {
	d := &font.Drawer{
		Dst:  dst,
		Src:  image.NewUniform(c),
		Face: face,
		Dot:  fixed.P(x, y+face.Metrics().Ascent.Ceil()),
	}
	d.DrawString(text)
}

func ellipsizeText(face font.Face, text string, maxWidth int) string {
	text = strings.TrimSpace(text)
	width := font.MeasureString(face, text)
	if width.Ceil() <= maxWidth {
		return text
	}

	// Undo one step of font.MeasureString per rune. Kerning with the first
	// dot can make a longer prefix fit even when a shorter one doesn't.
	const suffix = "..."
	dots := font.MeasureString(face, suffix)
	runes := []rune(text)
	for i := len(runes) - 1; i > 0; i-- {
		left, right := runes[i-1], runes[i]
		advance, _ := face.GlyphAdvance(right)
		width -= face.Kern(left, right) + advance
		if (width + face.Kern(left, '.') + dots).Ceil() <= maxWidth {
			return string(runes[:i]) + suffix
		}
	}
	return suffix
}

func textWidth(face font.Face, text string) int {
	d := &font.Drawer{Face: face}
	return d.MeasureString(text).Ceil()
}

func drawLumenBrand(dst *image.RGBA, face font.Face, x, y int) {
	scale := max(1, dst.Bounds().Dx()/1080)
	sc := func(v int) int { return v * scale }
	gray := color.RGBA{188, 190, 196, 255}
	drawLumenWaveform(dst, x, y+sc(11), scale, gray)
	drawTextTop(dst, face, "Lumen", x+sc(54), y, gray)
}

func drawLumenWaveform(dst *image.RGBA, x, y int, scale int, c color.RGBA) {
	sc := func(v int) int { return v * scale }
	points := []image.Point{
		{X: x + sc(1), Y: y + sc(18)},
		{X: x + sc(6), Y: y + sc(18)},
		{X: x + sc(10), Y: y + sc(8)},
		{X: x + sc(16), Y: y + sc(30)},
		{X: x + sc(23), Y: y + sc(3)},
		{X: x + sc(31), Y: y + sc(34)},
		{X: x + sc(38), Y: y + sc(14)},
		{X: x + sc(43), Y: y + sc(18)},
	}
	for i := 1; i < len(points); i++ {
		drawThickLine(dst, points[i-1], points[i], sc(5), c)
	}
}

func drawThickLine(dst *image.RGBA, a, b image.Point, radius int, c color.RGBA) {
	dx := b.X - a.X
	dy := b.Y - a.Y
	steps := max(absInt(dx), absInt(dy))
	if steps == 0 {
		drawDisc(dst, a.X, a.Y, radius, c)
		return
	}
	for i := 0; i <= steps; i++ {
		t := float64(i) / float64(steps)
		x := int(math.Round(float64(a.X) + float64(dx)*t))
		y := int(math.Round(float64(a.Y) + float64(dy)*t))
		drawDisc(dst, x, y, radius, c)
	}
}

func drawDisc(dst *image.RGBA, cx, cy, radius int, c color.RGBA) {
	bounds := dst.Bounds()
	r2 := radius * radius
	for y := cy - radius; y <= cy+radius; y++ {
		if y < bounds.Min.Y || y >= bounds.Max.Y {
			continue
		}
		for x := cx - radius; x <= cx+radius; x++ {
			if x < bounds.Min.X || x >= bounds.Max.X {
				continue
			}
			dx := x - cx
			dy := y - cy
			if dx*dx+dy*dy <= r2 {
				blendRGBA(dst, x, y, c)
			}
		}
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

type rgbf struct{ r, g, b float64 }

type storyPalette struct {
	base rgbf
	a    rgbf
	a2   rgbf
	b    rgbf
	b2   rgbf
}

// gradientStoryPalette colors the gradient drawn when the cover is missing or
// doesn't decode, so it has no colors to take from the cover.
func gradientStoryPalette() storyPalette {
	a := rgbf{44, 70, 170}
	b := rgbf{170, 30, 145}
	return storyPalette{
		base: rgbf{28, 28, 45},
		a:    a,
		a2:   mixRGB(a, rgbf{35, 120, 220}, 0.35, 1),
		b:    b,
		b2:   mixRGB(b, rgbf{220, 50, 170}, 0.35, 1),
	}
}

// decodeImageFile decodes the image at path within the shared decode budget
// (see imagesafe.Decode); call release once done with the image.
func decodeImageFile(ctx context.Context, path string) (img image.Image, release func(), err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, func() {}, err
	}
	defer f.Close()
	return imagesafe.Decode(ctx, f)
}

// withImageFile passes the image at path to draw, and reports whether it
// decoded. Its share of the decode budget is returned when draw does, so a
// caller drawing several images holds one share at a time.
func withImageFile(ctx context.Context, path string, draw func(image.Image)) bool {
	img, release, err := decodeImageFile(ctx, path)
	if err != nil {
		return false
	}
	defer release()
	draw(img)
	return true
}

func seededFloat(seed string) float64 {
	return float64(hashSeed(seed)%10000) / 10000
}

func hashSeed(seed string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	return h.Sum32()
}

func radial(x, y, cx, cy, rx, ry float64) float64 {
	if rx <= 0 || ry <= 0 {
		return 0
	}
	dx := (x - cx) / rx
	dy := (y - cy) / ry
	d := math.Sqrt(dx*dx + dy*dy)
	if d >= 1 {
		return 0
	}
	t := 1 - d
	return t * t * (3 - 2*t)
}

func mixRGB(a, b rgbf, amount, opacity float64) rgbf {
	t := clamp01(amount * opacity)
	return rgbf{
		r: a.r + (b.r-a.r)*t,
		g: a.g + (b.g-a.g)*t,
		b: a.b + (b.b-a.b)*t,
	}
}

func adjustRGB(c rgbf, amount float64) rgbf {
	d := amount * 255
	return rgbf{r: c.r + d, g: c.g + d*0.86, b: c.b + d*1.08}
}

func hashNoise(x, y int, seed uint32) float64 {
	n := uint32(x)*374761393 + uint32(y)*668265263 + seed*2246822519
	n = (n ^ (n >> 13)) * 1274126177
	n ^= n >> 16
	return float64(n%2001)/1000 - 1
}

func defaultString(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func storyFontFile(names []string) (string, error) {
	var dirs []string
	if dir := strings.TrimSpace(os.Getenv("STORY_FONT_DIR")); dir != "" {
		dirs = append(dirs, dir)
	}
	dirs = append(dirs,
		"/app/fonts",                       // optional deploy mount for SF Pro
		"/usr/share/fonts/sf-pro",          // optional system install
		"/usr/share/fonts/dejavu",          // Alpine font-dejavu
		"/usr/share/fonts/truetype/dejavu", // Debian/Ubuntu fonts-dejavu
		"/usr/share/fonts/TTF",             // common fallback in small images
	)
	for _, dir := range dirs {
		for _, name := range names {
			path := filepath.Join(dir, name)
			if st, err := os.Stat(path); err == nil && !st.IsDir() {
				return path, nil
			}
		}
	}
	return "", fmt.Errorf("none of the story fonts were found: %s", strings.Join(names, ", "))
}
