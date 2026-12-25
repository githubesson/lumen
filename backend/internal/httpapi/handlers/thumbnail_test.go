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
// replaced another, has its own tag. A cover that is gone is held by nobody.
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
		// held is the If-None-Match header, once per value.
		get := func(key string, held ...string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, "/cover", nil)
			r.Header["If-None-Match"] = held
			w := httptest.NewRecorder()
			serve(w, r, key)
			return w
		}
		full := get("covers/one.jpg")
		tag := full.Header().Get("ETag")
		if full.Code != http.StatusOK || !strings.HasPrefix(tag, `W/"`) {
			t.Fatalf("%s: status %d, tag %q", name, full.Code, tag)
		}
		if other, taken := tags[tag]; taken {
			t.Fatalf("%s and %s share a tag", name, other)
		}
		tags[tag] = name
		if again := get("covers/one.jpg"); again.Header().Get("ETag") != tag || !bytes.Equal(again.Body.Bytes(), full.Body.Bytes()) {
			t.Fatalf("%s: a tag must name one image", name)
		}

		// As sent, without the W/, in a list, and in a second header.
		store.opened = 0
		for _, held := range [][]string{{tag}, {strings.TrimPrefix(tag, "W/")}, {`"older", ` + tag}, {`"older"`, tag}} {
			w := get("covers/one.jpg", held...)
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

		// If-Match comes before If-None-Match, whatever that says.
		r := httptest.NewRequest(http.MethodGet, "/cover", nil)
		r.Header.Set("If-Match", `"wrong"`)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		serve(w, r, "covers/one.jpg")
		if w.Code != http.StatusPreconditionFailed {
			t.Fatalf("%s: failed If-Match: status %d, want 412", name, w.Code)
		}

		if _, err := store.Put(t.Context(), "covers/gone.jpg", bytes.NewReader(full.Body.Bytes()), int64(full.Body.Len()), "image/jpeg"); err != nil {
			t.Fatal(err)
		}
		goneTag := get("covers/gone.jpg").Header().Get("ETag")
		if err := store.Delete(t.Context(), "covers/gone.jpg"); err != nil {
			t.Fatal(err)
		}
		if gone := get("covers/gone.jpg", goneTag); goneTag == "" || gone.Code != http.StatusNotFound || gone.Header().Get("ETag") != "" || gone.Header().Get("Cache-Control") != "" {
			t.Fatalf("%s: cover that is gone (tag %s): %d %v", name, goneTag, gone.Code, gone.Header())
		}
	}
}

// Older versions made other bytes for the same thumbnail, and thumbnails of
// covers that already fit. When such a file goes, the tag stays, so a client
// resuming a download that broke off must get the whole image: the start of
// one file and the end of the other are no JPEG.
func TestResumedCoverIsNeverJoinedFromTwoFiles(t *testing.T) {
	store := storage.NewLocal(t.TempDir())
	encode := func(quality int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 96, 96))
		for i := range img.Pix {
			img.Pix[i] = uint8(i * i / 7)
		}
		var data bytes.Buffer
		if err := jpeg.Encode(&data, img, &jpeg.Options{Quality: quality}); err != nil {
			t.Fatal(err)
		}
		return data.Bytes()
	}
	put := func(key string, data []byte) {
		if _, err := store.Put(t.Context(), key, bytes.NewReader(data), int64(len(data)), "image/jpeg"); err != nil {
			t.Fatal(err)
		}
	}
	const key = "covers/legacy.jpg"
	put(key, encode(90))
	h := &Tracks{Storage: store}
	for _, size := range []int{64, 1024} {
		thumbKey, _ := thumbnailCacheKey(key, size)
		put(thumbKey, encode(60))
		first := httptest.NewRecorder()
		h.serveStorageObject(first, httptest.NewRequest(http.MethodGet, "/cover", nil), key, size)
		if !bytes.Equal(first.Body.Bytes(), encode(60)) {
			t.Fatalf("size %d: the older thumbnail wasn't served", size)
		}
		if err := store.Delete(t.Context(), thumbKey); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/cover", nil)
		r.Header.Set("Range", "bytes=500-")
		r.Header.Set("If-Range", first.Header().Get("ETag"))
		resumed := httptest.NewRecorder()
		h.serveStorageObject(resumed, r, key, size)
		if resumed.Code != http.StatusOK {
			t.Fatalf("size %d: resumed with status %d, want the whole image", size, resumed.Code)
		}
		if _, err := jpeg.Decode(resumed.Body); err != nil {
			t.Fatalf("size %d: %v", size, err)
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
