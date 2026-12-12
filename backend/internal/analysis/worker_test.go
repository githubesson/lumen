package analysis

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/ffsafe"
	"github.com/githubesson/lumen/internal/testdb"
)

func TestAnalysisLifecycle(t *testing.T) {
	ctx := t.Context()
	base := os.Getenv("LUMEN_REVIEW_TEST_DATABASE_URL")
	if base == "" || !ffsafe.HasFFmpeg() {
		t.Skip("requires PostgreSQL and FFmpeg")
	}
	dsn, err := testdb.Sibling(ctx, base, "_analysis")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		exec("DELETE FROM tracks WHERE title='analysis-test'")
		exec("UPDATE audio_analysis_job SET mode='off',sample_left=0")
	}
	defer reset()
	reset()
	exec(`INSERT INTO tracks(title,duration_ms,file_path,file_size,format,audio_sha256,library_visible,deleted_at)
          SELECT 'analysis-test',180000,i::text,10,'mp3',md5(i::text)::bytea,i<>21,
            CASE WHEN i=22 THEN now() END FROM generate_series(1,22) i`)
	newWorker := func() *Worker {
		w := NewWorker(pool, func(context.Context) []string { return nil })
		w.decode = func(context.Context, []string, string, int) (features, error) {
			return features{energy: 0.6, brightness: 0.2}, nil
		}
		return w
	}
	w := newWorker()
	check := func(mode string, completed, failed int) {
		t.Helper()
		s, err := w.Status(ctx)
		if err != nil || s.Mode != mode || s.Total != 20 || s.Completed != completed || s.Failed != failed {
			t.Fatalf("want %s, %d done, %d failed, got %+v (%v)", mode, completed, failed, s, err)
		}
		if completed > 0 && completed+failed < 20 && s.EstimateSeconds <= 0 {
			t.Fatal("missing ETA")
		}
	}
	var cursor uuid.UUID
	step := func(processed bool) {
		t.Helper()
		cursor, err = w.step(ctx, cursor)
		if err != nil || (cursor != uuid.Nil) != processed {
			t.Fatalf("step %s: %v", cursor, err)
		}
	}
	control := func(action string) {
		t.Helper()
		if err := w.Control(ctx, action); err != nil {
			t.Fatal(err)
		}
	}
	step(false)
	check("off", 0, 0)
	if err := w.Control(ctx, "unknown"); !errors.Is(err, ErrAction) {
		t.Fatalf("bad action: %v", err)
	}
	control("sample")
	control("pause")
	step(false)
	check("off", 0, 0)

	// A server shutdown mid-file must leave both the file and test budget intact.
	control("sample")
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.decode = func(context.Context, []string, string, int) (features, error) {
		cancel()
		return features{}, context.Canceled
	}
	if _, err := w.step(cancelCtx, uuid.Nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled step: %v", err)
	}
	check("sample", 0, 0)
	w = newWorker()
	step(true)
	if err := w.Control(ctx, "enable"); !errors.Is(err, ErrConflict) {
		t.Fatalf("interrupted sample: %v", err)
	}
	// Restart during a sample. The cap survives and previously analyzed files stay cached.
	w = newWorker()
	cursor = uuid.Nil
	for range sampleLimit - 1 {
		step(true)
	}
	step(false)
	check("off", sampleLimit, 0)
	control("enable")
	w.decode = func(context.Context, []string, string, int) (features, error) {
		// A second backend may not decode in parallel.
		if id, err := newWorker().step(ctx, uuid.Nil); err != nil || id != uuid.Nil {
			t.Fatalf("concurrent job: %s %v", id, err)
		}
		return features{}, errors.New("bad file")
	}
	step(true)
	control("pause")
	step(false)
	check("paused", sampleLimit, 1)
	w = newWorker()
	control("enable")
	for range 3 {
		step(true)
	}
	step(false)
	check("running", 19, 1)
	control("retry")
	step(true)
	step(false)
	check("running", 20, 0)
	exec("UPDATE tracks SET audio_sha256=md5('replacement')::bytea WHERE file_path='2'")
	check("running", 19, 0)
	// A file replaced during decoding must never get the old file's measurements.
	w.decode = func(context.Context, []string, string, int) (features, error) {
		exec("UPDATE tracks SET audio_sha256=md5('replaced-again')::bytea WHERE file_path='2'")
		return features{energy: 0.4}, nil
	}
	step(true)
	check("running", 19, 0)
	step(false)
	w = newWorker()
	step(true)
	check("running", 20, 0)
	// A newly indexed file remains eligible without another admin action.
	exec("UPDATE tracks SET library_visible=TRUE WHERE file_path='21'")
	cursor = uuid.Nil
	step(true)
	s, err := w.Status(ctx)
	if err != nil || s.Completed != 21 {
		t.Fatalf("added track: %+v %v", s, err)
	}
}
