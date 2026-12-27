// Package audiofile identifies local recordings for ingest and library maintenance.
package audiofile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/githubesson/lumen/internal/ffsafe"
)

const (
	ffmpegHashTimeout  = 45 * time.Second
	subprocessOutLimit = 64 * 1024
	subprocessErrTail  = 4 * 1024
)

// Identity records the preferred audio hash and the evidence available when
// ffmpeg cannot read a stream. File is empty for MP3 and FLAC. Media covers
// every mdat payload of an MP4, so it survives edits to the other boxes.
type Identity struct {
	Audio    string
	File     string
	Media    string
	Fallback bool

	// LegacyM4A is the old tag.Sum value only when it covered all media.
	// Never use it to identify a new recording.
	LegacyM4A string
}

// Identify reads the audio identity and its fallback for a library import.
func Identify(ctx context.Context, path string) (Identity, error) {
	return identify(ctx, path, true)
}

// Check avoids reading the whole file again when ffmpeg works.
func Check(ctx context.Context, path string) (Identity, error) {
	return identify(ctx, path, false)
}

func identify(ctx context.Context, path string, rememberFile bool) (Identity, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Identity{}, err
	}
	if sum, err := nativeAudioSHA256(ctx, path); !errors.Is(err, errFormatUnsupportedNative) {
		return Identity{Audio: sum}, err
	}
	var id Identity
	if ffsafe.HasFFmpeg() {
		sum, err := ffmpegAudioSHA256(ctx, path)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Identity{}, err
		}
		if err == nil {
			id.Audio = sum
			if !rememberFile {
				return id, nil
			}
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return Identity{}, err
	}
	defer f.Close()
	h := sha256.New()
	r := &hashReadSeeker{ctx: ctx, ReadSeeker: f}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4a", ".mp4":
		id.Media, id.LegacyM4A, err = mp4Media(io.TeeReader(r, h))
	default:
		_, err = io.Copy(h, r)
	}
	if err != nil {
		return Identity{}, err
	}
	id.File = hex.EncodeToString(h.Sum(nil))
	if id.Audio == "" {
		id.Fallback = true
		id.Audio = id.Media
		if id.Audio == "" {
			id.Audio = id.File
		}
	}
	return id, nil
}

var errFormatUnsupportedNative = errors.New("no native audio-hash for this extension")

func nativeAudioSHA256(ctx context.Context, path string) (string, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return mp3AudioSHA256(ctx, path)
	case ".flac":
		return flacAudioSHA256(ctx, path)
	default:
		return "", errFormatUnsupportedNative
	}
}

// mp3AudioSHA256 hashes an MP3's audio-frame region: the file with any leading
// ID3v2 tag and any trailing ID3v1 / APE / Lyrics3 tag sliced off. The bytes
// in between are concatenated MPEG audio frames — the same bytes ffmpeg emits
// in `-c copy -f hash`.
func mp3AudioSHA256(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start, end, err := MP3AudioBounds(ctx, f, info.Size())
	if err != nil {
		return "", fmt.Errorf("mp3 %s: %w", path, err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, &hashReadSeeker{ctx: ctx, ReadSeeker: io.NewSectionReader(f, start, end-start)}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// MP3AudioBounds returns the [start, end) byte range covering the MPEG audio
// frames inside an MP3 file — i.e. the file with any leading ID3v2 header and
// any trailing ID3v1 / APE / Lyrics3 tag sliced off. Shared by the SHA hasher
// and the duration probe so both agree on where the audio stream lives.
func MP3AudioBounds(ctx context.Context, f *os.File, size int64) (start, end int64, err error) {
	start, end = LeadingID3v2Size(f), size

	// Trailing tags, walking backwards: [APE] [Lyrics3] [ID3v1]. Any of
	// the three can be absent; detect, trim, repeat.
	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		if end-start >= 128 {
			tail := make([]byte, 128)
			if _, rerr := f.ReadAt(tail, end-128); rerr == nil && bytes.Equal(tail[:3], []byte("TAG")) {
				end -= 128
				continue
			}
		}
		if end-start >= 32 {
			tail := make([]byte, 32)
			if _, rerr := f.ReadAt(tail, end-32); rerr == nil && bytes.Equal(tail[:8], []byte("APETAGEX")) {
				apeSize := int64(binary.LittleEndian.Uint32(tail[12:16]))
				flags := binary.LittleEndian.Uint32(tail[20:24])
				if apeSize < 32 {
					return 0, 0, fmt.Errorf("invalid APE footer size: %d", apeSize)
				}
				if flags&(1<<31) != 0 {
					apeSize += 32
				}
				if apeSize > end-start {
					return 0, 0, fmt.Errorf("APE tag exceeds remaining file bounds")
				}
				end -= apeSize
				continue
			}
		}
		if end-start >= 15 {
			tail := make([]byte, 15)
			if _, rerr := f.ReadAt(tail, end-15); rerr == nil && bytes.Equal(tail[6:], []byte("LYRICS200")) {
				if n, ok := parseASCIIInt(tail[:6]); ok {
					end -= int64(n) + 15
					continue
				}
			}
		}
		break
	}
	if start >= end {
		return 0, 0, fmt.Errorf("tag headers left no audio bytes (start=%d end=%d)", start, end)
	}
	return start, end, nil
}

// flacAudioSHA256 hashes the audio frames of a FLAC file — everything after
// the "fLaC" magic and the metadata block chain. Metadata blocks (including
// VORBIS_COMMENT and PICTURE, which are the "tags") are skipped; the audio
// frame stream at the end is hashed. Trailing ID3v1 is tolerated but rare.
func flacAudioSHA256(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()

	// Tolerate a leading ID3v2 tag (some FLAC files carry one even though
	// the spec frowns on it).
	off := LeadingID3v2Size(f)
	magic := make([]byte, 4)
	if _, err := f.ReadAt(magic, off); err != nil {
		return "", err
	}
	if string(magic) != "fLaC" {
		return "", fmt.Errorf("flac %s: missing fLaC magic at offset %d", path, off)
	}
	off += 4

	// Metadata-block header: 1 byte (bit7=last, bits6-0=type), 3 bytes BE
	// size. Keep reading until the last-block flag.
	mbh := make([]byte, 4)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, err := f.ReadAt(mbh, off); err != nil {
			return "", err
		}
		last := mbh[0]&0x80 != 0
		bodySize := int64(mbh[1])<<16 | int64(mbh[2])<<8 | int64(mbh[3])
		off += 4 + bodySize
		if last {
			break
		}
	}

	end := size
	// Optional trailing ID3v1 (not part of the FLAC spec but seen in the wild).
	if end-off >= 128 {
		tail := make([]byte, 128)
		if _, err := f.ReadAt(tail, end-128); err == nil && bytes.Equal(tail[:3], []byte("TAG")) {
			end -= 128
		}
	}

	if off >= end {
		return "", fmt.Errorf("flac %s: metadata chain consumed all bytes", path)
	}
	h := sha256.New()
	if _, err := io.Copy(h, &hashReadSeeker{ctx: ctx, ReadSeeker: io.NewSectionReader(f, off, end-off)}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// LeadingID3v2Size includes the 10-byte ID3v2 header and optional v2.4
// footer, both excluded from the syncsafe size in the header.
func LeadingID3v2Size(f *os.File) int64 {
	hdr := make([]byte, 10)
	if n, _ := f.ReadAt(hdr, 0); n != 10 || !bytes.Equal(hdr[:3], []byte("ID3")) {
		return 0
	}
	size := 10 + int64(syncsafe28(hdr[6:10]))
	if hdr[5]&0x10 != 0 {
		size += 10
	}
	return size
}

// syncsafe28 decodes a 4-byte syncsafe integer (7 bits per byte, MSB zero).
func syncsafe28(b []byte) uint32 {
	return uint32(b[0]&0x7f)<<21 | uint32(b[1]&0x7f)<<14 | uint32(b[2]&0x7f)<<7 | uint32(b[3]&0x7f)
}

func parseASCIIInt(b []byte) (int, bool) {
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

// ffmpegAudioSHA256 shells out to ffmpeg to stream-copy just the audio packets
// (no decode) into ffmpeg's hash muxer. Output looks like "SHA256=<hex>\n".
func ffmpegAudioSHA256(parent context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, ffmpegHashTimeout)
	defer cancel()

	args := append([]string{"-nostdin", "-v", "error"}, ffsafe.InputArgs()...)
	args = append(args,
		"-i", path,
		"-map", "0:a",
		"-c", "copy",
		"-f", "hash", "-hash", "sha256",
		"-",
	)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	out, err := RunMediaCommand(ctx, cmd, "ffmpeg hash")
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(out))
	_, sum, ok := strings.Cut(s, "=")
	if !ok || sum == "" {
		return "", fmt.Errorf("unexpected ffmpeg hash output: %q", s)
	}
	return strings.ToLower(sum), nil
}

// RunMediaCommand collects bounded output from ffmpeg or ffprobe.
func RunMediaCommand(ctx context.Context, cmd *exec.Cmd, label string) ([]byte, error) {
	out := &boundedBytes{max: subprocessOutLimit}
	stderr := ffsafe.NewTail(subprocessErrTail)
	cmd.Stdout = out
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", label, ctx.Err())
		}
		return nil, fmt.Errorf("%s: %w (stderr tail=%s)", label, err, strings.TrimSpace(stderr.String()))
	}
	if out.truncated {
		return nil, fmt.Errorf("%s output exceeded %d bytes", label, subprocessOutLimit)
	}
	return out.buf, nil
}

// boundedBytes is an io.Writer that keeps the first max bytes and discards
// anything after that. Callers can reject truncated output after the process
// exits without ever retaining unbounded subprocess output in memory.
type boundedBytes struct {
	max       int
	buf       []byte
	truncated bool
}

func (b *boundedBytes) Write(p []byte) (int, error) {
	remaining := b.max - len(b.buf)
	if remaining > 0 {
		if len(p) <= remaining {
			b.buf = append(b.buf, p...)
		} else {
			b.buf = append(b.buf, p[:remaining]...)
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

// hashReadSeeker lets native and fallback hash readers stop between reads.
type hashReadSeeker struct {
	ctx context.Context
	io.ReadSeeker
}

func (r *hashReadSeeker) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadSeeker.Read(p)
}
