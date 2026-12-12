package analysis

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/db"
	"github.com/githubesson/lumen/internal/ffsafe"
	"github.com/githubesson/lumen/internal/testdb"
)

func analysisPool(t *testing.T) (*pgxpool.Pool, func(string, ...any)) {
	t.Helper()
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
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const reset = `DELETE FROM tracks WHERE title='analysis-test';
		UPDATE audio_analysis_job SET mode='off',sample_left=0`
	exec(reset)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), reset); err != nil {
			t.Error(err)
		}
	})
	exec(`INSERT INTO tracks(title,duration_ms,file_path,file_size,format,audio_sha256,library_visible,deleted_at)
          SELECT 'analysis-test',180000,i::text,10,'mp3',md5(i::text)::bytea,i<>21,
            CASE WHEN i=22 THEN now() END FROM generate_series(1,22) i`)
	return pool, exec
}

func testWorker(pool *pgxpool.Pool) *Worker {
	w := NewWorker(pool, func(context.Context) []string { return nil })
	w.decode = func(context.Context, []string, string, int) (features, error) {
		return features{energy: 0.6, brightness: 0.2}, nil
	}
	return w
}

func TestAnalysisLifecycle(t *testing.T) {
	ctx := t.Context()
	pool, exec := analysisPool(t)
	w := testWorker(pool)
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
		var err error
		cursor, _, err = w.step(ctx, cursor)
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
	if _, _, err := w.step(cancelCtx, uuid.Nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled step: %v", err)
	}
	check("sample", 0, 0)
	w = testWorker(pool)
	step(true)
	if err := w.Control(ctx, "enable"); !errors.Is(err, ErrConflict) {
		t.Fatalf("interrupted sample: %v", err)
	}
	// Restart during a sample. The cap survives and previously analyzed files stay cached.
	w = testWorker(pool)
	cursor = uuid.Nil
	for range sampleLimit - 1 {
		step(true)
	}
	step(false)
	check("off", sampleLimit, 0)
	control("enable")
	w.decode = func(context.Context, []string, string, int) (features, error) {
		return features{}, errors.New("bad file")
	}
	step(true)
	control("pause")
	step(false)
	check("paused", sampleLimit, 1)
	w = testWorker(pool)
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
	w = testWorker(pool)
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

func TestOfflineFilesWaitForNextPass(t *testing.T) {
	pool, _ := analysisPool(t)
	ctx := t.Context()
	w := testWorker(pool)
	available := w.decode
	attempts := 0
	w.decode = func(context.Context, []string, string, int) (features, error) {
		attempts++
		return features{}, errFileUnavailable
	}
	if err := w.Control(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	if id, wait, err := w.step(ctx, uuid.Nil); err != nil || id != uuid.Nil || wait != idle || attempts != sampleLimit {
		t.Fatalf("offline trial did not stop: %v %v %d %v", id, wait, attempts, err)
	}
	if s, err := w.Status(ctx); err != nil || s.Mode != "off" || s.Completed != 0 || s.Failed != 0 {
		t.Fatalf("offline trial: %+v %v", s, err)
	}
	if err := w.Control(ctx, "enable"); err != nil {
		t.Fatal(err)
	}
	attempts = 0
	after, wait, err := w.step(ctx, uuid.Nil)
	if err != nil || after == uuid.Nil || wait != offlineBackoff || attempts != sampleLimit {
		t.Fatalf("unbounded offline walk: %v %v %d %v", after, wait, attempts, err)
	}
	if id, wait, err := w.step(ctx, after); err != nil || id != uuid.Nil || wait != idle || attempts != 20 {
		t.Fatalf("end of offline pass: %v %v %d %v", id, wait, attempts, err)
	}
	// The NAS comes back. No retry command or re-ingest is necessary.
	w.decode = available
	if id, _, err := w.step(ctx, uuid.Nil); err != nil || id == uuid.Nil {
		t.Fatalf("recovery: %s %v", id, err)
	}
	if s, err := w.Status(ctx); err != nil || s.Completed != 1 || s.Failed != 0 {
		t.Fatalf("recovered: %+v %v", s, err)
	}
	if err := w.Control(ctx, "pause"); err != nil {
		t.Fatal(err)
	}
	if err := w.Control(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	// A skipped file in a mixed batch doesn't use any of the trial budget.
	attempts = 0
	w.decode = func(ctx context.Context, roots []string, path string, duration int) (features, error) {
		attempts++
		if attempts == 1 {
			return features{}, errFileUnavailable
		}
		return available(ctx, roots, path, duration)
	}
	if id, _, err := w.step(ctx, uuid.Nil); err != nil || id == uuid.Nil || attempts != 2 {
		t.Fatalf("mixed batch: %s %v", id, err)
	}
	if s, err := w.Status(ctx); err != nil || s.SampleLeft != sampleLimit-1 || s.Completed != 2 || s.Failed != 0 {
		t.Fatalf("mixed sample: %+v %v", s, err)
	}
}

// Start a real transaction in another goroutine and hold it inside the decoder.
// Return the channel that allows decoding to complete, and the step result.
func blockDecode(t *testing.T, w *Worker) (chan struct{}, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	w.decode = func(work context.Context, _ []string, _ string, _ int) (features, error) {
		close(started)
		select {
		case <-work.Done():
			return features{}, work.Err()
		case <-release:
			return features{energy: 0.6}, nil
		}
	}
	go func() {
		_, _, err := w.step(ctx, uuid.Nil)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("worker stopped before decoding: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return release, done
}

func TestTwoWorkersStopAndRestartSample(t *testing.T) {
	pool, _ := analysisPool(t)
	a, b := testWorker(pool), testWorker(pool)
	if err := a.Control(t.Context(), "sample"); err != nil {
		t.Fatal(err)
	}
	release, done := blockDecode(t, a)
	// The other process cannot enter the decoder but can immediately stop
	// and replace the sample even though the old FFmpeg process is still busy.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if id, _, err := b.step(ctx, uuid.Nil); err != nil || id != uuid.Nil {
		t.Fatalf("second decoder: %s %v", id, err)
	}
	if err := b.Control(ctx, "pause"); err != nil {
		t.Fatalf("blocked stop: %v", err)
	}
	if err := b.Control(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s, err := b.Status(ctx); err != nil || s.Mode != "sample" || s.SampleLeft != sampleLimit || s.Completed != 0 || s.Failed != 0 {
		t.Fatalf("old decoder wrote into replacement sample: %+v %v", s, err)
	}
	// Alternating processes spend the same persistent budget and cannot
	// each analyze a copy of the same recording.
	workers := [2]*Worker{testWorker(pool), b}
	for i := range sampleLimit {
		if id, _, err := workers[i%2].step(t.Context(), uuid.Nil); err != nil || id == uuid.Nil {
			t.Fatalf("step %d: %s %v", i, id, err)
		}
	}
	if s, err := b.Status(t.Context()); err != nil || s.Mode != "off" || s.SampleLeft != 0 || s.Completed != sampleLimit || s.Failed != 0 {
		t.Fatalf("shared budget: %+v %v", s, err)
	}
}

func TestLocalPauseCancelsInFlightDecoder(t *testing.T) {
	pool, _ := analysisPool(t)
	w := testWorker(pool)
	if err := w.Control(t.Context(), "enable"); err != nil {
		t.Fatal(err)
	}
	_, done := blockDecode(t, w)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := w.Control(ctx, "pause"); err != nil {
		t.Fatalf("blocked pause: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("decoder did not stop on pause")
	}
	if s, err := w.Status(ctx); err != nil || s.Mode != "paused" || s.Completed != 0 || s.Failed != 0 {
		t.Fatalf("interrupt recorded as a failure: %+v %v", s, err)
	}
}

func TestPendingPausePreventsAnotherDecode(t *testing.T) {
	pool, _ := analysisPool(t)
	w := testWorker(pool)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := w.Control(ctx, "enable"); err != nil {
		t.Fatal(err)
	}
	// Delay the pause write while the previously buffered wake is consumed.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SELECT 1 FROM audio_analysis_job FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	interrupted := make(chan struct{})
	w.cancel = func() { close(interrupted) }
	done := make(chan error, 1)
	go func() { done <- w.Control(ctx, "pause") }()
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	w.decode = func(context.Context, []string, string, int) (features, error) {
		t.Error("started another decoder while pausing")
		return features{}, errFileUnavailable
	}
	if id, _, err := w.step(ctx, uuid.Nil); err != nil || id != uuid.Nil {
		t.Fatalf("step during pause: %s %v", id, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
