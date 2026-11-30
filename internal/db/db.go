package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

func Open(dbPath string) (*sql.DB, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("creating db directory: %w", err)
	}

	// _txlock=immediate makes BeginTx issue BEGIN IMMEDIATE. With the default
	// deferred BEGIN, a transaction that reads before it writes holds a WAL
	// snapshot; if another process (the server, an hourly job) commits in
	// between, the upgrade to a write lock fails with SQLITE_BUSY immediately
	// and busy_timeout never applies. Taking the write lock at BEGIN lets
	// busy_timeout wait for it instead.
	//
	// Don't set journal_size_limit: shrinking the WAL file underneath
	// Litestream makes it take a full database snapshot while holding the
	// write lock (see "Checkpointing" in docs/operations.md).
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(30000)&_pragma=mmap_size(268435456)&_pragma=cache_size(-65536)&_pragma=wal_autocheckpoint(0)&_txlock=immediate", dbPath)

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("pinging database: %w", err)
	}

	return db, nil
}
