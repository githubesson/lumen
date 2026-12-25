package ingest

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/storage"
)

func testPicture(t *testing.T, shade uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range 64 {
		img.Set(i%8, i/8, color.RGBA{R: shade, G: uint8(i), A: 255})
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The tracks of an album share one normalization, and each still renews the
// stored cover's age, which protects it from SweepOrphanCovers.
func TestSharedCoverIsNormalizedOnce(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	svc := &Service{Storage: storage.NewLocal(root)}
	normalized := 0
	store := func(picture []byte) string {
		t.Helper()
		key, err := svc.storeCover(ctx, picture, func(ctx context.Context, data []byte) ([]byte, error) {
			normalized++
			return normalizeCoverBytes(ctx, data)
		})
		if err != nil || key == "" {
			t.Fatalf("cover = %q, %v", key, err)
		}
		return key
	}
	picture := testPicture(t, 1)
	key := store(picture)
	file := filepath.Join(root, filepath.FromSlash(key))
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for range 10 {
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
		if got := store(picture); got != key {
			t.Fatalf("same picture stored as %q, then %q", key, got)
		}
		if info, err := os.Stat(file); err != nil || time.Since(info.ModTime()) > time.Minute {
			t.Fatalf("reused cover kept its old age: %v, %v", info, err)
		}
	}
	if normalized != 1 {
		t.Fatalf("normalized %d times for one picture", normalized)
	}
	if other := store(testPicture(t, 2)); other == key || normalized != 2 {
		t.Fatalf("another picture: key %q, normalized %d times", other, normalized)
	}

	// A cover that was swept or damaged is stored again, not assumed.
	for name, spoil := range map[string]func() error{
		"removed":   func() error { return os.Remove(file) },
		"truncated": func() error { return os.Truncate(file, 3) },
		"damaged":   func() error { return os.WriteFile(file, make([]byte, len(want)), 0o600) },
	} {
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		if got := store(picture); got != key {
			t.Fatalf("%s cover came back as %q, want %q", name, got, key)
		}
		if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s cover was not restored: %d bytes, %v", name, len(got), err)
		}
	}
}

// Files ingested at the same time wait for the first one's cover. When that
// one is cancelled the next does the work: a failure is never handed on.
func TestConcurrentSharedCover(t *testing.T) {
	svc := &Service{Storage: storage.NewLocal(t.TempDir())}
	picture := testPicture(t, 1)
	var started, normalized atomic.Int64
	leaderIn := make(chan struct{})
	normalize := func(ctx context.Context, data []byte) ([]byte, error) {
		if started.Add(1) == 1 {
			close(leaderIn)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		normalized.Add(1)
		return normalizeCoverBytes(ctx, data)
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := svc.storeCover(leaderCtx, picture, normalize); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled cover: %v", err)
		}
	})
	<-leaderIn
	for range 8 {
		wg.Go(func() {
			if key, err := svc.storeCover(context.Background(), picture, normalize); err != nil || key == "" {
				t.Errorf("cover after a cancelled one = %q, %v", key, err)
			}
		})
	}
	// A waiting caller leaves when its own context ends.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.storeCover(gone, picture, normalize); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled waiter: %v", err)
	}
	cancelLeader()
	wg.Wait()
	if n := normalized.Load(); n != 1 {
		t.Fatalf("normalized %d times", n)
	}
	if n := len(svc.covers.busy); n != 0 {
		t.Fatalf("%d pictures still claimed", n)
	}
}

func TestBrokenCoverIsRetried(t *testing.T) {
	svc := &Service{Storage: storage.NewLocal(t.TempDir())}
	calls := 0
	for range 3 {
		if _, err := svc.storeCover(context.Background(), []byte("not a picture"), func(ctx context.Context, data []byte) ([]byte, error) {
			calls++
			return normalizeCoverBytes(ctx, data)
		}); err == nil {
			t.Fatal("broken cover stored")
		}
	}
	if calls != 3 {
		t.Fatalf("tried %d times, want 3", calls)
	}
}

func TestCoverCacheIsBounded(t *testing.T) {
	var c coverCache
	for i := range 3 * maxCachedCovers {
		c.add(pictureHash{byte(i), byte(i >> 8)}, strconv.Itoa(i))
	}
	if len(c.stored) != maxCachedCovers || len(c.order) != maxCachedCovers {
		t.Fatalf("%d covers, %d in order, want %d", len(c.stored), len(c.order), maxCachedCovers)
	}
	last := 3*maxCachedCovers - 1
	if key, ok := c.get(pictureHash{byte(last), byte(last >> 8)}); !ok || key != strconv.Itoa(last) {
		t.Fatalf("newest cover = %q, %v", key, ok)
	}
	if _, ok := c.get(pictureHash{}); ok {
		t.Fatal("oldest cover kept")
	}
}
