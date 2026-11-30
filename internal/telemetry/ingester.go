package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/getsentry/sentry-go"
)

const (
	ingestBatchSize  = 500
	ingestIdlePoll   = 5 * time.Second
	ingestMaxBackoff = time.Minute
	// While ingestion keeps failing, report to Sentry again this often so a
	// stuck backlog can't go quiet after the first event.
	ingestReportEvery = 10 * time.Minute
)

// Ingester moves spooled install events into the main database's
// install_events table. It never drops an event because of a database error:
// a failed batch stays in the spool and is retried with backoff. Events are
// removed from the spool only after the main-database transaction commits; a
// crash in between replays them, which INSERT OR IGNORE on
// (dedupe_hash, dedupe_bucket) makes harmless.
type Ingester struct {
	Spool               *Spool
	DB                  *sql.DB
	DedupeWindowSeconds int
	Logger              *slog.Logger
}

// Run ingests until ctx is canceled. Events still spooled at that point are
// picked up by the next Run.
func (in *Ingester) Run(ctx context.Context) {
	if n, err := in.Spool.Len(ctx); err == nil && n > 0 {
		in.Logger.Info("install spool has pending events", "count", n)
	}

	backoff := time.Second
	failing := false
	var failingSince, lastReport time.Time
	for {
		n, err := in.ingestBatch(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			pending, _ := in.Spool.Len(ctx)
			in.Logger.Error("install ingest failed; events stay spooled and will be retried",
				"error", err, "pending", pending, "retry_in", backoff)
			if !failing {
				failingSince = time.Now()
			}
			if !failing || time.Since(lastReport) >= ingestReportEvery {
				sentry.CaptureException(fmt.Errorf("install ingest failing for %s (%d pending): %w",
					time.Since(failingSince).Round(time.Second), pending, err))
				lastReport = time.Now()
			}
			failing = true
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, ingestMaxBackoff)
			continue
		}
		if failing {
			in.Logger.Info("install ingest recovered", "failed_for", time.Since(failingSince).Round(time.Second))
		}
		failing = false
		backoff = time.Second

		if n == ingestBatchSize {
			continue // more waiting
		}
		select {
		case <-ctx.Done():
			return
		case <-in.Spool.notify:
		case <-time.After(ingestIdlePoll):
		}
	}
}

// Drain ingests until the spool is empty, returning the first error.
func (in *Ingester) Drain(ctx context.Context) error {
	for {
		n, err := in.ingestBatch(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
}

// ingestBatch moves up to ingestBatchSize spooled events into install_events
// and returns how many it read from the spool.
func (in *Ingester) ingestBatch(ctx context.Context) (int, error) {
	events, err := in.Spool.peek(ctx, ingestBatchSize)
	if err != nil || len(events) == 0 {
		return 0, err
	}

	// Resolve package IDs before taking the write lock. Names that aren't a
	// known package (typos, other repositories, junk) are skipped.
	ids := make(map[string]int64)
	for _, e := range events {
		if _, ok := ids[e.PackageName]; ok {
			continue
		}
		id, err := lookupAnyPackageID(ctx, in.DB, e.PackageName)
		if err != nil {
			return 0, err
		}
		ids[e.PackageName] = id
	}

	tx, err := in.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("beginning ingest transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	skipped := 0
	for _, e := range events {
		pkgID := ids[e.PackageName]
		if pkgID == 0 {
			skipped++
			continue
		}
		if _, err := insertInstallEvent(ctx, tx, InstallParams{
			PackageID:     pkgID,
			Version:       e.Version,
			IPHash:        e.IPHash,
			UserAgentHash: e.UserAgentHash,
		}, e.ReceivedAt, in.DedupeWindowSeconds); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing ingest transaction: %w", err)
	}

	if skipped > 0 {
		in.Logger.Debug("skipped install events for unknown packages", "count", skipped)
	}

	if err := in.Spool.remove(ctx, events[len(events)-1].id); err != nil {
		// Already committed; the next batch replays these and they're ignored.
		return 0, err
	}
	return len(events), nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
