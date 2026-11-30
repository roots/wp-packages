package db

import (
	"context"
	"testing"
	"time"
)

// TestReadThenWriteTxSurvivesConcurrentCommit reproduces the pipeline's
// "inserting sync run: database is locked" failure: a transaction reads, a
// second process commits a write, then the transaction tries to write. With a
// deferred BEGIN the write fails with SQLITE_BUSY immediately (stale WAL
// snapshot, busy_timeout not consulted). With BEGIN IMMEDIATE the second
// writer waits for the transaction instead.
func TestReadThenWriteTxSurvivesConcurrentCommit(t *testing.T) {
	ctx := context.Background()
	dbPath := t.TempDir() + "/test.db"

	a, err := Open(dbPath)
	if err != nil {
		t.Fatalf("opening db a: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })

	b, err := Open(dbPath)
	if err != nil {
		t.Fatalf("opening db b: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })

	if _, err := a.ExecContext(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER)`); err != nil {
		t.Fatalf("creating table: %v", err)
	}

	tx, err := a.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	var max int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(v), 0) FROM t`).Scan(&max); err != nil {
		t.Fatalf("select: %v", err)
	}

	// Another connection writes while the transaction is open. Under a
	// deferred BEGIN this commits right away; under BEGIN IMMEDIATE it blocks
	// until the transaction finishes.
	otherDone := make(chan error, 1)
	go func() {
		_, err := b.ExecContext(ctx, `INSERT INTO t (v) VALUES (100)`)
		otherDone <- err
	}()

	select {
	case err := <-otherDone:
		otherDone <- err
	case <-time.After(200 * time.Millisecond):
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO t (v) VALUES (?)`, max+1); err != nil {
		t.Fatalf("insert after concurrent commit: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	select {
	case err := <-otherDone:
		if err != nil {
			t.Fatalf("concurrent insert: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent insert never completed")
	}
}

// TestReadThenWriteTxWaitsForInFlightWriter covers the other half of the same
// failure: the read-then-write transaction tries to upgrade while another
// process still holds the write lock (e.g. a long aggregate UPDATE). SQLite
// skips the busy handler for a transaction that already holds a read
// snapshot, so a deferred BEGIN fails instantly with SQLITE_BUSY (5) — the
// exact error seen in production — instead of waiting busy_timeout.
func TestReadThenWriteTxWaitsForInFlightWriter(t *testing.T) {
	ctx := context.Background()
	dbPath := t.TempDir() + "/test.db"

	a, err := Open(dbPath)
	if err != nil {
		t.Fatalf("opening db a: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })

	b, err := Open(dbPath)
	if err != nil {
		t.Fatalf("opening db b: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })

	if _, err := a.ExecContext(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER)`); err != nil {
		t.Fatalf("creating table: %v", err)
	}

	// b holds the write lock for a while.
	holder, err := b.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}
	if _, err := holder.ExecContext(ctx, `INSERT INTO t (v) VALUES (100)`); err != nil {
		t.Fatalf("holder insert: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		tx, err := a.BeginTx(ctx, nil)
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = tx.Rollback() }()
		var max int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(v), 0) FROM t`).Scan(&max); err != nil {
			done <- err
			return
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO t (v) VALUES (?)`, max+1); err != nil {
			done <- err
			return
		}
		done <- tx.Commit()
	}()

	time.Sleep(200 * time.Millisecond)
	if err := holder.Commit(); err != nil {
		t.Fatalf("holder commit: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("read-then-write tx: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read-then-write tx never completed")
	}

	var max int
	if err := a.QueryRowContext(ctx, `SELECT MAX(v) FROM t`).Scan(&max); err != nil {
		t.Fatalf("final select: %v", err)
	}
	if max != 101 {
		t.Fatalf("expected tx to see holder's row and insert 101, got max %d", max)
	}
}

func TestOpenSetsJournalSizeLimit(t *testing.T) {
	database, err := Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("opening db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	var limit int64
	if err := database.QueryRow(`PRAGMA journal_size_limit`).Scan(&limit); err != nil {
		t.Fatalf("reading journal_size_limit: %v", err)
	}
	if limit != WALSizeLimit {
		t.Fatalf("journal_size_limit = %d, want %d", limit, WALSizeLimit)
	}
}
