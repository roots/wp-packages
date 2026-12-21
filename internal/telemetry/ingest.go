package telemetry

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/roots/wp-packages/internal/composer"
)

// RecordInstall inserts an install event with bucket-based deduplication.
// Uses INSERT OR IGNORE with the UNIQUE(dedupe_hash, dedupe_bucket) constraint.
// Returns true if a new row was inserted, false if deduplicated.
func RecordInstall(ctx context.Context, db *sql.DB, params InstallParams, dedupeWindowSeconds int) (bool, error) {
	return insertInstallEvent(ctx, db, params, time.Now(), dedupeWindowSeconds)
}

// insertInstallEvent inserts one install event received at receivedAt. The
// dedupe bucket and created_at come from receivedAt, not the insert time, so
// re-inserting the same received event (e.g. replaying the spool after a
// crash) is ignored by the UNIQUE(dedupe_hash, dedupe_bucket) constraint.
func insertInstallEvent(ctx context.Context, db execer, params InstallParams, receivedAt time.Time, dedupeWindowSeconds int) (bool, error) {
	if dedupeWindowSeconds <= 0 {
		dedupeWindowSeconds = 3600
	}
	receivedAt = receivedAt.UTC()
	bucket := receivedAt.Unix() / int64(dedupeWindowSeconds)
	dedupeHash := computeDedupeHash(params.IPHash, params.PackageID, params.Version, params.UserAgentHash)

	result, err := db.ExecContext(ctx, `
		INSERT OR IGNORE INTO install_events
			(package_id, version, ip_hash, user_agent_hash, dedupe_bucket, dedupe_hash, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		params.PackageID, params.Version, params.IPHash, params.UserAgentHash,
		bucket, dedupeHash, receivedAt.Format(time.RFC3339),
	)
	if err != nil {
		return false, fmt.Errorf("inserting install event: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking rows affected: %w", err)
	}
	return rows > 0, nil
}

// execer is satisfied by *sql.DB, *sql.Conn and *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// InstallParams holds the parameters for recording an install event.
type InstallParams struct {
	PackageID     int64
	Version       string
	IPHash        string
	UserAgentHash string
}

// ipHashKey keys HashIP. There are few enough IPv4 addresses to reverse a
// plain hash by trying them all, so the key is random per process and never
// stored. A restart therefore starts a new dedupe scope: a client that
// repeats an install just before and just after one is counted twice.
var ipHashKey = newIPHashKey()

func newIPHashKey() []byte {
	key := make([]byte, sha256.Size)
	_, _ = rand.Read(key) // never returns an error
	return key
}

// HashIP returns a keyed SHA-256 hex digest of an IP address string. Digests
// are only comparable within one process; see ipHashKey.
func HashIP(ip string) string {
	mac := hmac.New(sha256.New, ipHashKey)
	mac.Write([]byte(ip))
	return fmt.Sprintf("%x", mac.Sum(nil))
}

// HashUserAgent returns the SHA-256 hex digest of a User-Agent string.
func HashUserAgent(ua string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(ua)))
}

func computeDedupeHash(ipHash string, packageID int64, version, userAgentHash string) string {
	input := fmt.Sprintf("%s%d%s%s", ipHash, packageID, version, userAgentHash)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
}

// IsPackageName reports whether a Composer name could be a WP Packages
// package (wp-plugin/* or wp-theme/*), without touching the database.
func IsPackageName(composerName string) bool {
	vendor, slug, ok := strings.Cut(composerName, "/")
	return ok && slug != "" && composer.PackageType(vendor) != ""
}

// lookupAnyPackageID finds the package ID for a Composer package name whether
// or not the package is currently active: a closed package is still installed
// from existing lock files, and one closed between receipt and ingestion
// still gets the installs that arrived while it was active. Returns 0 if no
// such package exists.
func lookupAnyPackageID(ctx context.Context, db *sql.DB, composerName string) (int64, error) {
	parts := strings.SplitN(composerName, "/", 2)
	if len(parts) != 2 {
		return 0, nil
	}
	pkgType := composer.PackageType(parts[0])
	if pkgType == "" {
		return 0, nil
	}
	var id int64
	err := db.QueryRowContext(ctx,
		`SELECT id FROM packages WHERE type = ? AND name = ?`, pkgType, parts[1],
	).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("looking up package %s: %w", composerName, err)
	}
	return id, nil
}

// RecordDirect writes events straight into the main database. It is the
// fallback when the spool is unavailable; unlike the spool it loses the
// events if the main database stays locked until ctx ends.
func RecordDirect(ctx context.Context, db *sql.DB, events []SpoolEvent, dedupeWindowSeconds int) error {
	_, err := insertEvents(ctx, db, events, dedupeWindowSeconds)
	return err
}

// insertEvents writes events into install_events in one transaction, after
// resolving package IDs outside it. Events for names that aren't a known
// package are skipped and counted.
func insertEvents(ctx context.Context, db *sql.DB, events []SpoolEvent, dedupeWindowSeconds int) (skipped int, err error) {
	ids := make(map[string]int64)
	for _, e := range events {
		if _, ok := ids[e.PackageName]; ok {
			continue
		}
		id, err := lookupAnyPackageID(ctx, db, e.PackageName)
		if err != nil {
			return 0, err
		}
		ids[e.PackageName] = id
	}
	known := 0
	for _, id := range ids {
		if id != 0 {
			known++
		}
	}
	if known == 0 {
		// Nothing to write; don't take the main database's write lock.
		return len(events), nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("beginning install events transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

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
		}, e.ReceivedAt, dedupeWindowSeconds); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing install events transaction: %w", err)
	}
	return skipped, nil
}

// LookupPackageID finds the package ID for a Composer package name (e.g. "wp-plugin/akismet").
// Returns 0 if not found or inactive.
func LookupPackageID(ctx context.Context, db *sql.DB, composerName string) (int64, error) {
	parts := strings.SplitN(composerName, "/", 2)
	if len(parts) != 2 {
		return 0, nil
	}

	vendor := parts[0]
	slug := parts[1]

	pkgType := composer.PackageType(vendor)
	if pkgType == "" {
		return 0, nil
	}

	var id int64
	err := db.QueryRowContext(ctx,
		`SELECT id FROM packages WHERE type = ? AND name = ? AND is_active = 1`,
		pkgType, slug,
	).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("looking up package %s: %w", composerName, err)
	}
	return id, nil
}
