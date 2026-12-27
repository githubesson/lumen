package audiofile

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestHashReadSeekerStopsBetweenReads(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := bytes.NewReader([]byte("audio"))
	r := &hashReadSeeker{ctx: ctx, ReadSeeker: src}
	var b [1]byte
	if n, err := r.Read(b[:]); err != nil || n != 1 {
		t.Fatalf("first read = %d, %v", n, err)
	}
	cancel()
	if n, err := r.Read(b[:]); n != 0 || !errors.Is(err, context.Canceled) || src.Len() != 4 {
		t.Fatalf("cancelled read = %d, %v, %d bytes left", n, err, src.Len())
	}
}
