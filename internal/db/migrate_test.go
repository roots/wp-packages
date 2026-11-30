package db

import (
	"database/sql"
	"testing"

	wppackagesgo "github.com/roots/wp-packages"
)

func TestMigrateCreatesPackageStatsAndFTS(t *testing.T) {
	dbPath := t.TempDir() + "/test.db"
	database, err := Open(dbPath)
	if err != nil {
		t.Fatalf("opening db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if err := Migrate(database, wppackagesgo.Migrations); err != nil {
		t.Fatalf("running migrations: %v", err)
	}

	assertObjectExists(t, database, "table", "package_stats")
	assertObjectExists(t, database, "table", "monthly_installs")
	assertObjectExists(t, database, "table", "packages_fts")
	assertObjectExists(t, database, "trigger", "packages_fts_insert")
	assertObjectExists(t, database, "trigger", "packages_fts_update")
	assertObjectExists(t, database, "trigger", "packages_fts_delete")
}

func assertObjectExists(t *testing.T, database *sql.DB, objType, name string) {
	t.Helper()
	var count int
	err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = ? AND name = ?`, objType, name).Scan(&count)
	if err != nil {
		t.Fatalf("querying sqlite_master for %s %s: %v", objType, name, err)
	}
	if count != 1 {
		t.Fatalf("expected %s %s to exist", objType, name)
	}
}

func TestPackagesFTSFollowsIndexedColumnsOnly(t *testing.T) {
	database, err := Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("opening db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := Migrate(database, wppackagesgo.Migrations); err != nil {
		t.Fatalf("running migrations: %v", err)
	}

	if _, err := database.Exec(`INSERT INTO packages (type, name, display_name, description, versions_json, is_active, created_at, updated_at)
		VALUES ('plugin', 'acme-widgets', 'Acme Widgets', 'original blurb', '{}', 1, datetime('now'), datetime('now'))`); err != nil {
		t.Fatalf("inserting package: %v", err)
	}

	matches := func(term string) int {
		t.Helper()
		var n int
		if err := database.QueryRow(`SELECT COUNT(*) FROM packages_fts WHERE packages_fts MATCH ?`, term).Scan(&n); err != nil {
			t.Fatalf("matching %q: %v", term, err)
		}
		return n
	}
	integrity := func() {
		t.Helper()
		if _, err := database.Exec(`INSERT INTO packages_fts(packages_fts) VALUES('integrity-check')`); err != nil {
			t.Fatalf("fts integrity check: %v", err)
		}
	}

	// Non-indexed columns don't touch the index, and leave it consistent.
	if _, err := database.Exec(`UPDATE packages SET wp_packages_installs_total = 5, wp_packages_installs_30d = 2, deployed_hash = 'x' WHERE name = 'acme-widgets'`); err != nil {
		t.Fatalf("updating counters: %v", err)
	}
	integrity()
	if matches("original") != 1 {
		t.Fatal("expected original description to still be indexed")
	}

	// Indexed columns resync the index.
	if _, err := database.Exec(`UPDATE packages SET description = 'replacement blurb', display_name = 'Zephyr Widgets' WHERE name = 'acme-widgets'`); err != nil {
		t.Fatalf("updating description: %v", err)
	}
	integrity()
	if matches("original") != 0 || matches("replacement") != 1 || matches("zephyr") != 1 {
		t.Fatal("expected FTS index to follow description and display_name changes")
	}
}
