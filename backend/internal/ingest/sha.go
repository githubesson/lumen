package ingest

import (
	"context"
	"io"
	"os"

	"github.com/githubesson/lumen/internal/audiofile"
	"github.com/githubesson/lumen/internal/storage"
	"github.com/githubesson/lumen/internal/thirdparty/tag"
)

// AudioSHA256 identifies the audio stream for callers checking a file.
func AudioSHA256(ctx context.Context, path string) (string, error) {
	id, err := audiofile.Check(ctx, path)
	return id.Audio, err
}

// legacyAudioSum is used only to recognize a track created by the original
// tag.Sum fallback when it is next read.
func legacyAudioSum(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	r := newBufferedReadSeeker(f)
	return tagSum(struct {
		io.Reader
		io.Seeker
	}{storage.ContextReader(ctx, r), r})
}

func tagSum(rs io.ReadSeeker) (sum string, err error) {
	defer recoverTagPanic(&err)
	return tag.Sum(rs)
}
