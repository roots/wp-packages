package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Spool durably queues install events received by the server until the
// ingester moves them into the main database.
//
// Composer's notify-batch is fire-and-forget: it gives up after 3 seconds and
// never retries, so an event that isn't stored while the request is open is
// lost for good. The main database's write lock is shared with the pipeline
// and hourly jobs, so the request path never touches it; it only appends to
// this separate SQLite file, which only the server process opens.
type Spool struct {
	db     *sql.DB
	notify chan struct{}
}

// SpoolEvent is one received install, captured at request time.
type SpoolEvent struct {
	PackageName   string // Composer name, e.g. "wp-plugin/akismet"
	Version       string
	IPHash        string
	UserAgentHash string
	ReceivedAt    time.Time
}

type spooledEvent struct {
	id int64
	SpoolEvent
}

// SpoolPath returns the spool file location for a main database path. It is
// deliberately a separate file: Litestream replicates only the main database.
func SpoolPath(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "install_spool.db")
}

// OpenSpool opens (creating if needed) the spool database at path.
func OpenSpool(path string) (*Spool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("creating spool directory: %w", err)
	}

	// synchronous(FULL): an append is on disk before the request is answered.
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(10000)&_txlock=immediate", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening spool: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS install_spool (
			-- AUTOINCREMENT: ids are never reused, so an ingester's
			-- "DELETE WHERE id <= last ingested id" can't hit an event spooled
			-- after a concurrent ingester emptied the table.
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			package_name TEXT NOT NULL,
			version TEXT NOT NULL,
			ip_hash TEXT NOT NULL,
			user_agent_hash TEXT NOT NULL,
			received_at INTEGER NOT NULL -- unix seconds
		)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("creating spool table: %w", err)
	}

	return &Spool{db: db, notify: make(chan struct{}, 1)}, nil
}

// Close closes the spool database.
func (s *Spool) Close() error {
	return s.db.Close()
}

// Append durably stores events. Callers should pass a context that a client
// disconnect can't cancel.
func (s *Spool) Append(ctx context.Context, events []SpoolEvent) error {
	if len(events) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning spool transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO install_spool (package_name, version, ip_hash, user_agent_hash, received_at)
		VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("preparing spool insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, e := range events {
		if _, err := stmt.ExecContext(ctx, e.PackageName, e.Version, e.IPHash, e.UserAgentHash, e.ReceivedAt.Unix()); err != nil {
			return fmt.Errorf("spooling install event: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing spool transaction: %w", err)
	}

	// Wake the ingester without blocking.
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

// Len returns the number of events waiting to be ingested.
func (s *Spool) Len(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM install_spool`).Scan(&n)
	return n, err
}

// peek returns up to limit of the oldest spooled events.
func (s *Spool) peek(ctx context.Context, limit int) ([]spooledEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, package_name, version, ip_hash, user_agent_hash, received_at
		FROM install_spool ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("reading spool: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []spooledEvent
	for rows.Next() {
		var e spooledEvent
		var receivedAt int64
		if err := rows.Scan(&e.id, &e.PackageName, &e.Version, &e.IPHash, &e.UserAgentHash, &receivedAt); err != nil {
			return nil, fmt.Errorf("scanning spool row: %w", err)
		}
		e.ReceivedAt = time.Unix(receivedAt, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// remove deletes spooled events with id <= maxID.
func (s *Spool) remove(ctx context.Context, maxID int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM install_spool WHERE id <= ?`, maxID); err != nil {
		return fmt.Errorf("removing ingested events from spool: %w", err)
	}
	return nil
}
