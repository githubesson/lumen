package analysis

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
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
		UPDATE audio_analysis_job SET mode='off',sample_left=0,lease_id=NULL,lease_until=NULL`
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
	w := NewWorker(pool, func(context.Context) []string { return nil }, 1)
	w.decode = func(context.Context, []string, candidate) (features, error) {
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
	w.decode = func(context.Context, []string, candidate) (features, error) {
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
	w.decode = func(context.Context, []string, candidate) (features, error) {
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
	release, done := blockDecode(t, w)
	exec("UPDATE tracks SET audio_sha256=md5('replaced-again')::bytea WHERE file_path='2'")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Status joins by hash, so by itself it would hide a stale write.
	var untouched bool
	if err := pool.QueryRow(ctx, `SELECT a.audio_sha256=md5('2')::bytea FROM audio_analysis a
		JOIN tracks t ON t.id=a.track_id WHERE t.file_path='2'`).Scan(&untouched); err != nil || !untouched {
		t.Fatalf("cached row was overwritten during rescan: %v", err)
	}
	check("running", 19, 0)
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
	w.decode = func(context.Context, []string, candidate) (features, error) {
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
	w.decode = func(ctx context.Context, roots []string, track candidate) (features, error) {
		attempts++
		if attempts == 1 {
			return features{}, errFileUnavailable
		}
		return available(ctx, roots, track)
	}
	if id, _, err := w.step(ctx, uuid.Nil); err != nil || id == uuid.Nil || attempts != 2 {
		t.Fatalf("mixed batch: %s %v", id, err)
	}
	if s, err := w.Status(ctx); err != nil || s.SampleLeft != sampleLimit-1 || s.Completed != 2 || s.Failed != 0 {
		t.Fatalf("mixed sample: %+v %v", s, err)
	}
}

// Hold a real database lease inside the decoder in another goroutine.
// Return the channel that allows decoding to complete, and the step result.
func blockDecode(t *testing.T, w *Worker) (chan struct{}, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	w.decode = func(work context.Context, _ []string, _ candidate) (features, error) {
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
	w.decode = func(context.Context, []string, candidate) (features, error) {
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

func TestRescanCannotSpendTrialBudget(t *testing.T) {
	pool, exec := analysisPool(t)
	w := testWorker(pool)
	ctx := t.Context()
	if err := w.Control(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	release, done := blockDecode(t, w)
	exec("UPDATE tracks SET file_size=file_size+1")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM audio_analysis").Scan(&count); err != nil || count != 0 {
		t.Fatalf("stale results: %d %v", count, err)
	}
	if s, err := w.Status(ctx); err != nil || s.SampleLeft != sampleLimit {
		t.Fatalf("lost trial charge: %+v %v", s, err)
	}
}

func TestExpiredLeaseCannotPublishOrReleaseReplacement(t *testing.T) {
	pool, exec := analysisPool(t)
	a, b := testWorker(pool), testWorker(pool)
	ctx := t.Context()
	if err := a.Control(ctx, "enable"); err != nil {
		t.Fatal(err)
	}
	old, err := a.claim(ctx)
	if err != nil || old == nil {
		t.Fatalf("first lease: %v", err)
	}
	batch, err := a.candidates(ctx, uuid.Nil)
	if err != nil || len(batch) == 0 {
		t.Fatalf("batch: %v", err)
	}
	exec("UPDATE audio_analysis_job SET lease_until='epoch'")
	fresh, err := b.claim(ctx)
	if err != nil || fresh == nil {
		t.Fatalf("replacement lease: %v", err)
	}
	defer b.release(fresh.id)
	if err := a.store(ctx, old, outcomes{{track: batch[0], elapsed: time.Second}}); !errors.Is(err, errSuperseded) {
		t.Fatalf("expired worker persisted: %v", err)
	}
	a.release(old.id)
	if other, err := a.claim(ctx); err != nil || other != nil {
		t.Fatalf("lost replacement lease: %v %v", other, err)
	}
	if err := b.store(ctx, fresh, outcomes{{track: batch[0], elapsed: time.Second}}); err != nil {
		t.Fatal(err)
	}
}

// Simulate a hard NFS Stat: it cannot observe context cancellation. The
// outstanding call keeps only its root slot, never a connection or claim.
func TestStalledRootDoesNotBlockHealthyRoots(t *testing.T) {
	for _, pause := range []bool{false, true} {
		name := "timeout"
		if pause {
			name = "pause"
		}
		t.Run(name, func(t *testing.T) {
			pool, exec := analysisPool(t)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			exec(`WITH ordered AS (SELECT id,row_number() OVER (ORDER BY id) n FROM tracks WHERE library_visible AND deleted_at IS NULL)
				UPDATE tracks t SET file_path=(CASE WHEN ordered.n<=2 THEN '/slow/' ELSE '/fast/' END) || ordered.n
				FROM ordered WHERE ordered.id=t.id`)
			w := NewWorker(pool, func(context.Context) []string { return []string{"/slow", "/fast"} }, 1)
			if !pause {
				w.timeout = 200 * time.Millisecond
			}
			var calls atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			w.decode = func(_ context.Context, _ []string, track candidate) (features, error) {
				if track.Path == "/slow/1" || track.Path == "/slow/2" {
					if calls.Add(1) == 1 {
						close(started)
					}
					<-release
				}
				return features{energy: 0.6}, nil
			}
			if err := w.Control(ctx, "enable"); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, _, err := w.step(ctx, uuid.Nil); done <- err }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if held := pool.Stat().AcquiredConns(); held != 0 {
				t.Errorf("%d connections held across I/O", held)
			}
			if pause {
				if err := w.Control(ctx, "pause"); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("step blocked on uninterruptible I/O")
			}
			if pause {
				if err := w.Control(ctx, "enable"); err != nil {
					t.Fatal(err)
				}
			}
			// Start at the beginning again to exercise the per-root cap,
			// even when the wake has reset the cursor.
			w.timeout = time.Second
			for range 3 {
				if id, _, err := w.step(ctx, uuid.Nil); err != nil || id == uuid.Nil {
					t.Fatalf("healthy root: %v %v", id, err)
				}
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("%d calls blocked on the same root", n)
			}
			if s, err := w.Status(ctx); err != nil || s.Completed != 3 || s.Failed != 0 {
				t.Fatalf("expected 3 healthy files: %+v %v", s, err)
			}
		})
	}
}

func TestDecodeDeadlineDoesNotCacheFailure(t *testing.T) {
	pool, _ := analysisPool(t)
	w := testWorker(pool)
	ctx := t.Context()
	if err := w.Control(ctx, "enable"); err != nil {
		t.Fatal(err)
	}
	ready := w.decode
	w.decode = func(context.Context, []string, candidate) (features, error) {
		return features{}, context.DeadlineExceeded
	}
	if _, _, err := w.step(ctx, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	w.decode = ready
	if id, _, err := w.step(ctx, uuid.Nil); err != nil || id == uuid.Nil {
		t.Fatalf("next pass: %v %v", id, err)
	}
	if s, err := w.Status(ctx); err != nil || s.Completed != 1 || s.Failed != 0 {
		t.Fatalf("automatic retry: %+v %v", s, err)
	}
}

func TestTimedOutSampleEndsWithFileStillPending(t *testing.T) {
	pool, _ := analysisPool(t)
	w := testWorker(pool)
	ctx := t.Context()
	if err := w.Control(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	w.timeout = 200 * time.Millisecond
	w.decode = func(ctx context.Context, _ []string, _ candidate) (features, error) {
		<-ctx.Done()
		return features{}, ctx.Err()
	}
	if id, _, err := w.step(ctx, uuid.Nil); err != nil || id != uuid.Nil {
		t.Fatalf("timeout: %v %v", id, err)
	}
	if s, err := w.Status(ctx); err != nil || s.Mode != "off" || s.Failed != 0 || s.Completed != 0 {
		t.Fatalf("timed-out trial: %+v %v", s, err)
	}
}

func TestRepeatedTimeoutsStopUntilRequeued(t *testing.T) {
	pool, exec := analysisPool(t)
	ctx := t.Context()
	exec("UPDATE tracks SET library_visible=false WHERE title='analysis-test' AND file_path<>'1'")
	w := testWorker(pool)
	if err := w.Control(ctx, "enable"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		// The counter follows the recording across restarts.
		w = testWorker(pool)
		w.decode = func(context.Context, []string, candidate) (features, error) {
			return features{}, context.DeadlineExceeded
		}
		if id, _, err := w.step(ctx, uuid.Nil); err != nil || id == uuid.Nil {
			t.Fatalf("attempt %d: %v %v", i, id, err)
		}
		s, err := w.Status(ctx)
		if err != nil || s.Completed != 0 || (s.Failed == 1) != (i == 3) {
			t.Fatalf("attempt %d: %+v %v", i, s, err)
		}
	}
	w = testWorker(pool)
	if id, _, err := w.step(ctx, uuid.Nil); err != nil || id != uuid.Nil {
		t.Fatalf("retried a terminal timeout: %s %v", id, err)
	}
	if err := w.Control(ctx, "retry"); err != nil {
		t.Fatal(err)
	}
	if id, _, err := w.step(ctx, uuid.Nil); err != nil || id == uuid.Nil {
		t.Fatalf("requeued file: %s %v", id, err)
	}
	if s, err := w.Status(ctx); err != nil || s.Completed != 1 || s.Failed != 0 {
		t.Fatalf("requeued status: %+v %v", s, err)
	}
}

func TestParallelBatchPause(t *testing.T) {
	pool, exec := analysisPool(t)
	exec("UPDATE tracks SET file_path='/music/' || file_path WHERE title='analysis-test'")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const width = 4
	w := NewWorker(pool, func(context.Context) []string { return []string{"/music"} }, width)
	started := make(chan uuid.UUID, 20)
	stopped := make(chan struct{}, 20)
	w.decode = func(work context.Context, _ []string, track candidate) (features, error) {
		started <- track.ID
		<-work.Done()
		stopped <- struct{}{}
		return features{}, work.Err()
	}
	if err := w.Control(ctx, "enable"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, _, err := w.step(ctx, uuid.Nil); done <- err }()
	seen := map[uuid.UUID]bool{}
	for range width {
		select {
		case id := <-started:
			seen[id] = true
		case <-ctx.Done():
			t.Fatalf("only %d tracks started together", len(seen))
		}
	}
	if len(seen) != width {
		t.Fatal("duplicate tracks in batch")
	}
	if other, err := testWorker(pool).claim(ctx); err != nil || other != nil {
		t.Fatalf("another server claimed work: %v %v", other, err)
	}
	if err := w.Control(ctx, "pause"); err != nil {
		t.Fatal(err)
	}
	for range width {
		select {
		case <-stopped:
		case <-ctx.Done():
			t.Fatal("pause did not stop all decoders")
		}
	}
	if err := <-done; err != nil || len(started) != 0 {
		t.Fatalf("step exceeded concurrency or failed: %v", err)
	}
	if s, err := w.Status(ctx); err != nil || s.Mode != "paused" || s.Completed+s.Failed != 0 || s.Concurrency != width {
		t.Fatalf("paused: %+v %v", s, err)
	}
}

func TestParallelSampleAndEstimate(t *testing.T) {
	pool, exec := analysisPool(t)
	ctx := t.Context()
	w := testWorker(pool)
	w.concurrency = 3 // the last batch has only one slot
	var attempts atomic.Int32
	w.decode = func(context.Context, []string, candidate) (features, error) {
		switch attempts.Add(1) {
		case 1:
			return features{}, errFileUnavailable
		case 2:
			return features{}, errors.New("bad audio")
		default:
			return features{energy: 0.6}, nil
		}
	}
	if err := w.Control(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	var cursor uuid.UUID
	for _, left := range []int{13, 10, 7, 4, 1, 0} {
		var err error
		cursor, _, err = w.step(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		s, err := w.Status(ctx)
		if err != nil || s.SampleLeft != left || (s.Mode == "off") != (left == 0) || s.Completed != sampleLimit-left-1 || s.Failed != 1 {
			t.Fatalf("want %d left, got %+v %v", left, s, err)
		}
	}
	if attempts.Load() != sampleLimit+1 {
		t.Fatalf("decoded beyond trial budget: %d attempts", attempts.Load())
	}
	exec("UPDATE audio_analysis SET elapsed_ms=750")
	// Four pending files at three per batch need two batches of 750 + 250 ms.
	if s, err := w.Status(ctx); err != nil || s.EstimateSeconds != 2 {
		t.Fatalf("estimate: %+v %v", s, err)
	}
}

func TestParallelSampleRetainsPeersOnTimeout(t *testing.T) {
	pool, _ := analysisPool(t)
	ctx := t.Context()
	w := testWorker(pool)
	w.concurrency = 4
	var first atomic.Bool
	w.decode = func(context.Context, []string, candidate) (features, error) {
		if first.CompareAndSwap(false, true) {
			return features{}, context.DeadlineExceeded
		}
		return features{energy: 0.6}, nil
	}
	if err := w.Control(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.step(ctx, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if s, err := w.Status(ctx); err != nil || s.Mode != "off" || s.Completed != 3 || s.Failed != 0 {
		t.Fatalf("timed out: %+v %v", s, err)
	}
}
