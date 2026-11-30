package repository

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/roots/wp-packages/internal/composer"
	"github.com/roots/wp-packages/internal/db"
)

func setupTestDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("opening test db: %v", err)
	}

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
			rating REAL,
			num_ratings INTEGER NOT NULL DEFAULT 0,
			is_active INTEGER NOT NULL DEFAULT 1,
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
		)`)
	if err != nil {
		t.Fatalf("creating table: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestBuild(t *testing.T) {
	database := setupTestDB(t)

	// Insert test packages
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'akismet', 'Akismet',
			'{"5.0":"https://downloads.wordpress.org/plugin/akismet.5.0.zip","4.0":"https://downloads.wordpress.org/plugin/akismet.4.0.zip"}',
			1, 1, datetime('now'), datetime('now'))`)
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('theme', 'astra', 'Astra',
			'{"4.0":"https://downloads.wordpress.org/theme/astra.4.0.zip"}',
			1, 1, datetime('now'), datetime('now'))`)

	tmpDir := t.TempDir()

	result, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		AppURL:    "https://app.example.com",
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	if result.PackagesTotal != 2 {
		t.Errorf("packages_total = %d, want 2", result.PackagesTotal)
	}

	// Verify packages.json exists and is valid
	packagesPath := filepath.Join(result.BuildDir, "packages.json")
	data, err := os.ReadFile(packagesPath)
	if err != nil {
		t.Fatalf("packages.json missing: %v", err)
	}

	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("packages.json invalid: %v", err)
	}

	// Check notify-batch is absolute
	notifyBatch, ok := root["notify-batch"].(string)
	if !ok || notifyBatch != "https://app.example.com/downloads" {
		t.Errorf("notify-batch = %q, want https://app.example.com/downloads", notifyBatch)
	}

	// packages.json should NOT contain provider-includes or providers-url
	if _, ok := root["provider-includes"]; ok {
		t.Error("packages.json should not contain provider-includes")
	}
	if _, ok := root["providers-url"]; ok {
		t.Error("packages.json should not contain providers-url")
	}

	// Check metadata-url
	if root["metadata-url"] != "/p2/%package%.json" {
		t.Errorf("metadata-url = %q, want /p2/%%package%%.json", root["metadata-url"])
	}

	// Check p2 files exist
	for _, path := range []string{"p2/wp-plugin/akismet.json", "p2/wp-theme/astra.json"} {
		if _, err := os.Stat(filepath.Join(result.BuildDir, path)); err != nil {
			t.Errorf("p2 file missing: %s", path)
		}
	}

	// p/ directory should NOT exist
	if _, err := os.Stat(filepath.Join(result.BuildDir, "p")); !os.IsNotExist(err) {
		t.Error("p/ directory should not exist")
	}

	// Check manifest.json
	manifestData, err := os.ReadFile(filepath.Join(result.BuildDir, "manifest.json"))
	if err != nil {
		t.Fatal("manifest.json missing")
	}
	var manifest map[string]any
	_ = json.Unmarshal(manifestData, &manifest)
	if manifest["packages_total"].(float64) != 2 {
		t.Errorf("manifest packages_total = %v", manifest["packages_total"])
	}

	// Integrity validation should pass
	errors := ValidateIntegrity(result.BuildDir)
	if len(errors) > 0 {
		t.Errorf("integrity validation failed: %v", errors)
	}
}

func TestBuildParallelWrites(t *testing.T) {
	database := setupTestDB(t)

	// Insert many packages to exercise parallel writes
	for i := range 20 {
		slug := fmt.Sprintf("plugin-%d", i)
		_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
			VALUES ('plugin', ?, ?,
				'{"1.0":"https://downloads.wordpress.org/plugin/test.1.0.zip"}',
				1, 1, datetime('now'), datetime('now'))`, slug, slug)
	}

	tmpDir := t.TempDir()
	result, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	if result.PackagesTotal != 20 {
		t.Errorf("packages_total = %d, want 20", result.PackagesTotal)
	}

	// Verify p2 files exist on disk
	for i := range 20 {
		slug := fmt.Sprintf("plugin-%d", i)
		p2Path := filepath.Join(result.BuildDir, "p2", "wp-plugin", slug+".json")
		if _, err := os.Stat(p2Path); err != nil {
			t.Errorf("p2 file missing: %s", p2Path)
		}
	}
}

func TestBuildDevTrunkSplit(t *testing.T) {
	database := setupTestDB(t)

	// Package with tagged versions
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'akismet', 'Akismet',
			'{"5.0":"https://downloads.wordpress.org/plugin/akismet.5.0.zip"}',
			1, 1, datetime('now'), datetime('now'))`)

	// Package with no tagged versions (trunk-only in SVN)
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'trunk-only', 'Trunk Only',
			'{}',
			1, 1, datetime('now'), datetime('now'))`)

	tmpDir := t.TempDir()
	result, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	if result.PackagesTotal != 2 {
		t.Errorf("packages_total = %d, want 2", result.PackagesTotal)
	}

	// akismet should have both .json and ~dev.json
	for _, path := range []string{"p2/wp-plugin/akismet.json", "p2/wp-plugin/akismet~dev.json"} {
		if _, err := os.Stat(filepath.Join(result.BuildDir, path)); err != nil {
			t.Errorf("file missing: %s", path)
		}
	}

	// akismet.json should NOT contain dev-trunk
	versions := readP2Versions(t, result.BuildDir, "wp-plugin/akismet", "")
	if _, ok := versions["dev-trunk"]; ok {
		t.Error("akismet.json should not contain dev-trunk")
	}
	if _, ok := versions["5.0"]; !ok {
		t.Error("akismet.json should contain version 5.0")
	}

	// akismet~dev.json should contain dev-trunk with source but no dist
	devTrunk := readP2Versions(t, result.BuildDir, "wp-plugin/akismet", "~dev")["dev-trunk"]
	if _, ok := devTrunk["source"]; !ok {
		t.Error("dev-trunk should have source")
	}
	if _, ok := devTrunk["dist"]; ok {
		t.Error("dev-trunk should not have dist (unversioned zip is not reproducible)")
	}
	source := devTrunk["source"].(map[string]any)
	if source["reference"] != "trunk" {
		t.Errorf("dev-trunk reference = %q, want trunk (no revision set)", source["reference"])
	}

	// trunk-only should have both .json (with dev-trunk) and ~dev.json
	for _, path := range []string{"p2/wp-plugin/trunk-only.json", "p2/wp-plugin/trunk-only~dev.json"} {
		if _, err := os.Stat(filepath.Join(result.BuildDir, path)); err != nil {
			t.Errorf("file missing: %s", path)
		}
	}

	// Integrity validation should pass
	errors := ValidateIntegrity(result.BuildDir)
	if len(errors) > 0 {
		t.Errorf("integrity validation failed: %v", errors)
	}
}

func TestBuildDevTrunkRevision(t *testing.T) {
	database := setupTestDB(t)

	// Plugin with trunk_revision set
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, trunk_revision, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'akismet', 'Akismet',
			'{"5.0":"https://downloads.wordpress.org/plugin/akismet.5.0.zip"}',
			1, 3470087, 1, datetime('now'), datetime('now'))`)

	// Plugin without trunk_revision (cold start)
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'no-rev', 'No Rev',
			'{"1.0":"https://downloads.wordpress.org/plugin/no-rev.1.0.zip"}',
			1, 1, datetime('now'), datetime('now'))`)

	tmpDir := t.TempDir()
	result, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	if result.PackagesTotal != 2 {
		t.Errorf("packages_total = %d, want 2", result.PackagesTotal)
	}

	// akismet~dev.json should have trunk@3470087 reference
	devTrunk := readP2Versions(t, result.BuildDir, "wp-plugin/akismet", "~dev")["dev-trunk"]
	source := devTrunk["source"].(map[string]any)
	if source["reference"] != "trunk@3470087" {
		t.Errorf("reference = %q, want trunk@3470087", source["reference"])
	}
	if _, ok := devTrunk["dist"]; ok {
		t.Error("dev-trunk should not have dist")
	}

	// no-rev~dev.json should have plain "trunk" reference (cold start)
	noRevTrunk := readP2Versions(t, result.BuildDir, "wp-plugin/no-rev", "~dev")["dev-trunk"]
	noRevSource := noRevTrunk["source"].(map[string]any)
	if noRevSource["reference"] != "trunk" {
		t.Errorf("reference = %q, want trunk (no revision)", noRevSource["reference"])
	}
}

func TestBuildDeleteDetectionWithDevFiles(t *testing.T) {
	database := setupTestDB(t)
	tmpDir := t.TempDir()

	// First build: one package with tagged + dev, one trunk-only
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'akismet', 'Akismet',
			'{"5.0":"https://downloads.wordpress.org/plugin/akismet.5.0.zip","dev-trunk":"https://downloads.wordpress.org/plugin/akismet.zip"}',
			1, 1, datetime('now'), datetime('now'))`)
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'removed-plugin', 'Removed',
			'{"1.0":"https://downloads.wordpress.org/plugin/removed-plugin.1.0.zip","dev-trunk":"https://downloads.wordpress.org/plugin/removed-plugin.zip"}',
			1, 1, datetime('now'), datetime('now'))`)

	first, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		BuildID:   "build-1",
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("first build failed: %v", err)
	}

	// Deactivate removed-plugin before second build
	_, _ = database.Exec(`UPDATE packages SET is_active = 0 WHERE name = 'removed-plugin'`)

	second, err := Build(context.Background(), database, BuildOpts{
		OutputDir:        tmpDir,
		BuildID:          "build-2",
		Logger:           slog.Default(),
		PreviousBuildDir: first.BuildDir,
	})
	if err != nil {
		t.Fatalf("second build failed: %v", err)
	}

	// Should have exactly one delete for wp-plugin/removed-plugin (not a duplicate, not ~dev suffix)
	var deletes []PackageChange
	for _, c := range second.ChangedPackages {
		if c.Action == "delete" {
			deletes = append(deletes, c)
		}
	}
	if len(deletes) != 1 {
		t.Errorf("expected 1 delete, got %d: %v", len(deletes), deletes)
	}
	if len(deletes) == 1 && deletes[0].Name != "wp-plugin/removed-plugin" {
		t.Errorf("delete name = %q, want wp-plugin/removed-plugin", deletes[0].Name)
	}
}

func TestBuildDeleteTrunkOnlyPackage(t *testing.T) {
	database := setupTestDB(t)
	tmpDir := t.TempDir()

	// Trunk-only package (only ~dev.json, no .json)
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'trunk-pkg', 'Trunk',
			'{"dev-trunk":"https://downloads.wordpress.org/plugin/trunk-pkg.zip"}',
			1, 1, datetime('now'), datetime('now'))`)

	first, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		BuildID:   "build-1",
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("first build failed: %v", err)
	}

	// Remove trunk-only package
	_, _ = database.Exec(`UPDATE packages SET is_active = 0 WHERE name = 'trunk-pkg'`)

	second, err := Build(context.Background(), database, BuildOpts{
		OutputDir:        tmpDir,
		BuildID:          "build-2",
		Logger:           slog.Default(),
		PreviousBuildDir: first.BuildDir,
	})
	if err != nil {
		t.Fatalf("second build failed: %v", err)
	}

	var deletes []PackageChange
	for _, c := range second.ChangedPackages {
		if c.Action == "delete" {
			deletes = append(deletes, c)
		}
	}
	if len(deletes) != 1 {
		t.Fatalf("expected 1 delete, got %d: %v", len(deletes), deletes)
	}
	if deletes[0].Name != "wp-plugin/trunk-pkg" {
		t.Errorf("delete name = %q, want wp-plugin/trunk-pkg", deletes[0].Name)
	}
}

func TestBuildTaggedToDevOnlyNoFalseDelete(t *testing.T) {
	database := setupTestDB(t)
	tmpDir := t.TempDir()

	// Package starts with tagged + dev versions
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'migrating', 'Migrating',
			'{"1.0":"https://downloads.wordpress.org/plugin/migrating.1.0.zip","dev-trunk":"https://downloads.wordpress.org/plugin/migrating.zip"}',
			1, 1, datetime('now'), datetime('now'))`)

	first, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		BuildID:   "build-1",
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("first build failed: %v", err)
	}

	// Transition to dev-only (tagged versions removed, e.g. author untagged)
	_, _ = database.Exec(`UPDATE packages SET versions_json = '{"dev-trunk":"https://downloads.wordpress.org/plugin/migrating.zip"}' WHERE name = 'migrating'`)

	second, err := Build(context.Background(), database, BuildOpts{
		OutputDir:        tmpDir,
		BuildID:          "build-2",
		Logger:           slog.Default(),
		PreviousBuildDir: first.BuildDir,
	})
	if err != nil {
		t.Fatalf("second build failed: %v", err)
	}

	// Should NOT emit a delete — the package still exists via ~dev.json
	for _, c := range second.ChangedPackages {
		if c.Action == "delete" {
			t.Errorf("unexpected delete for %s — package still exists as dev-only", c.Name)
		}
	}
}

func TestBuildDevOnlyChangeDetection(t *testing.T) {
	database := setupTestDB(t)
	tmpDir := t.TempDir()

	// First build
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'mixed', 'Mixed',
			'{"1.0":"https://downloads.wordpress.org/plugin/mixed.1.0.zip","dev-trunk":"https://downloads.wordpress.org/plugin/mixed.zip"}',
			1, 1, datetime('now'), datetime('now'))`)

	first, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		BuildID:   "build-1",
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("first build failed: %v", err)
	}

	// Second build with same data — nothing changed
	second, err := Build(context.Background(), database, BuildOpts{
		OutputDir:        tmpDir,
		BuildID:          "build-2",
		Logger:           slog.Default(),
		PreviousBuildDir: first.BuildDir,
	})
	if err != nil {
		t.Fatalf("second build failed: %v", err)
	}
	if second.PackagesChanged != 0 {
		t.Errorf("expected 0 changes, got %d", second.PackagesChanged)
	}

	// Third build: change only the dev version (simulate trunk update via last_committed)
	_, _ = database.Exec(`UPDATE packages SET last_committed = '2099-01-01T00:00:00Z' WHERE name = 'mixed'`)

	third, err := Build(context.Background(), database, BuildOpts{
		OutputDir:        tmpDir,
		BuildID:          "build-3",
		Logger:           slog.Default(),
		PreviousBuildDir: second.BuildDir,
	})
	if err != nil {
		t.Fatalf("third build failed: %v", err)
	}

	// The dev file changed (different "time" field), so package should be marked changed
	if third.PackagesChanged != 1 {
		t.Errorf("expected 1 change, got %d", third.PackagesChanged)
	}

	// Should not be duplicated
	updateCount := 0
	for _, c := range third.ChangedPackages {
		if c.Name == "wp-plugin/mixed" && c.Action == "update" {
			updateCount++
		}
	}
	if updateCount != 1 {
		t.Errorf("expected 1 update entry for wp-plugin/mixed, got %d", updateCount)
	}
}

func TestBuildThemeNoTaggedVersions(t *testing.T) {
	database := setupTestDB(t)

	// Theme with no tagged versions — should be skipped entirely
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('theme', 'empty-theme', 'Empty Theme',
			'{}',
			1, 1, datetime('now'), datetime('now'))`)

	// Plugin with no tagged versions — should still get .json and ~dev.json
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'empty-plugin', 'Empty Plugin',
			'{}',
			1, 1, datetime('now'), datetime('now'))`)

	// Theme with tagged versions — should work normally (no ~dev.json)
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('theme', 'astra', 'Astra',
			'{"4.0":"https://downloads.wordpress.org/theme/astra.4.0.zip"}',
			1, 1, datetime('now'), datetime('now'))`)

	tmpDir := t.TempDir()
	result, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	// Only plugin and astra should be counted (empty theme skipped)
	if result.PackagesTotal != 2 {
		t.Errorf("packages_total = %d, want 2", result.PackagesTotal)
	}

	// Empty theme should have no files
	if _, err := os.Stat(filepath.Join(result.BuildDir, "p2/wp-theme/empty-theme.json")); !os.IsNotExist(err) {
		t.Error("empty-theme.json should not exist")
	}
	if _, err := os.Stat(filepath.Join(result.BuildDir, "p2/wp-theme/empty-theme~dev.json")); !os.IsNotExist(err) {
		t.Error("empty-theme~dev.json should not exist")
	}

	// Astra should have .json but no ~dev.json
	if _, err := os.Stat(filepath.Join(result.BuildDir, "p2/wp-theme/astra.json")); err != nil {
		t.Errorf("astra.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(result.BuildDir, "p2/wp-theme/astra~dev.json")); !os.IsNotExist(err) {
		t.Error("astra~dev.json should not exist")
	}

	// Empty plugin should have both .json (with dev-trunk) and ~dev.json
	if _, err := os.Stat(filepath.Join(result.BuildDir, "p2/wp-plugin/empty-plugin.json")); err != nil {
		t.Errorf("empty-plugin.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(result.BuildDir, "p2/wp-plugin/empty-plugin~dev.json")); err != nil {
		t.Errorf("empty-plugin~dev.json missing: %v", err)
	}

	// Integrity should pass
	errors := ValidateIntegrity(result.BuildDir)
	if len(errors) > 0 {
		t.Errorf("integrity validation failed: %v", errors)
	}
}

func TestBuildEmpty(t *testing.T) {
	database := setupTestDB(t)
	tmpDir := t.TempDir()

	result, err := Build(context.Background(), database, BuildOpts{
		OutputDir: tmpDir,
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}
	if result.PackagesTotal != 0 {
		t.Errorf("expected 0 packages, got %d", result.PackagesTotal)
	}
}

// readP2Versions decodes a built p2 file, asserting packages[name] is the list
// form Composer documents for metadata-url, and returns the entries keyed by
// version for convenient lookups.
func readP2Versions(t *testing.T, buildDir, composerName, suffix string) map[string]map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(buildDir, "p2", composerName+suffix+".json"))
	if err != nil {
		t.Fatalf("reading p2 file: %v", err)
	}
	var payload struct {
		Packages map[string][]map[string]any `json:"packages"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("decoding p2 file: %v", err)
	}
	byVersion := make(map[string]map[string]any)
	for _, e := range payload.Packages[composerName] {
		byVersion[e["version"].(string)] = e
	}
	return byVersion
}

// TestBuildMatchesSerializePackage guards against the two p2 writers drifting
// apart: the local build (deploy/rollback) and SerializePackage (HTTP handler,
// DB-driven sync) must emit identical bytes for the same package row.
func TestBuildMatchesSerializePackage(t *testing.T) {
	database := setupTestDB(t)

	const pluginVersions = `{"1.0":"https://downloads.wordpress.org/plugin/akismet.1.0.zip","1.0.0":"https://downloads.wordpress.org/plugin/akismet.1.0.0.zip","10.0":"https://downloads.wordpress.org/plugin/akismet.10.0.zip","2.0-beta1":"https://downloads.wordpress.org/plugin/akismet.2.0-beta1.zip","2.0":"https://downloads.wordpress.org/plugin/akismet.2.0.zip"}`
	const pluginTimes = `{"1.0":"2024-01-01T00:00:00Z","10.0":"2026-01-01T00:00:00Z","2.0":"2025-01-01T00:00:00Z"}`
	const themeVersions = `{"1.2":"https://downloads.wordpress.org/theme/astra.1.2.zip","1.10":"https://downloads.wordpress.org/theme/astra.1.10.zip"}`
	const lastCommitted = "2026-10-12T00:00:00Z"

	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, description, author, homepage, versions_json, is_active, last_committed, trunk_revision, published_times_json, last_sync_run_id, created_at, updated_at)
		VALUES ('plugin', 'akismet', 'Akismet', 'Spam protection', 'Automattic', 'https://akismet.com', ?, 1, ?, 3470087, ?, 1, datetime('now'), datetime('now'))`,
		pluginVersions, lastCommitted, pluginTimes)
	_, _ = database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
		VALUES ('theme', 'astra', 'Astra', ?, 1, 1, datetime('now'), datetime('now'))`, themeVersions)

	result, err := Build(context.Background(), database, BuildOpts{
		OutputDir: t.TempDir(),
		Logger:    slog.Default(),
	})
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}

	pluginMeta := PackageMeta{
		Description:    "Spam protection",
		Homepage:       "https://akismet.com",
		Author:         "Automattic",
		LastUpdated:    lastCommitted,
		TrunkRevision:  new(int64(3470087)),
		PublishedTimes: composer.ParsePublishedTimes(new(pluginTimes)),
	}

	cases := []struct {
		file, pkgType, name, versions string
		meta                          PackageMeta
	}{
		{"p2/wp-plugin/akismet.json", "plugin", "akismet", pluginVersions, pluginMeta},
		{"p2/wp-plugin/akismet~dev.json", "plugin", "akismet~dev", pluginVersions, pluginMeta},
		{"p2/wp-theme/astra.json", "theme", "astra", themeVersions, PackageMeta{}},
	}
	for _, c := range cases {
		built, err := os.ReadFile(filepath.Join(result.BuildDir, c.file))
		if err != nil {
			t.Fatalf("reading %s: %v", c.file, err)
		}
		serialized, err := composer.SerializePackage(c.pkgType, c.name, c.versions, c.meta)
		if err != nil {
			t.Fatalf("serializing %s: %v", c.name, err)
		}
		if !bytes.Equal(built, serialized) {
			t.Errorf("%s: build output differs from SerializePackage\nbuild:     %s\nserialize: %s", c.file, built, serialized)
		}
	}
}

func TestBuildBatchesAcrossPages(t *testing.T) {
	// Exercise batch boundaries that land mid-type, on the plugin→theme
	// boundary, on a skipped row, and on an exact multiple of the row count.
	for _, size := range []int{1, 2, 3, 7, 9, 1000} {
		t.Run(fmt.Sprintf("batch=%d", size), func(t *testing.T) {
			orig := buildBatchSize
			buildBatchSize = size
			t.Cleanup(func() { buildBatchSize = orig })

			database := setupTestDB(t)
			insert := func(pkgType, name, versions string, active int) {
				t.Helper()
				if _, err := database.Exec(`INSERT INTO packages (type, name, display_name, versions_json, is_active, last_sync_run_id, created_at, updated_at)
					VALUES (?, ?, ?, ?, ?, 1, datetime('now'), datetime('now'))`,
					pkgType, name, name, versions, active); err != nil {
					t.Fatalf("inserting %s/%s: %v", pkgType, name, err)
				}
			}
			// Inserted out of (type, name) order, with names that interleave
			// across types, so a cursor on name or id alone would skip or
			// repeat rows.
			insert("plugin", "zzz-plugin", `{"1.0":"https://downloads.wordpress.org/plugin/test.1.0.zip"}`, 1)
			insert("theme", "aaa-theme", `{"1.0":"https://downloads.wordpress.org/theme/aaa-theme.1.0.zip"}`, 1)
			// Same slug as a plugin: plugins and themes can share names.
			insert("theme", "zzz-plugin", `{"1.0":"https://downloads.wordpress.org/theme/zzz-plugin.1.0.zip"}`, 1)
			for i := range 4 {
				insert("plugin", fmt.Sprintf("plugin-%d", i), `{"1.0":"https://downloads.wordpress.org/plugin/test.1.0.zip"}`, 1)
			}
			insert("plugin", "inactive-plugin", `{"1.0":"https://downloads.wordpress.org/plugin/test.1.0.zip"}`, 0)
			insert("theme", "theme-a", `{"1.0":"https://downloads.wordpress.org/theme/theme-a.1.0.zip"}`, 1)
			insert("theme", "theme-b-empty", `{}`, 1) // skipped: theme with no tagged versions
			insert("theme", "theme-c", `{"1.0":"https://downloads.wordpress.org/theme/theme-c.1.0.zip"}`, 1)

			result, err := Build(context.Background(), database, BuildOpts{
				OutputDir: t.TempDir(),
				Logger:    slog.Default(),
			})
			if err != nil {
				t.Fatalf("build failed: %v", err)
			}

			if result.PackagesTotal != 9 {
				t.Errorf("packages_total = %d, want 9", result.PackagesTotal)
			}
			for _, rel := range []string{
				"wp-plugin/zzz-plugin.json", "wp-theme/zzz-plugin.json", "wp-theme/aaa-theme.json",
				"wp-plugin/plugin-0.json", "wp-plugin/plugin-1.json", "wp-plugin/plugin-2.json", "wp-plugin/plugin-3.json",
				"wp-theme/theme-a.json", "wp-theme/theme-c.json",
			} {
				if _, err := os.Stat(filepath.Join(result.BuildDir, "p2", rel)); err != nil {
					t.Errorf("missing %s", rel)
				}
			}
			for _, rel := range []string{"wp-plugin/inactive-plugin.json", "wp-theme/theme-b-empty.json"} {
				if _, err := os.Stat(filepath.Join(result.BuildDir, "p2", rel)); !os.IsNotExist(err) {
					t.Errorf("%s should not be built", rel)
				}
			}
		})
	}
}
