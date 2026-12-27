package testdb

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FailOnce returns a separate pool that cancels only the first query
// containing sql. The caller's context and later statements stay live.
func FailOnce(t testing.TB, pool *pgxpool.Pool, sql string) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	tracer := &failOnce{sql: sql}
	cfg.ConnConfig.Tracer = tracer
	testPool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		testPool.Close()
		if !tracer.failed.Load() {
			t.Errorf("no query matched %q", sql)
		}
	})
	return testPool
}

type failOnce struct {
	sql    string
	failed atomic.Bool
}

func (f *failOnce) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, f.sql) && f.failed.CompareAndSwap(false, true) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return ctx
	}
	return ctx
}

func (*failOnce) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
