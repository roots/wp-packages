package db

import (
	"database/sql"
	"strings"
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

	// The trigger must stay scoped: a plain AFTER UPDATE would still keep the
	// index correct (so the checks below pass) but brings back the FTS churn
	// on every counter update.
	var triggerSQL string
	if err := database.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = 'packages_fts_update'`).Scan(&triggerSQL); err != nil {
		t.Fatalf("reading trigger: %v", err)
	}
	for _, want := range []string{"UPDATE OF name, display_name, description", "WHEN"} {
		if !strings.Contains(triggerSQL, want) {
			t.Fatalf("packages_fts_update should contain %q, got:\n%s", want, triggerSQL)
		}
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
	// For an external-content table, only integrity-check with rank = 1
	// compares the index against the packages table.
	consistent := func(step string) {
		t.Helper()
		if _, err := database.Exec(`INSERT INTO packages_fts(packages_fts, rank) VALUES('integrity-check', 1)`); err != nil {
			t.Fatalf("after %s: FTS index out of sync with packages: %v", step, err)
		}
	}
	exec := func(step, query string) {
		t.Helper()
		if _, err := database.Exec(query); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		consistent(step)
	}

	exec("counter update", `UPDATE packages SET wp_packages_installs_total = 5, wp_packages_installs_30d = 2, deployed_hash = 'x' WHERE id = 1`)
	exec("unchanged description rewrite", `UPDATE packages SET description = description, display_name = display_name WHERE id = 1`)

	// Each indexed column on its own, so a column missing from the trigger
	// can't be masked by another column firing it in the same statement.
	exec("description update", `UPDATE packages SET description = 'replacement blurb' WHERE id = 1`)
	if matches("original") != 0 || matches("replacement") != 1 {
		t.Fatal("expected FTS index to follow description")
	}
	exec("display_name update", `UPDATE packages SET display_name = 'Zephyr Widgets' WHERE id = 1`)
	if matches("acme") != 1 || matches("zephyr") != 1 { // "acme" is still in name
		t.Fatal("expected FTS index to follow display_name")
	}
	exec("name update", `UPDATE packages SET name = 'quasar-widgets' WHERE id = 1`)
	if matches("acme") != 0 || matches("quasar") != 1 {
		t.Fatal("expected FTS index to follow name")
	}
	exec("display_name to NULL", `UPDATE packages SET display_name = NULL WHERE id = 1`)
	if matches("zephyr") != 0 {
		t.Fatal("expected FTS index to drop a cleared display_name")
	}
}
