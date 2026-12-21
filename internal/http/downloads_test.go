package http

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roots/wp-packages/internal/app"
	"github.com/roots/wp-packages/internal/config"
	"github.com/roots/wp-packages/internal/db"
	"github.com/roots/wp-packages/internal/telemetry"
)

func setupTestApp(t *testing.T) *app.App {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}

	_, _ = database.Exec(`
		CREATE TABLE packages (
			id INTEGER PRIMARY KEY,
			type TEXT NOT NULL CHECK(type IN ('plugin','theme')),
			name TEXT NOT NULL, display_name TEXT, description TEXT, author TEXT,
			homepage TEXT, slug_url TEXT,
			versions_json TEXT NOT NULL DEFAULT '{}',
			downloads INTEGER NOT NULL DEFAULT 0, active_installs INTEGER NOT NULL DEFAULT 0,
			current_version TEXT, rating REAL, num_ratings INTEGER NOT NULL DEFAULT 0,
			is_active INTEGER NOT NULL DEFAULT 1,
			last_committed TEXT, last_synced_at TEXT, last_sync_run_id INTEGER,
			wp_packages_installs_total INTEGER NOT NULL DEFAULT 0,
			wp_packages_installs_30d INTEGER NOT NULL DEFAULT 0,
			last_installed_at TEXT,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(type, name)
		);
		CREATE TABLE install_events (
			id INTEGER PRIMARY KEY,
			package_id INTEGER NOT NULL REFERENCES packages(id) ON DELETE CASCADE,
			version TEXT NOT NULL,
			ip_hash TEXT NOT NULL, user_agent_hash TEXT NOT NULL,
			dedupe_bucket INTEGER NOT NULL, dedupe_hash TEXT NOT NULL,
			created_at TEXT NOT NULL,
			UNIQUE(dedupe_hash, dedupe_bucket)
		);
	`)
	_, _ = database.Exec(`INSERT INTO packages (type, name, versions_json, is_active, created_at, updated_at)
		VALUES ('plugin', 'akismet', '{}', 1, datetime('now'), datetime('now'))`)

	t.Cleanup(func() { _ = database.Close() })

	spool, err := telemetry.OpenSpool(t.TempDir() + "/install_spool.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = spool.Close() })

	return &app.App{
		Config: &config.Config{
			Telemetry: config.TelemetryConfig{DedupeWindowSeconds: 3600},
		},
		DB:           database,
		Logger:       slog.Default(),
		InstallSpool: spool,
	}
}

// drainSpool runs the ingester until everything the handler spooled is in
// install_events.
func drainSpool(t *testing.T, a *app.App) {
	t.Helper()
	in := &telemetry.Ingester{Spool: a.InstallSpool, DB: a.DB, DedupeWindowSeconds: a.Config.Telemetry.DedupeWindowSeconds, Logger: a.Logger}
	if err := in.Drain(context.Background()); err != nil {
		t.Fatalf("draining install spool: %v", err)
	}
}

func TestDownloads_Always200(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	// Valid request
	body := `{"downloads":[{"name":"wp-plugin/akismet","version":"5.0"}]}`
	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("valid request: status = %d, want 200", w.Code)
	}
}

func TestDownloads_MalformedPayload(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	req := httptest.NewRequest("POST", "/downloads", strings.NewReader("not json"))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("malformed payload: status = %d, want 200", w.Code)
	}
}

func TestDownloads_EmptyBody(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(""))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("empty body: status = %d, want 200", w.Code)
	}
}

func TestDownloads_UnknownPackage(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	body := `{"downloads":[{"name":"wp-plugin/nonexistent","version":"1.0"}]}`
	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("unknown package: status = %d, want 200", w.Code)
	}

	// No events should be recorded
	drainSpool(t, a)
	var count int
	_ = a.DB.QueryRow("SELECT COUNT(*) FROM install_events").Scan(&count)
	if count != 0 {
		t.Errorf("expected 0 events for unknown package, got %d", count)
	}
}

func TestDownloads_BatchCap(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	// Build an oversized batch with distinct versions so each produces a unique event
	var items []string
	for i := range maxDownloadsPerRequest + 200 {
		items = append(items, fmt.Sprintf(`{"name":"wp-plugin/akismet","version":"%d.0"}`, i))
	}
	body := `{"downloads":[` + strings.Join(items, ",") + `]}`

	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "10.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("batch cap: status = %d, want 200", w.Code)
	}

	// With distinct versions, each item is a unique event.
	// Cap should limit processing to maxDownloadsPerRequest items.
	drainSpool(t, a)
	var count int
	_ = a.DB.QueryRow("SELECT COUNT(*) FROM install_events").Scan(&count)
	if count != maxDownloadsPerRequest {
		t.Errorf("expected exactly %d events (batch capped), got %d", maxDownloadsPerRequest, count)
	}
}

func TestDownloads_DeduplicatesWithinWindow(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	body := `{"downloads":[{"name":"wp-plugin/akismet","version":"5.0"}]}`

	// First request
	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.RemoteAddr = "10.0.0.1:12345"
	req.Header.Set("User-Agent", "Composer/2.0")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	// Second request from same IP (different port)
	req = httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.RemoteAddr = "10.0.0.1:54321"
	req.Header.Set("User-Agent", "Composer/2.0")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	drainSpool(t, a)
	var count int
	_ = a.DB.QueryRow("SELECT COUNT(*) FROM install_events").Scan(&count)
	if count != 1 {
		t.Errorf("expected 1 event (deduplicated across ports), got %d", count)
	}
}

func TestDownloads_RequestBodyTooLarge(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	largeVersion := strings.Repeat("1", maxDownloadsRequestBodyBytes+100)
	body := `{"downloads":[{"name":"wp-plugin/akismet","version":"` + largeVersion + `"}]}`

	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "10.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("oversized payload: status = %d, want 200", w.Code)
	}

	drainSpool(t, a)
	var count int
	_ = a.DB.QueryRow("SELECT COUNT(*) FROM install_events").Scan(&count)
	if count != 0 {
		t.Fatalf("expected 0 events for oversized payload, got %d", count)
	}
}

func TestClientIP(t *testing.T) {
	tests := []struct {
		remoteAddr string
		want       string
	}{
		{"192.168.1.1:12345", "192.168.1.1"},
		{"10.0.0.1:80", "10.0.0.1"},
		{"[::1]:8080", "::1"},
		{"192.168.1.1", "192.168.1.1"}, // no port
		{"2001:db8::1", "2001:db8::1"}, // no port, as RealIP sets it
	}
	for _, tt := range tests {
		t.Run(tt.remoteAddr, func(t *testing.T) {
			r := &http.Request{RemoteAddr: tt.remoteAddr}
			got := clientIP(r)
			if got != tt.want {
				t.Errorf("clientIP(%q) = %q, want %q", tt.remoteAddr, got, tt.want)
			}
		})
	}
}

func TestRateLimitKey(t *testing.T) {
	tests := []struct {
		remoteAddr string
		want       string
	}{
		{"192.168.1.1:12345", "192.168.1.1"},
		{"192.168.1.1", "192.168.1.1"},
		{"::ffff:192.168.1.1", "192.168.1.1"},
		{"2001:db8:1:2::1", "2001:db8:1:2::/64"},
		{"[2001:db8:1:2:ffff::9]:443", "2001:db8:1:2::/64"},
		{"2001:db8:1:3::1", "2001:db8:1:3::/64"},
		{"", ""},
		{"not-an-ip", "not-an-ip"},
	}
	for _, tt := range tests {
		t.Run(tt.remoteAddr, func(t *testing.T) {
			got := rateLimitKey(&http.Request{RemoteAddr: tt.remoteAddr})
			if got != tt.want {
				t.Errorf("rateLimitKey(%q) = %q, want %q", tt.remoteAddr, got, tt.want)
			}
		})
	}
}

// Caddy connects from one address for every client and passes the client's IP
// in X-Real-IP, so that header has to be what separates installs.
func TestDownloads_CountsClientsBehindProxySeparately(t *testing.T) {
	a := setupTestApp(t)
	handler := NewRouter(a)

	body := `{"downloads":[{"name":"wp-plugin/akismet","version":"5.0"}]}`
	for _, ip := range []string{"203.0.113.1", "203.0.113.2", "2001:db8::1", "203.0.113.1"} {
		req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Real-IP", ip)
		req.Header.Set("User-Agent", "Composer/2.0")
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}

	drainSpool(t, a)
	var count int
	_ = a.DB.QueryRow("SELECT COUNT(*) FROM install_events").Scan(&count)
	if count != 3 {
		t.Errorf("expected 3 events (one per client), got %d", count)
	}
}

func TestDownloads_SpoolsWithoutTouchingMainDB(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	// The main database is unusable (in production: write-locked by the
	// pipeline or an hourly job). Composer gives up after 3s and never
	// retries, so the request must still store the events.
	_ = a.DB.Close()

	body := `{"downloads":[{"name":"wp-plugin/akismet","version":"5.0"},{"name":"wp-plugin/akismet","version":"6.0"}]}`
	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.RemoteAddr = "10.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	n, err := a.InstallSpool.Len(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("spooled %d events, want 2", n)
	}
}

func TestDownloads_RecordsDirectlyWithoutSpool(t *testing.T) {
	a := setupTestApp(t)
	a.InstallSpool = nil // spool couldn't be opened
	handler := handleDownloads(a)

	body := `{"downloads":[{"name":"wp-plugin/akismet","version":"5.0"}]}`
	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.RemoteAddr = "10.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	var count int
	_ = a.DB.QueryRow("SELECT COUNT(*) FROM install_events").Scan(&count)
	if w.Code != 200 || count != 1 {
		t.Fatalf("status = %d, install_events = %d; want 200 and 1", w.Code, count)
	}
}

func TestDownloads_RecordsDirectlyWhenSpoolAppendFails(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	// The spool opened but can't take writes (in production: disk error,
	// file made unwritable). The events must not be dropped.
	_ = a.InstallSpool.Close()

	body := `{"downloads":[{"name":"wp-plugin/akismet","version":"5.0"},{"name":"wp-plugin/akismet","version":"6.0"}]}`
	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	req.RemoteAddr = "10.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	var count int
	_ = a.DB.QueryRow("SELECT COUNT(*) FROM install_events").Scan(&count)
	if w.Code != 200 || count != 2 {
		t.Fatalf("status = %d, install_events = %d; want 200 and 2", w.Code, count)
	}
}

func TestDownloads_DoesNotSpoolInvalidEntries(t *testing.T) {
	a := setupTestApp(t)
	handler := handleDownloads(a)

	longVersion := strings.Repeat("9", maxVersionLength+1)
	longName := "wp-plugin/" + strings.Repeat("a", maxPackageNameLength)
	body := `{"downloads":[{"name":"acme/thing","version":"1.0"},{"name":"wp-plugin","version":"1.0"},{"name":"wp-plugin/","version":"1.0"},` +
		`{"name":"wp-plugin/akismet","version":"` + longVersion + `"},{"name":"` + longName + `","version":"1.0"},` +
		`{"name":"wp-plugin/akismet","version":"5.0"}]}`
	req := httptest.NewRequest("POST", "/downloads", strings.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	n, err := a.InstallSpool.Len(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("spooled %d events, want 1 (only wp-plugin/akismet)", n)
	}
}

func TestOpenInstallSpool_LeavesUnwritableSpoolAlone(t *testing.T) {
	dir := t.TempDir()
	a := setupTestApp(t)
	a.Config.DB.Path = dir + "/wppackages.db"
	spoolPath := telemetry.SpoolPath(a.Config.DB.Path)

	// A healthy spool with a pending event, then made unwritable (e.g.
	// created by a root-run serve).
	s, err := telemetry.OpenSpool(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(context.Background(), []telemetry.SpoolEvent{{PackageName: "wp-plugin/akismet", Version: "1.0", ReceivedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if err := os.Chmod(spoolPath, 0444); err != nil {
		t.Fatal(err)
	}
	// SQLite creates -wal and -shm with the main file's permissions.
	restore := func() {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Chmod(spoolPath+suffix, 0644)
		}
	}
	t.Cleanup(restore)

	if spool := openInstallSpool(a); spool != nil {
		_ = spool.Close()
		t.Fatal("an unwritable spool must not be used")
	}
	if aside, _ := filepath.Glob(spoolPath + ".broken-*"); len(aside) != 0 {
		t.Fatalf("an unwritable but healthy spool was moved aside: %v", aside)
	}

	// Its pending event is still there once permissions are fixed.
	restore()
	s, err = telemetry.OpenSpool(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if n, _ := s.Len(context.Background()); n != 1 {
		t.Fatalf("spool has %d events, want the 1 pending", n)
	}
}

func TestOpenInstallSpool_MovesCorruptFileAside(t *testing.T) {
	dir := t.TempDir()
	a := setupTestApp(t)
	a.Config.DB.Path = dir + "/wppackages.db"
	spoolPath := telemetry.SpoolPath(a.Config.DB.Path)
	if err := os.WriteFile(spoolPath, []byte("this is not a sqlite database, it is garbage padding the header out"), 0644); err != nil {
		t.Fatal(err)
	}

	spool := openInstallSpool(a)
	if spool == nil {
		t.Fatal("expected a fresh spool after moving the corrupt one aside")
	}
	t.Cleanup(func() { _ = spool.Close() })
	if err := spool.Append(context.Background(), []telemetry.SpoolEvent{{PackageName: "wp-plugin/akismet", Version: "1.0", ReceivedAt: time.Now()}}); err != nil {
		t.Fatalf("fresh spool not usable: %v", err)
	}
	aside, _ := filepath.Glob(spoolPath + ".broken-*")
	if len(aside) != 1 {
		t.Fatalf("expected the corrupt spool to be kept aside, found %v", aside)
	}
}
