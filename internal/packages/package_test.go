package packages

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/roots/wp-packages/internal/db"
)

func setupTestDB(t *testing.T) *sql.DB {
	t.Helper()
	return setupTestDBAt(t, ":memory:")
}

func setupTestDBAt(t *testing.T, path string) *sql.DB {
	t.Helper()

	database, err := db.Open(path)
	if err != nil {
		t.Fatalf("opening test db: %v", err)
	}

	// Create packages table inline (avoid embed dependency in tests)
	_, err = database.Exec(`
		CREATE TABLE packages (
			id INTEGER PRIMARY KEY,
			type TEXT NOT NULL CHECK(type IN ('plugin','theme')),
			name TEXT NOT NULL,
			display_name TEXT,
			description TEXT,
			author TEXT,
			homepage TEXT,
			slug_url TEXT,
			versions_json TEXT NOT NULL DEFAULT '{}',
			downloads INTEGER NOT NULL DEFAULT 0,
			active_installs INTEGER NOT NULL DEFAULT 0,
			current_version TEXT,
			wporg_version TEXT,
			rating REAL,
			num_ratings INTEGER NOT NULL DEFAULT 0,
			is_active INTEGER NOT NULL DEFAULT 1,
			permanently_closed INTEGER NOT NULL DEFAULT 0,
			last_committed TEXT,
			last_synced_at TEXT,
			last_sync_run_id INTEGER,
			trunk_revision INTEGER,
			content_hash TEXT,
			deployed_hash TEXT,
			content_changed_at TEXT,
			published_times_json TEXT,
			wp_packages_installs_total INTEGER NOT NULL DEFAULT 0,
			wp_packages_installs_30d INTEGER NOT NULL DEFAULT 0,
			last_installed_at TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			UNIQUE(type, name)
		);
			CREATE TABLE sync_runs (
				id INTEGER PRIMARY KEY,
				started_at TEXT NOT NULL,
				finished_at TEXT,
				status TEXT NOT NULL,
				meta_json TEXT NOT NULL DEFAULT '{}'
			);
			CREATE TABLE package_stats (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				active_plugins INTEGER NOT NULL DEFAULT 0,
				active_themes INTEGER NOT NULL DEFAULT 0,
				plugin_installs INTEGER NOT NULL DEFAULT 0,
				theme_installs INTEGER NOT NULL DEFAULT 0,
				installs_30d INTEGER NOT NULL DEFAULT 0,
				updated_at TEXT NOT NULL DEFAULT ''
			);
		`)
	if err != nil {
		t.Fatalf("creating tables: %v", err)
	}

	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestUpsertShellPackage(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	lc := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	err := UpsertShellPackage(ctx, database, "plugin", "akismet", &lc)
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}

	// Verify row exists
	var name string
	var isActive int
	err = database.QueryRow("SELECT name, is_active FROM packages WHERE type='plugin' AND name='akismet'").Scan(&name, &isActive)
	if err != nil {
		t.Fatalf("querying: %v", err)
	}
	if name != "akismet" || isActive != 1 {
		t.Errorf("got name=%s active=%d", name, isActive)
	}

	// Upsert with older date should not update last_committed
	olderLC := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	err = UpsertShellPackage(ctx, database, "plugin", "akismet", &olderLC)
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	var lastCommitted string
	_ = database.QueryRow("SELECT last_committed FROM packages WHERE name='akismet'").Scan(&lastCommitted)
	if lastCommitted != "2026-01-15T00:00:00Z" {
		t.Errorf("last_committed should not have been overwritten, got %s", lastCommitted)
	}

	// Upsert with newer date should update
	newerLC := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	err = UpsertShellPackage(ctx, database, "plugin", "akismet", &newerLC)
	if err != nil {
		t.Fatalf("third upsert: %v", err)
	}
	_ = database.QueryRow("SELECT last_committed FROM packages WHERE name='akismet'").Scan(&lastCommitted)
	if lastCommitted != "2026-03-01T00:00:00Z" {
		t.Errorf("last_committed should have been updated, got %s", lastCommitted)
	}
}

func TestUpsertPackage(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	ver := "5.0"
	pkg := &Package{
		Type:           "plugin",
		Name:           "akismet",
		VersionsJSON:   `{"5.0":"https://example.com/5.0.zip"}`,
		CurrentVersion: &ver,
		IsActive:       true,
		Downloads:      1000,
	}

	err := UpsertPackage(ctx, database, pkg)
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}

	var downloads int64
	_ = database.QueryRow("SELECT downloads FROM packages WHERE name='akismet'").Scan(&downloads)
	if downloads != 1000 {
		t.Errorf("downloads = %d, want 1000", downloads)
	}

	// Update same package
	pkg.Downloads = 2000
	err = UpsertPackage(ctx, database, pkg)
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	_ = database.QueryRow("SELECT downloads FROM packages WHERE name='akismet'").Scan(&downloads)
	if downloads != 2000 {
		t.Errorf("downloads = %d, want 2000", downloads)
	}
}

func TestNormalizeAndStoreVersionsUsesWporgVersion(t *testing.T) {
	wporgVersion := "10.7.0"
	pkg := &Package{
		WporgVersion: &wporgVersion,
		RawVersions: map[string]string{
			"10.6.0":    "https://example.com/10.6.0.zip",
			"10.7.0":    "https://example.com/10.7.0.zip",
			"10.8.0":    "https://example.com/10.8.0.zip",
			"dev-trunk": "https://example.com/trunk.zip",
		},
	}

	count, pendingStable, err := pkg.NormalizeAndStoreVersions()
	if err != nil {
		t.Fatalf("normalizing versions: %v", err)
	}
	if count != 3 {
		t.Fatalf("NormalizeAndStoreVersions returned %d entries, want 3", count)
	}
	if !pendingStable {
		t.Fatal("pendingStable = false, want true (10.8.0 was filtered out)")
	}
	if pkg.CurrentVersion == nil || *pkg.CurrentVersion != "10.7.0" {
		t.Fatalf("CurrentVersion = %v, want 10.7.0", pkg.CurrentVersion)
	}

	var versions map[string]string
	if err := json.Unmarshal([]byte(pkg.VersionsJSON), &versions); err != nil {
		t.Fatalf("unmarshaling versions: %v", err)
	}
	if _, ok := versions["10.8.0"]; ok {
		t.Fatal("10.8.0 should have been filtered out")
	}
	if versions["10.7.0"] == "" {
		t.Fatal("10.7.0 should remain")
	}
}

func TestDeactivatePackage(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	pkg := &Package{
		Type:         "plugin",
		Name:         "dead-plugin",
		VersionsJSON: "{}",
		IsActive:     true,
	}
	_ = UpsertPackage(ctx, database, pkg)

	var id int64
	_ = database.QueryRow("SELECT id FROM packages WHERE name='dead-plugin'").Scan(&id)

	err := DeactivatePackage(ctx, database, id)
	if err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	var isActive int
	var contentChangedAt *string
	_ = database.QueryRow("SELECT is_active, content_changed_at FROM packages WHERE id=?", id).Scan(&isActive, &contentChangedAt)
	if isActive != 0 {
		t.Error("package should be inactive")
	}
	if contentChangedAt == nil {
		t.Error("content_changed_at should be set after deactivation")
	}
}

// TestStatusChangeUpdatesContentChangedAt simulates the check-status flow:
// an active package is deactivated (closure), then reactivated (re-opening).
// Both transitions must set content_changed_at so the changes feed and
// DB-driven sync pick them up.
func TestStatusChangeUpdatesContentChangedAt(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	pkg := &Package{
		Type: "plugin", Name: "status-test", VersionsJSON: "{}", IsActive: true,
	}
	_ = UpsertPackage(ctx, database, pkg)

	var id int64
	_ = database.QueryRow("SELECT id FROM packages WHERE name='status-test'").Scan(&id)

	// Verify content_changed_at starts unset
	var initial *string
	_ = database.QueryRow("SELECT content_changed_at FROM packages WHERE id=?", id).Scan(&initial)
	if initial != nil {
		t.Fatal("content_changed_at should be nil before any status change")
	}

	// Deactivate (simulates check-status detecting a closure via wp.org 404)
	if err := DeactivatePackage(ctx, database, id); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	var afterDeactivate string
	var isActive int
	_ = database.QueryRow("SELECT is_active, content_changed_at FROM packages WHERE id=?", id).Scan(&isActive, &afterDeactivate)
	if isActive != 0 {
		t.Error("expected inactive after deactivation")
	}
	if afterDeactivate == "" {
		t.Fatal("content_changed_at should be set after deactivation")
	}

	// Reactivate (simulates check-status detecting a re-opening)
	if err := ReactivatePackage(ctx, database, id); err != nil {
		t.Fatalf("reactivate: %v", err)
	}

	var afterReactivate string
	_ = database.QueryRow("SELECT is_active, content_changed_at FROM packages WHERE id=?", id).Scan(&isActive, &afterReactivate)
	if isActive != 1 {
		t.Error("expected active after reactivation")
	}
	if afterReactivate == "" {
		t.Fatal("content_changed_at should be set after reactivation")
	}
	if afterReactivate < afterDeactivate {
		t.Errorf("reactivation timestamp (%s) should be >= deactivation timestamp (%s)",
			afterReactivate, afterDeactivate)
	}
}

func TestRefreshSiteStats(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	cur := "1.0.0"
	p1 := &Package{
		Type:                    "plugin",
		Name:                    "plugin-one",
		VersionsJSON:            "{}",
		CurrentVersion:          &cur,
		IsActive:                true,
		WpPackagesInstallsTotal: 100,
		WpPackagesInstalls30d:   25,
	}
	p2 := &Package{
		Type:                    "plugin",
		Name:                    "plugin-two",
		VersionsJSON:            "{}",
		CurrentVersion:          &cur,
		IsActive:                false,
		WpPackagesInstallsTotal: 999,
		WpPackagesInstalls30d:   999,
	}
	t1 := &Package{
		Type:                    "theme",
		Name:                    "theme-one",
		VersionsJSON:            "{}",
		CurrentVersion:          &cur,
		IsActive:                true,
		WpPackagesInstallsTotal: 50,
		WpPackagesInstalls30d:   5,
	}

	if err := UpsertPackage(ctx, database, p1); err != nil {
		t.Fatalf("upserting plugin-one: %v", err)
	}
	if err := UpsertPackage(ctx, database, p2); err != nil {
		t.Fatalf("upserting plugin-two: %v", err)
	}
	if err := UpsertPackage(ctx, database, t1); err != nil {
		t.Fatalf("upserting theme-one: %v", err)
	}

	// Install counters are maintained by telemetry aggregation, not package upserts.
	if _, err := database.Exec(`UPDATE packages SET wp_packages_installs_total = 100, wp_packages_installs_30d = 25 WHERE name = 'plugin-one'`); err != nil {
		t.Fatalf("updating plugin-one counters: %v", err)
	}
	if _, err := database.Exec(`UPDATE packages SET wp_packages_installs_total = 999, wp_packages_installs_30d = 999 WHERE name = 'plugin-two'`); err != nil {
		t.Fatalf("updating plugin-two counters: %v", err)
	}
	if _, err := database.Exec(`UPDATE packages SET wp_packages_installs_total = 50, wp_packages_installs_30d = 5 WHERE name = 'theme-one'`); err != nil {
		t.Fatalf("updating theme-one counters: %v", err)
	}

	if err := RefreshSiteStats(ctx, database); err != nil {
		t.Fatalf("refreshing site stats: %v", err)
	}

	var activePlugins, activeThemes, pluginInstalls, themeInstalls, installs30d int
	err := database.QueryRow(`SELECT active_plugins, active_themes, plugin_installs, theme_installs, installs_30d FROM package_stats WHERE id = 1`).Scan(
		&activePlugins, &activeThemes, &pluginInstalls, &themeInstalls, &installs30d,
	)
	if err != nil {
		t.Fatalf("querying package_stats: %v", err)
	}

	if activePlugins != 1 {
		t.Errorf("active_plugins = %d, want 1", activePlugins)
	}
	if activeThemes != 1 {
		t.Errorf("active_themes = %d, want 1", activeThemes)
	}
	if pluginInstalls != 100 {
		t.Errorf("plugin_installs = %d, want 100", pluginInstalls)
	}
	if themeInstalls != 50 {
		t.Errorf("theme_installs = %d, want 50", themeInstalls)
	}
	if installs30d != 30 {
		t.Errorf("installs_30d = %d, want 30", installs30d)
	}
}

func TestGetPackagesNeedingUpdate(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	// Package with no last_synced_at — needs update
	lc := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = UpsertShellPackage(ctx, database, "plugin", "needs-update", &lc)

	// Package already synced recently — does not need update
	synced := time.Now().UTC()
	pkg := &Package{
		Type:          "plugin",
		Name:          "up-to-date",
		VersionsJSON:  "{}",
		IsActive:      true,
		LastCommitted: &lc,
		LastSyncedAt:  &synced,
	}
	_ = UpsertPackage(ctx, database, pkg)

	pkgs, err := GetPackagesNeedingUpdate(ctx, database, UpdateQueryOpts{Type: "plugin"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("expected 1 package needing update, got %d", len(pkgs))
	}
	if pkgs[0].Name != "needs-update" {
		t.Errorf("got name=%s, want needs-update", pkgs[0].Name)
	}
}

func TestGetAllPackages(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	_ = UpsertPackage(ctx, database, &Package{
		Type: "plugin", Name: "akismet", VersionsJSON: "{}", IsActive: true,
	})
	_ = UpsertPackage(ctx, database, &Package{
		Type: "theme", Name: "astra", VersionsJSON: "{}", IsActive: true,
	})
	_ = UpsertPackage(ctx, database, &Package{
		Type: "plugin", Name: "closed-plugin", VersionsJSON: "{}", IsActive: false,
	})

	t.Run("all types", func(t *testing.T) {
		pkgs, err := GetAllPackages(ctx, database, "all")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if len(pkgs) != 3 {
			t.Errorf("expected 3 packages, got %d", len(pkgs))
		}
	})

	t.Run("filter by type", func(t *testing.T) {
		pkgs, err := GetAllPackages(ctx, database, "plugin")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if len(pkgs) != 2 {
			t.Errorf("expected 2 plugins, got %d", len(pkgs))
		}
	})

	t.Run("includes inactive", func(t *testing.T) {
		pkgs, err := GetAllPackages(ctx, database, "plugin")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		var found bool
		for _, p := range pkgs {
			if p.Name == "closed-plugin" && !p.IsActive {
				found = true
			}
		}
		if !found {
			t.Error("expected inactive plugin to be included")
		}
	})
}

func TestReactivatePackage(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	_ = UpsertPackage(ctx, database, &Package{
		Type: "plugin", Name: "closed-plugin", VersionsJSON: "{}", IsActive: false,
	})

	pkgs, _ := GetAllPackages(ctx, database, "")
	if pkgs[0].IsActive {
		t.Fatal("expected package to start inactive")
	}

	if err := ReactivatePackage(ctx, database, pkgs[0].ID); err != nil {
		t.Fatalf("reactivate: %v", err)
	}

	pkgs, _ = GetAllPackages(ctx, database, "")
	if !pkgs[0].IsActive {
		t.Error("expected package to be active after reactivation")
	}

	var contentChangedAt *string
	_ = database.QueryRow("SELECT content_changed_at FROM packages WHERE id=?", pkgs[0].ID).Scan(&contentChangedAt)
	if contentChangedAt == nil {
		t.Error("content_changed_at should be set after reactivation")
	}
}

// TestReactivatedPackageIsRequeued covers the closure/reopen lifecycle that
// stranded a batch of plugins at their pre-closure versions: a package is
// deactivated while wp.org has it closed, releases are tagged in SVN during
// that window, and the package is later reopened. MarkPackagesChanged only
// touches active rows, so those commits are lost and last_committed stays
// behind last_synced_at. Reactivation must therefore clear last_synced_at,
// otherwise the row looks permanently up to date and never re-syncs.
func TestReactivatedPackageIsRequeued(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	committed := time.Date(2026, 3, 23, 0, 0, 0, 0, time.UTC)
	synced := time.Date(2026, 3, 26, 0, 0, 0, 0, time.UTC)
	if err := UpsertPackage(ctx, database, &Package{
		Type: "plugin", Name: "closed-then-reopened", VersionsJSON: `{"1.0.0":"url"}`,
		IsActive: true, LastCommitted: &committed, LastSyncedAt: &synced,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	var id int64
	if err := database.QueryRow("SELECT id FROM packages WHERE name='closed-then-reopened'").Scan(&id); err != nil {
		t.Fatalf("select id: %v", err)
	}

	// wp.org closes the plugin; check-status deactivates it.
	if err := DeactivatePackage(ctx, database, id); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	// A release is tagged in SVN while the package is inactive. The changelog
	// scan sees the slug but MarkPackagesChanged filters on is_active = 1, so
	// the commit is silently dropped and last_committed does not advance.
	affected, err := MarkPackagesChanged(ctx, database, "plugin", map[string]int64{"closed-then-reopened": 3613892})
	if err != nil {
		t.Fatalf("mark changed: %v", err)
	}
	if affected != 0 {
		t.Fatalf("MarkPackagesChanged affected %d rows, want 0 (package is inactive)", affected)
	}

	// wp.org reopens the plugin; check-status reactivates it.
	if err := ReactivatePackage(ctx, database, id); err != nil {
		t.Fatalf("reactivate: %v", err)
	}

	var lastSyncedAt *string
	if err := database.QueryRow("SELECT last_synced_at FROM packages WHERE id=?", id).Scan(&lastSyncedAt); err != nil {
		t.Fatalf("select last_synced_at: %v", err)
	}
	if lastSyncedAt != nil {
		t.Errorf("last_synced_at = %q after reactivation, want NULL", *lastSyncedAt)
	}

	pkgs, err := GetPackagesNeedingUpdate(ctx, database, UpdateQueryOpts{})
	if err != nil {
		t.Fatalf("querying packages needing update: %v", err)
	}
	var found bool
	for _, p := range pkgs {
		if p.Name == "closed-then-reopened" {
			found = true
		}
	}
	if !found {
		t.Error("reactivated package should be queued for update")
	}
}

func TestBatchUpsertShellPackages(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	lc1 := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	lc2 := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)

	entries := []ShellEntry{
		{Type: "plugin", Name: "akismet", LastCommitted: &lc1},
		{Type: "theme", Name: "astra", LastCommitted: &lc2},
	}

	err := BatchUpsertShellPackages(ctx, database, entries)
	if err != nil {
		t.Fatalf("batch upsert: %v", err)
	}

	var count int
	_ = database.QueryRow("SELECT COUNT(*) FROM packages").Scan(&count)
	if count != 2 {
		t.Errorf("expected 2 packages, got %d", count)
	}

	// Verify individual values
	var name string
	var isActive int
	_ = database.QueryRow("SELECT name, is_active FROM packages WHERE type='plugin' AND name='akismet'").Scan(&name, &isActive)
	if name != "akismet" || isActive != 1 {
		t.Errorf("got name=%s active=%d", name, isActive)
	}

	// Batch upsert with older dates should not overwrite
	olderLC := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	entries2 := []ShellEntry{
		{Type: "plugin", Name: "akismet", LastCommitted: &olderLC},
	}
	err = BatchUpsertShellPackages(ctx, database, entries2)
	if err != nil {
		t.Fatalf("second batch upsert: %v", err)
	}

	var lastCommitted string
	_ = database.QueryRow("SELECT last_committed FROM packages WHERE name='akismet'").Scan(&lastCommitted)
	if lastCommitted != "2026-01-15T00:00:00Z" {
		t.Errorf("last_committed should not have been overwritten, got %s", lastCommitted)
	}
}

func TestBatchUpsertShellPackages_OnlyWritesRealChanges(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	lc := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	if err := BatchUpsertShellPackages(ctx, database, []ShellEntry{
		{Type: "plugin", Name: "same", LastCommitted: &lc},
		{Type: "plugin", Name: "older", LastCommitted: &lc},
		{Type: "plugin", Name: "newer", LastCommitted: &lc},
		{Type: "plugin", Name: "no-date", LastCommitted: &lc},
		{Type: "plugin", Name: "closed", LastCommitted: &lc},
		{Type: "plugin", Name: "never-dated"},
	}); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	const old = "2020-01-01T00:00:00Z"
	if _, err := database.Exec(`UPDATE packages SET updated_at = ?`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE packages SET permanently_closed = 1, is_active = 0 WHERE name = 'closed'`); err != nil {
		t.Fatal(err)
	}

	older := lc.AddDate(0, -1, 0)
	newer := lc.AddDate(0, 1, 0)
	if err := BatchUpsertShellPackages(ctx, database, []ShellEntry{
		{Type: "plugin", Name: "same", LastCommitted: &lc},
		{Type: "plugin", Name: "older", LastCommitted: &older},
		{Type: "plugin", Name: "newer", LastCommitted: &newer},
		{Type: "plugin", Name: "no-date"},
		{Type: "plugin", Name: "closed", LastCommitted: &newer},
		{Type: "plugin", Name: "never-dated", LastCommitted: &lc},
		{Type: "plugin", Name: "brand-new"},
		{Type: "theme", Name: "same"}, // same slug, other type: new
	}); err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	want := map[string]struct{ lastCommitted, updated string }{
		"plugin/same":        {"2026-01-15T00:00:00Z", old},
		"plugin/older":       {"2026-01-15T00:00:00Z", old},
		"plugin/newer":       {"2026-02-15T00:00:00Z", "changed"},
		"plugin/no-date":     {"2026-01-15T00:00:00Z", old},
		"plugin/closed":      {"2026-01-15T00:00:00Z", old},
		"plugin/never-dated": {"2026-01-15T00:00:00Z", "changed"},
		"plugin/brand-new":   {"", "changed"},
		"theme/same":         {"", "changed"},
	}
	rows, err := database.Query(`SELECT type || '/' || name, COALESCE(last_committed, ''), updated_at FROM packages`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	seen := 0
	for rows.Next() {
		var key, lastCommitted, updated string
		if err := rows.Scan(&key, &lastCommitted, &updated); err != nil {
			t.Fatal(err)
		}
		w, ok := want[key]
		if !ok {
			t.Errorf("unexpected package %s", key)
			continue
		}
		seen++
		if lastCommitted != w.lastCommitted {
			t.Errorf("%s: last_committed = %q, want %q", key, lastCommitted, w.lastCommitted)
		}
		if w.updated == old && updated != old {
			t.Errorf("%s: updated_at bumped to %s with nothing changed", key, updated)
		}
		if w.updated == "changed" && updated == old {
			t.Errorf("%s: updated_at not bumped on a real change", key)
		}
	}
	if seen != len(want) {
		t.Errorf("found %d of %d packages", seen, len(want))
	}
}

// A batch of already-known packages must not wait for the write lock: SVN
// discovery runs one per 500 packages, and taking the lock for each starves
// other writers (install telemetry ingestion) for the whole run.
func TestBatchUpsertShellPackages_UnchangedBatchSkipsWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	database := setupTestDBAt(t, path)
	ctx := context.Background()

	lc := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	var entries []ShellEntry
	for i := range 1200 {
		entries = append(entries, ShellEntry{Type: "plugin", Name: fmt.Sprintf("p%d", i), LastCommitted: &lc})
	}
	if err := BatchUpsertShellPackages(ctx, database, entries); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	for i := range entries {
		if i%2 == 0 {
			entries[i].LastCommitted = nil // the SVN listing has no dates
		}
	}

	other, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	tx, err := other.BeginTx(ctx, nil) // BEGIN IMMEDIATE: holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := BatchUpsertShellPackages(ctx, database, entries); err != nil {
		t.Fatalf("unchanged batch waited for the write lock: %v", err)
	}
}

func TestUpsertShellPackage_UnchangedKeepsUpdatedAt(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	lc := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	if err := UpsertShellPackage(ctx, database, "plugin", "akismet", &lc); err != nil {
		t.Fatal(err)
	}
	const old = "2020-01-01T00:00:00Z"
	if _, err := database.Exec(`UPDATE packages SET updated_at = ?`, old); err != nil {
		t.Fatal(err)
	}
	if err := UpsertShellPackage(ctx, database, "plugin", "akismet", &lc); err != nil {
		t.Fatal(err)
	}
	if err := UpsertShellPackage(ctx, database, "plugin", "akismet", nil); err != nil {
		t.Fatal(err)
	}
	older := lc.AddDate(0, -1, 0)
	if err := UpsertShellPackage(ctx, database, "plugin", "akismet", &older); err != nil {
		t.Fatal(err)
	}
	assertShellRow(t, database, "akismet", "2026-01-15T00:00:00Z", old)

	if _, err := database.Exec(`UPDATE packages SET permanently_closed = 1, is_active = 0`); err != nil {
		t.Fatal(err)
	}
	newer := lc.AddDate(0, 1, 0)
	if err := UpsertShellPackage(ctx, database, "plugin", "akismet", &newer); err != nil {
		t.Fatal(err)
	}
	assertShellRow(t, database, "akismet", "2026-01-15T00:00:00Z", old)
}

// The write step must not trust the prefilter: a row can change between the
// read and the write, so the SQL itself has to refuse no-op and backwards
// updates.
func TestWriteShellEntries_GuardsWithoutPrefilter(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	lc := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	if err := writeShellEntries(ctx, database, []ShellEntry{
		{Type: "plugin", Name: "a", LastCommitted: &lc},
		{Type: "plugin", Name: "b", LastCommitted: &lc},
	}); err != nil {
		t.Fatal(err)
	}
	const old = "2020-01-01T00:00:00Z"
	if _, err := database.Exec(`UPDATE packages SET updated_at = ?`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE packages SET permanently_closed = 1, is_active = 0 WHERE name = 'b'`); err != nil {
		t.Fatal(err)
	}

	older := lc.AddDate(0, -1, 0)
	newer := lc.AddDate(0, 1, 0)
	for _, e := range []ShellEntry{
		{Type: "plugin", Name: "a", LastCommitted: &older},
		{Type: "plugin", Name: "a"},
		{Type: "plugin", Name: "a", LastCommitted: &lc},
		{Type: "plugin", Name: "b", LastCommitted: &newer},
	} {
		if err := writeShellEntries(ctx, database, []ShellEntry{e}); err != nil {
			t.Fatal(err)
		}
	}
	assertShellRow(t, database, "a", "2026-01-15T00:00:00Z", old)
	assertShellRow(t, database, "b", "2026-01-15T00:00:00Z", old)
}

func assertShellRow(t *testing.T, database *sql.DB, name, wantLastCommitted, wantUpdated string) {
	t.Helper()
	var lastCommitted, updated string
	if err := database.QueryRow(`SELECT COALESCE(last_committed, ''), updated_at FROM packages WHERE type = 'plugin' AND name = ?`, name).
		Scan(&lastCommitted, &updated); err != nil {
		t.Fatal(err)
	}
	if lastCommitted != wantLastCommitted {
		t.Errorf("%s: last_committed = %q, want %q", name, lastCommitted, wantLastCommitted)
	}
	if updated != wantUpdated {
		t.Errorf("%s: updated_at = %q, want %q", name, updated, wantUpdated)
	}
}

func TestBatchUpsertShellPackagesEmpty(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	err := BatchUpsertShellPackages(ctx, database, nil)
	if err != nil {
		t.Fatalf("empty batch upsert should not fail: %v", err)
	}

	err = BatchUpsertShellPackages(ctx, database, []ShellEntry{})
	if err != nil {
		t.Fatalf("empty slice batch upsert should not fail: %v", err)
	}

	var count int
	_ = database.QueryRow("SELECT COUNT(*) FROM packages").Scan(&count)
	if count != 0 {
		t.Errorf("expected 0 packages, got %d", count)
	}
}

func TestBatchUpsertPackages(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	ver1 := "5.0"
	ver2 := "4.0"
	pkgs := []*Package{
		{
			Type:           "plugin",
			Name:           "akismet",
			VersionsJSON:   `{"5.0":"https://example.com/5.0.zip"}`,
			CurrentVersion: &ver1,
			IsActive:       true,
			Downloads:      1000,
		},
		{
			Type:           "theme",
			Name:           "astra",
			VersionsJSON:   `{"4.0":"https://example.com/4.0.zip"}`,
			CurrentVersion: &ver2,
			IsActive:       true,
			Downloads:      500,
		},
	}

	err := BatchUpsertPackages(ctx, database, pkgs)
	if err != nil {
		t.Fatalf("batch upsert: %v", err)
	}

	var count int
	_ = database.QueryRow("SELECT COUNT(*) FROM packages").Scan(&count)
	if count != 2 {
		t.Errorf("expected 2 packages, got %d", count)
	}

	// Update and re-upsert
	pkgs[0].Downloads = 2000
	err = BatchUpsertPackages(ctx, database, pkgs[:1])
	if err != nil {
		t.Fatalf("second batch upsert: %v", err)
	}

	var downloads int64
	_ = database.QueryRow("SELECT downloads FROM packages WHERE name='akismet'").Scan(&downloads)
	if downloads != 2000 {
		t.Errorf("downloads = %d, want 2000", downloads)
	}

	// Empty batch should be no-op
	err = BatchUpsertPackages(ctx, database, nil)
	if err != nil {
		t.Fatalf("empty batch should not fail: %v", err)
	}
}

func TestAllocateSyncRunID(t *testing.T) {
	database := setupTestDB(t)
	ctx := context.Background()

	run1, err := AllocateSyncRunID(ctx, database)
	if err != nil {
		t.Fatalf("first alloc: %v", err)
	}
	if run1.RunID != 1 {
		t.Errorf("first run ID = %d, want 1", run1.RunID)
	}

	// Simulate a package with sync_run_id=1
	_, _ = database.Exec("INSERT INTO packages (type, name, versions_json, last_sync_run_id, created_at, updated_at) VALUES ('plugin', 'test', '{}', 1, datetime('now'), datetime('now'))")

	run2, err := AllocateSyncRunID(ctx, database)
	if err != nil {
		t.Fatalf("second alloc: %v", err)
	}
	if run2.RunID != 2 {
		t.Errorf("second run ID = %d, want 2", run2.RunID)
	}

	// Verify sync_runs rows
	var count int
	_ = database.QueryRow("SELECT COUNT(*) FROM sync_runs").Scan(&count)
	if count != 2 {
		t.Errorf("expected 2 sync_runs rows, got %d", count)
	}

	// FinishSyncRun should work
	err = FinishSyncRun(ctx, database, run2.RowID, "completed", map[string]any{"updated": 5})
	if err != nil {
		t.Fatalf("finish: %v", err)
	}

	var status string
	_ = database.QueryRow("SELECT status FROM sync_runs WHERE id=?", run2.RowID).Scan(&status)
	if status != "completed" {
		t.Errorf("status = %q, want completed", status)
	}
}

func setupClosureEventsTable(t *testing.T, database *sql.DB) {
	t.Helper()
	_, err := database.Exec(`
		CREATE TABLE closure_events (
			id INTEGER PRIMARY KEY,
			vendor_name TEXT NOT NULL,
			vendor_slug TEXT NOT NULL,
			detected_at DATETIME NOT NULL,
			plugin_slugs TEXT NOT NULL,
			plugin_count INTEGER NOT NULL
		)`)
	if err != nil {
		t.Fatalf("creating closure_events table: %v", err)
	}
}

func TestGetClosureEventsSort(t *testing.T) {
	database := setupTestDB(t)
	setupClosureEventsTable(t, database)
	ctx := context.Background()

	rows := []struct {
		vendor   string
		detected string
		count    int
	}{
		{"Alpha", "2026-01-01T00:00:00Z", 5},
		{"Beta", "2026-02-01T00:00:00Z", 20},
		{"Gamma", "2026-03-01T00:00:00Z", 10},
	}
	for _, r := range rows {
		_, err := database.Exec(
			`INSERT INTO closure_events (vendor_name, vendor_slug, detected_at, plugin_slugs, plugin_count)
			 VALUES (?, ?, ?, '["a","b"]', ?)`,
			r.vendor, r.vendor, r.detected, r.count)
		if err != nil {
			t.Fatalf("inserting closure event: %v", err)
		}
	}

	assertOrder := func(sort string, want []string) {
		t.Helper()
		events, total, err := GetClosureEvents(ctx, database, sort, 1, 10)
		if err != nil {
			t.Fatalf("GetClosureEvents(%q): %v", sort, err)
		}
		if total != 3 {
			t.Errorf("total = %d, want 3", total)
		}
		var got []string
		for _, e := range events {
			got = append(got, e.VendorName)
		}
		if len(got) != len(want) {
			t.Fatalf("sort %q: got %v, want %v", sort, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("sort %q: got %v, want %v", sort, got, want)
			}
		}
	}

	assertOrder("recent", []string{"Gamma", "Beta", "Alpha"})
	assertOrder("", []string{"Gamma", "Beta", "Alpha"})
	assertOrder("closures", []string{"Beta", "Gamma", "Alpha"})
}

func TestGetClosureEventsSortTiesBreakByRecency(t *testing.T) {
	database := setupTestDB(t)
	setupClosureEventsTable(t, database)
	ctx := context.Background()

	for _, r := range []struct {
		vendor   string
		detected string
	}{
		{"Older", "2026-01-01T00:00:00Z"},
		{"Newer", "2026-02-01T00:00:00Z"},
	} {
		_, err := database.Exec(
			`INSERT INTO closure_events (vendor_name, vendor_slug, detected_at, plugin_slugs, plugin_count)
			 VALUES (?, ?, ?, '["a","b"]', 7)`,
			r.vendor, r.vendor, r.detected)
		if err != nil {
			t.Fatalf("inserting closure event: %v", err)
		}
	}

	events, _, err := GetClosureEvents(ctx, database, "closures", 1, 10)
	if err != nil {
		t.Fatalf("GetClosureEvents: %v", err)
	}
	if len(events) != 2 || events[0].VendorName != "Newer" {
		t.Errorf("expected Newer first on equal plugin_count, got %+v", events)
	}
}

// A re-sync that brings back the same data must leave updated_at alone (it
// feeds the sitemap, the feed and package page ETags), while still storing
// the sync bookkeeping and counters; any change the site shows must move it.
func TestUpsertPackage_UpdatedAtOnlyMovesOnRealChange(t *testing.T) {
	str := func(s string) *string { return &s }
	lc := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	base := func() *Package {
		rating := 90.0
		return &Package{
			Type: "plugin", Name: "foo",
			DisplayName: str("Foo"), Description: str("Does foo"), Author: str("Someone"),
			Homepage: str("https://example.com"), SlugURL: str("https://wordpress.org/plugins/foo/"),
			VersionsJSON: `{"1.0.0":"https://example.com/foo.1.0.0.zip"}`,
			Downloads:    100, ActiveInstalls: 1000,
			CurrentVersion: str("1.0.0"), WporgVersion: str("1.0.0"),
			Rating: &rating, NumRatings: 5, IsActive: true,
			LastCommitted: &lc, ContentHash: str("hash-1"),
		}
	}

	upserts := map[string]func(context.Context, *sql.DB, *Package) error{
		"UpsertPackage": UpsertPackage,
		"BatchUpsertPackages": func(ctx context.Context, db *sql.DB, p *Package) error {
			return BatchUpsertPackages(ctx, db, []*Package{p})
		},
	}
	same := func(p *Package) {
		now := time.Now().UTC()
		run := int64(99)
		p.LastSyncedAt, p.LastSyncRunID = &now, &run
		p.Downloads, p.NumRatings = 200, 6
		rating := 80.0
		p.Rating = &rating
	}
	// Re-syncs that change nothing shown: the update step's stale-retry path
	// re-sends the same hash and last_committed; other callers may send an
	// older last_committed or no hash at all.
	unchanged := map[string]func(*Package){
		"same hash and date": func(*Package) {},
		"older date, no hash": func(p *Package) {
			older := lc.AddDate(0, -1, 0)
			p.LastCommitted = &older
			p.ContentHash = nil
		},
	}
	changes := map[string]func(*Package){
		"display name":    func(p *Package) { p.DisplayName = str("Foo Pro") },
		"description":     func(p *Package) { p.Description = nil },
		"author":          func(p *Package) { p.Author = str("Someone Else") },
		"homepage":        func(p *Package) { p.Homepage = str("https://example.org") },
		"slug url":        func(p *Package) { p.SlugURL = str("https://wordpress.org/plugins/foo-2/") },
		"versions":        func(p *Package) { p.VersionsJSON = `{}` },
		"active installs": func(p *Package) { p.ActiveInstalls = 2000 },
		"current version": func(p *Package) { p.CurrentVersion = str("1.1.0") },
		"wporg version":   func(p *Package) { p.WporgVersion = str("1.1.0") },
		"is active":       func(p *Package) { p.IsActive = false },
		"last committed": func(p *Package) {
			newer := lc.AddDate(0, 1, 0)
			p.LastCommitted = &newer
		},
		"content hash": func(p *Package) { p.ContentHash = str("hash-2") },
	}

	const old = "2020-01-01T00:00:00Z"
	for upsertName, upsert := range upserts {
		run := func(t *testing.T, mutate func(*Package)) (updated string, downloads int64) {
			t.Helper()
			database := setupTestDB(t)
			ctx := context.Background()
			if err := upsert(ctx, database, base()); err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec(`UPDATE packages SET updated_at = ?`, old); err != nil {
				t.Fatal(err)
			}
			p := base()
			same(p)
			mutate(p)
			if err := upsert(ctx, database, p); err != nil {
				t.Fatal(err)
			}
			if err := database.QueryRow(`SELECT updated_at, downloads FROM packages WHERE name = 'foo'`).Scan(&updated, &downloads); err != nil {
				t.Fatal(err)
			}
			return updated, downloads
		}

		for name, change := range unchanged {
			t.Run(upsertName+"/unchanged/"+name, func(t *testing.T) {
				updated, downloads := run(t, change)
				if updated != old {
					t.Errorf("updated_at moved to %s on a re-sync with nothing shown changed", updated)
				}
				if downloads != 200 {
					t.Errorf("downloads = %d, want 200 (the row must still be written)", downloads)
				}
			})
		}
		for name, change := range changes {
			t.Run(upsertName+"/"+name, func(t *testing.T) {
				if updated, _ := run(t, change); updated == old {
					t.Errorf("updated_at didn't move when %s changed", name)
				}
			})
		}
	}
}
