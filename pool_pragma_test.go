package raglit

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// busy_timeout must be 30000 ms on EVERY pooled connection, not just the one
// that happened to serve the pragma at Open. Forcing several connections open
// at once is the only way to see the difference — the bug is invisible at
// concurrency 1. The same per-connection reason as the store's own test:
// database/sql keeps a pool, and the pool opens new connections under
// concurrency, so a one-time Exec does not reach them.
func TestPoolDSNConcurrencyParity(t *testing.T) {
	pool, err := OpenPool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	const n = 8
	ctx := context.Background()
	var conns []*sql.Conn
	for range n {
		c, err := pool.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var bt int
		if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&bt); err != nil {
			t.Fatal(err)
		}
		if bt != 30000 {
			t.Fatalf("a pooled connection has busy_timeout=%d — concurrent pool writes will fail SQLITE_BUSY immediately", bt)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

// _txlock=immediate must be in effect: a second write transaction must WAIT
// under busy_timeout for the first one's lock, not fail with SQLITE_BUSY
// immediately, and a deferred BEGIN (which takes no write lock) must not
// succeed silently.
//
// The three failure modes this distinguishes:
//   - err == nil: BEGIN is deferred (no _txlock=immediate) — no write lock
//     taken, so the second BEGIN succeeds immediately.
//   - SQLITE_BUSY: no busy_timeout — the second BEGIN fails immediately.
//   - context.DeadlineExceeded: the expected result — the second BEGIN is
//     blocking under busy_timeout waiting for the first transaction's lock.
func TestConcurrentPoolWritesWaitUnderBusyTimeout(t *testing.T) {
	pool, err := OpenPool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ctx := context.Background()

	// conn1 takes the write lock via BEGIN IMMEDIATE.
	c1, err := pool.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()

	tx1, err := c1.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Real write: holds the write lock for the transaction's lifetime.
	if _, err := tx1.Exec(
		`INSERT INTO pool(recipe_hash, file_hash, payload, created_at) VALUES ('r1','f1',x'',0)`,
	); err != nil {
		t.Fatal(err)
	}
	// Do NOT commit: the lock stays held while we probe conn2.

	// conn2 tries to begin its own write transaction. With _txlock=immediate
	// and busy_timeout=30000 it blocks; we cut it off after 1 s so the test
	// stays fast.
	c2, err := pool.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	shortCtx, cancel := context.WithTimeout(ctx, time.Second)
	_, err = c2.BeginTx(shortCtx, nil)
	cancel()

	if err == nil {
		t.Fatal("second BEGIN succeeded immediately — _txlock=immediate is not in effect; " +
			"BEGIN is deferred and took no write lock")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second BEGIN failed with %v — expected it to WAIT under busy_timeout; "+
			"SQLITE_BUSY here means the DSN is missing _pragma=busy_timeout(30000)", err)
	}

	// Release the lock; the deferred tx1 cleanup is explicit so the test does
	// not depend on conn close ordering.
	if err := tx1.Rollback(); err != nil {
		t.Fatal(err)
	}
}
