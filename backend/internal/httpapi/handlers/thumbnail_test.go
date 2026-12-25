package handlers

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/githubesson/lumen/internal/storage"
)

func TestCoverPassthroughPreservesBytesAndThumbnailsKeepAspectRatio(t *testing.T) {
	for _, format := range []string{"jpeg", "png"} {
		t.Run(format, func(t *testing.T) {
			store := storage.NewLocal(t.TempDir())
			src := image.NewRGBA(image.Rect(0, 0, 192, 96))
			for y := 0; y < 96; y++ {
				for x := 0; x < 192; x++ {
					src.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), A: 180})
				}
			}
			var data bytes.Buffer
			var err error
			if format == "jpeg" {
				err = jpeg.Encode(&data, src, nil)
			} else {
				err = png.Encode(&data, src)
			}
			if err != nil {
				t.Fatal(err)
			}
			key := "covers/test." + format
			if _, err := store.Put(context.Background(), key, bytes.NewReader(data.Bytes()), int64(data.Len()), "image/"+format); err != nil {
				t.Fatal(err)
			}
			h := &Tracks{Storage: store}
			request := httptest.NewRequest(http.MethodGet, "/cover", nil)
			original := httptest.NewRecorder()
			h.serveStorageObject(original, request, key, 1024)
			if original.Code != http.StatusOK || !bytes.Equal(original.Body.Bytes(), data.Bytes()) {
				t.Fatalf("passthrough changed %s data: %d", format, original.Code)
			}
			thumb := httptest.NewRecorder()
			h.serveStorageObject(thumb, request, key, 64)
			cfg, _, err := image.DecodeConfig(thumb.Body)
			if err != nil || cfg.Width != 64 || cfg.Height != 32 {
				t.Fatalf("thumbnail dimensions = %+v, %v", cfg, err)
			}
			thumbKey, _ := thumbnailCacheKey(key, 64)
			cached, _, err := store.Get(context.Background(), thumbKey)
			if err != nil {
				t.Fatal(err)
			}
			want, err := io.ReadAll(cached)
			cached.Close()
			if err != nil {
				t.Fatal(err)
			}
			repeat := httptest.NewRecorder()
			h.serveStorageObject(repeat, request, key, 64)
			if !bytes.Equal(repeat.Body.Bytes(), want) {
				t.Fatal("cached thumbnail changed")
			}
		})
	}
}

// openCounter counts the images opened.
type openCounter struct {
	storage.Storage
	opened int
}

func (s *openCounter) Get(ctx context.Context, key string) (io.ReadSeekCloser, storage.ObjectInfo, error) {
	s.opened++
	return s.Storage.Get(ctx, key)
}

// A client that still holds a cover gets a 304 without the image being
// opened, at the lifetime a full response has. Every size, and a cover that
// replaced another, has its own tag.
func TestHeldCoversAreNotSentAgain(t *testing.T) {
	store := &openCounter{Storage: storage.NewLocal(t.TempDir())}
	for i, key := range []string{"covers/one.jpg", "covers/two.jpg"} {
		img := image.NewRGBA(image.Rect(0, 0, 200, 200))
		img.Set(i, i, color.White)
		var data bytes.Buffer
		if err := jpeg.Encode(&data, img, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put(t.Context(), key, &data, int64(data.Len()), "image/jpeg"); err != nil {
			t.Fatal(err)
		}
	}
	h := &Tracks{Storage: store}
	private := func(size int) func(http.ResponseWriter, *http.Request, string) {
		return func(w http.ResponseWriter, r *http.Request, key string) { h.serveStorageObject(w, r, key, size) }
	}
	// Expired, so the lifetime is the fixed minimum and not a countdown.
	signed := func(w http.ResponseWriter, r *http.Request, key string) { h.servePublicStorageObject(w, r, key, 0) }

	tags := map[string]string{}
	for name, serve := range map[string]func(http.ResponseWriter, *http.Request, string){
		"thumbnail": private(64), "bigger thumbnail": private(128), "original": private(1024), "signed": signed,
	} {
		get := func(key, held string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, "/cover", nil)
			r.Header.Set("If-None-Match", held)
			w := httptest.NewRecorder()
			serve(w, r, key)
			return w
		}
		full := get("covers/one.jpg", "")
		tag := full.Header().Get("ETag")
		if full.Code != http.StatusOK || !strings.HasPrefix(tag, `"`) {
			t.Fatalf("%s: status %d, tag %q", name, full.Code, tag)
		}
		if other, taken := tags[tag]; taken {
			t.Fatalf("%s and %s share a tag", name, other)
		}
		tags[tag] = name
		if again := get("covers/one.jpg", ""); again.Header().Get("ETag") != tag || !bytes.Equal(again.Body.Bytes(), full.Body.Bytes()) {
			t.Fatalf("%s: a tag must name one image", name)
		}

		// As sent, and as a proxy that compressed the response would return it.
		store.opened = 0
		for _, held := range []string{tag, `"older", W/` + tag} {
			w := get("covers/one.jpg", held)
			if w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != tag {
				t.Fatalf("%s holding %s: status %d, %d bytes, tag %q", name, held, w.Code, w.Body.Len(), w.Header().Get("ETag"))
			}
			if got, want := w.Header().Get("Cache-Control"), full.Header().Get("Cache-Control"); want == "" || got != want {
				t.Fatalf("%s: a 304 has Cache-Control %q, a full response %q", name, got, want)
			}
		}
		if store.opened != 0 {
			t.Fatalf("%s: opened %d images to answer 304s", name, store.opened)
		}

		replaced := get("covers/two.jpg", tag)
		if replaced.Code != http.StatusOK || replaced.Header().Get("ETag") == tag || bytes.Equal(replaced.Body.Bytes(), full.Body.Bytes()) {
			t.Fatalf("%s: holding the old cover got status %d", name, replaced.Code)
		}
		if missing := get("covers/none.jpg", tag); missing.Code != http.StatusNotFound || missing.Header().Get("ETag") != "" || missing.Header().Get("Cache-Control") != "" {
			t.Fatalf("%s: missing cover: %d %v", name, missing.Code, missing.Header())
		}
	}
}

// The original sent when a thumbnail can't be made has no tag, or the client
// would be told to keep the full-size image for good.
func TestCoverStandingInForAThumbnailHasNoTag(t *testing.T) {
	store := storage.NewLocal(t.TempDir())
	const key = "covers/broken.jpg"
	if _, err := store.Put(t.Context(), key, strings.NewReader("not a jpeg"), -1, "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	(&Tracks{Storage: store}).serveStorageObject(w, httptest.NewRequest(http.MethodGet, "/cover", nil), key, 64)
	if w.Code != http.StatusOK || w.Body.String() != "not a jpeg" || w.Header().Get("ETag") != "" {
		t.Fatalf("status %d, body %q, tag %q", w.Code, w.Body, w.Header().Get("ETag"))
	}
}

func BenchmarkCoverPassthrough(b *testing.B) {
	store := storage.NewLocal(b.TempDir())
	var data bytes.Buffer
	if err := jpeg.Encode(&data, image.NewRGBA(image.Rect(0, 0, 1024, 1024)), nil); err != nil {
		b.Fatal(err)
	}
	key := "covers/benchmark.jpg"
	if _, err := store.Put(context.Background(), key, bytes.NewReader(data.Bytes()), int64(data.Len()), "image/jpeg"); err != nil {
		b.Fatal(err)
	}
	h := &Tracks{Storage: store}
	r := httptest.NewRequest(http.MethodGet, "/cover", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		h.serveStorageObject(httptest.NewRecorder(), r, key, 1024)
	}
}
