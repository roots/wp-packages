package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/roots/wp-packages/internal/packages"
)

const (
	// metaKeyWatermark is the site_meta key for the last processed event ID.
	metaKeyWatermark = "aggregate_watermark"

	// retentionDays controls how long raw events are kept after aggregation.
	// Must be > 30 so the 30d window query has full data. Set conservatively
	// high since incremental aggregation decouples retention from performance.
	retentionDays = 365
)

// AggregateResult holds the outcome of an aggregation run.
type AggregateResult struct {
	PackagesUpdated int64
	PackagesReset   int64
	EventsPruned    int64
	Steps           []StepTiming
}

// StepTiming records how long one aggregation step took. For steps that write
// to the main database, LockWait is the time spent waiting for the write lock
// and Duration is how long the lock was then held (exec + commit) — i.e. how
// long every other writer (pipeline, server, check-status) was blocked.
type StepTiming struct {
	Name     string
	Write    bool
	Failed   bool // the write lock couldn't be acquired
	LockWait time.Duration
	Duration time.Duration
}

// AggregateInstalls incrementally aggregates install events into monthly_installs
// and recomputes per-package counters. Only events newer than the stored watermark
// are processed, keeping runtime proportional to new events rather than total history.
//
// Each write runs in its own short transaction rather than one long one, so the
// write lock is released between steps and other processes can interleave.
func AggregateInstalls(ctx context.Context, db *sql.DB) (AggregateResult, error) {
	now := time.Now().UTC()
	thirtyDaysAgo := now.AddDate(0, 0, -30).Format(time.RFC3339)
	retentionCutoff := now.AddDate(0, 0, -retentionDays).Format(time.RFC3339)

	// 1. Read watermark (last processed event ID)
	watermark, err := readWatermark(ctx, db)
	if err != nil {
		return AggregateResult{}, err
	}

	// 2. Find the new high-water mark
	var newWatermark int64
	if err := db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(id), 0) FROM install_events`,
	).Scan(&newWatermark); err != nil {
		return AggregateResult{}, fmt.Errorf("reading max event id: %w", err)
	}

	// Everything below runs on one connection: the TEMP tables used by the
	// counter recompute are per-connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		return AggregateResult{}, fmt.Errorf("acquiring connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	r := &stepRecorder{conn: conn}
	var result AggregateResult
	// Return the steps that ran even on failure: a step that timed out
	// waiting for the write lock is exactly what the timings are for.
	fail := func(err error) (AggregateResult, error) {
		return AggregateResult{Steps: r.steps}, err
	}

	// 3. Incrementally upsert monthly counts and update last_installed_at
	//    from new events only. Wrap with watermark save in a transaction so
	//    we never double-count if the process crashes mid-run. Both
	//    statements are bounded by newWatermark: events the server commits
	//    after it was read (e.g. while waiting for the write lock) belong to
	//    the next run, which starts from the saved watermark.
	if newWatermark > watermark {
		err := r.write(ctx, "incremental", func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO monthly_installs (package_id, month, installs)
				SELECT package_id,
					strftime('%Y-%m', created_at, 'utc') AS month,
					COUNT(*) AS installs
				FROM install_events
				WHERE id > ? AND id <= ?
				GROUP BY package_id, strftime('%Y-%m', created_at, 'utc')
				ON CONFLICT(package_id, month) DO UPDATE SET installs = installs + excluded.installs`,
				watermark, newWatermark); err != nil {
				return fmt.Errorf("upserting monthly installs: %w", err)
			}

			// Update last_installed_at only if we have a newer timestamp
			if _, err := tx.ExecContext(ctx, `
				UPDATE packages SET last_installed_at = sub.last_at
				FROM (
					SELECT package_id, MAX(created_at) AS last_at
					FROM install_events
					WHERE id > ? AND id <= ?
					GROUP BY package_id
				) sub
				WHERE packages.id = sub.package_id
				AND (packages.last_installed_at IS NULL OR sub.last_at > packages.last_installed_at)`,
				watermark, newWatermark); err != nil {
				return fmt.Errorf("updating last_installed_at: %w", err)
			}

			// Save watermark inside the same transaction
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO site_meta (key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
				metaKeyWatermark, strconv.FormatInt(newWatermark, 10)); err != nil {
				return fmt.Errorf("saving watermark: %w", err)
			}
			return nil
		})
		if err != nil {
			return fail(err)
		}
	}

	// 4–5. Recompute per-package total and 30d counters.
	if err := recomputeCounters(ctx, r, thirtyDaysAgo, &result); err != nil {
		return fail(err)
	}

	// 6. Prune old events beyond the retention window
	if err := r.write(ctx, "prune", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			DELETE FROM install_events WHERE created_at < ?`, retentionCutoff)
		if err != nil {
			return fmt.Errorf("pruning old events: %w", err)
		}
		result.EventsPruned, _ = res.RowsAffected()
		return nil
	}); err != nil {
		return fail(err)
	}

	// 7. Refresh site-wide stats
	if err := r.write(ctx, "refresh_site_stats", func(tx *sql.Tx) error {
		return packages.RefreshSiteStats(ctx, tx)
	}); err != nil {
		return fail(err)
	}

	result.Steps = r.steps
	return result, nil
}

// recomputeCounters refreshes wp_packages_installs_total (from
// monthly_installs) and wp_packages_installs_30d (from install_events).
//
// SQLite takes the database write lock as soon as an UPDATE starts, so an
// UPDATE ... FROM (aggregate subquery) holds that lock for the whole scan and
// GROUP BY. Instead the aggregates are computed into TEMP tables first, which
// only needs a WAL read snapshot of the main database, and the UPDATEs then
// touch only rows whose value actually changed, keeping both the lock window
// and the WAL small.
//
// The reset steps' candidate rows are found the same way. Their filters are on
// counter columns stored after versions_json, so evaluating them means reading
// every row's overflow pages (~the whole table, seconds on production); done
// under the write lock that blocked every other writer for that long.
func recomputeCounters(ctx context.Context, r *stepRecorder, thirtyDaysAgo string, result *AggregateResult) error {
	dropTemp := func() {
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.agg_totals`)
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.agg_30d`)
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.reset_total_ids`)
		_, _ = r.conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.reset_30d_ids`)
	}
	dropTemp()
	defer dropTemp()

	// Read-only against main: no write lock held while aggregating.
	if err := r.read(ctx, "aggregate_totals", `
		CREATE TEMP TABLE agg_totals AS
		SELECT package_id, SUM(installs) AS total
		FROM monthly_installs
		GROUP BY package_id`); err != nil {
		return fmt.Errorf("aggregating total installs: %w", err)
	}
	if err := r.read(ctx, "aggregate_30d", `
		CREATE TEMP TABLE agg_30d AS
		SELECT package_id, COUNT(*) AS recent
		FROM install_events
		WHERE created_at >= ?
		GROUP BY package_id`, thirtyDaysAgo); err != nil {
		return fmt.Errorf("aggregating 30d installs: %w", err)
	}

	// Packages whose counters should drop to zero. update_totals/update_30d
	// only touch packages that are in agg_totals/agg_30d, so these sets don't
	// change between here and the reset writes below.
	if err := r.read(ctx, "find_reset_totals", `
		CREATE TEMP TABLE reset_total_ids AS
		SELECT id FROM packages
		WHERE (wp_packages_installs_total > 0 OR last_installed_at IS NOT NULL)
		AND id NOT IN (SELECT package_id FROM temp.agg_totals)`); err != nil {
		return fmt.Errorf("finding stale total counts: %w", err)
	}
	if err := r.read(ctx, "find_reset_30d", `
		CREATE TEMP TABLE reset_30d_ids AS
		SELECT id FROM packages
		WHERE wp_packages_installs_30d > 0
		AND id NOT IN (SELECT package_id FROM temp.agg_30d)`); err != nil {
		return fmt.Errorf("finding stale 30d counts: %w", err)
	}

	if err := r.write(ctx, "update_totals", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE packages SET wp_packages_installs_total = t.total
			FROM temp.agg_totals t
			WHERE packages.id = t.package_id
			AND packages.wp_packages_installs_total IS NOT t.total`)
		if err != nil {
			return fmt.Errorf("updating total installs: %w", err)
		}
		result.PackagesUpdated, _ = res.RowsAffected()
		return nil
	}); err != nil {
		return err
	}

	// Reset totals for packages with no monthly data
	if err := r.write(ctx, "reset_totals", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE packages SET
				wp_packages_installs_total = 0,
				last_installed_at = NULL
			WHERE id IN (SELECT id FROM temp.reset_total_ids)
			AND (wp_packages_installs_total > 0 OR last_installed_at IS NOT NULL)`); err != nil {
			return fmt.Errorf("resetting stale total counts: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := r.write(ctx, "update_30d", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE packages SET wp_packages_installs_30d = r.recent
			FROM temp.agg_30d r
			WHERE packages.id = r.package_id
			AND packages.wp_packages_installs_30d IS NOT r.recent`); err != nil {
			return fmt.Errorf("updating 30d installs: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Reset 30d for packages with no recent events
	return r.write(ctx, "reset_30d", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE packages SET wp_packages_installs_30d = 0
			WHERE id IN (SELECT id FROM temp.reset_30d_ids)
			AND wp_packages_installs_30d > 0`)
		if err != nil {
			return fmt.Errorf("resetting stale 30d counts: %w", err)
		}
		result.PackagesReset, _ = res.RowsAffected()
		return nil
	})
}

// stepRecorder runs aggregation steps on a single connection and records
// their timings.
type stepRecorder struct {
	conn  *sql.Conn
	steps []StepTiming
}

// read runs a statement that doesn't write to the main database (e.g. filling
// a TEMP table) and records its duration.
func (r *stepRecorder) read(ctx context.Context, name, query string, args ...any) error {
	start := time.Now()
	if _, err := r.conn.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	r.steps = append(r.steps, StepTiming{Name: name, Duration: time.Since(start)})
	return nil
}

// write runs fn in its own transaction and records the time spent waiting for
// the write lock separately from the time it was held. The DSN's
// _txlock=immediate makes BeginTx issue BEGIN IMMEDIATE, so the write lock is
// acquired (or waited for) inside BeginTx.
func (r *stepRecorder) write(ctx context.Context, name string, fn func(tx *sql.Tx) error) error {
	start := time.Now()
	tx, err := r.conn.BeginTx(ctx, nil)
	if err != nil {
		wait := time.Since(start)
		r.steps = append(r.steps, StepTiming{Name: name, Write: true, Failed: true, LockWait: wait})
		return fmt.Errorf("%s: beginning transaction after %v: %w", name, wait.Round(time.Millisecond), err)
	}
	defer func() { _ = tx.Rollback() }()
	acquired := time.Now()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: committing: %w", name, err)
	}

	r.steps = append(r.steps, StepTiming{
		Name:     name,
		Write:    true,
		LockWait: acquired.Sub(start),
		Duration: time.Since(acquired),
	})
	return nil
}

func readWatermark(ctx context.Context, db *sql.DB) (int64, error) {
	val, err := packages.GetMeta(ctx, db, metaKeyWatermark)
	if err != nil {
		return 0, fmt.Errorf("reading watermark: %w", err)
	}
	if val == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parsing watermark %q: %w", val, err)
	}
	return n, nil
}
