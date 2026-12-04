package http

import (
	"testing"

	"github.com/roots/wp-packages/internal/telemetry"
)

// Install counts and the OG image change without touching updated_at, so the
// package page's ETag has to cover them or clients keep a stale page via 304.
func TestDetailETagParts_ChangesWithEverythingShown(t *testing.T) {
	og := "2026-12-01T00:00:00Z"
	base := func() (*packageDetail, []telemetry.MonthlyInstall) {
		pkg := &packageDetail{OGImageGeneratedAt: &og}
		pkg.Type, pkg.Name, pkg.UpdatedAt, pkg.WpPackagesInstallsTotal = "plugin", "foo", "2026-01-01T00:00:00Z", 10
		return pkg, []telemetry.MonthlyInstall{{Month: "2026-12", Installs: 10}}
	}
	etag := func(pkg *packageDetail, m []telemetry.MonthlyInstall) string {
		var s string
		for _, p := range detailETagParts(pkg, m) {
			s += p + "\x00"
		}
		return s
	}
	pkg, monthly := base()
	want := etag(pkg, monthly)

	changes := map[string]func(*packageDetail, []telemetry.MonthlyInstall) []telemetry.MonthlyInstall{
		"updated_at": func(p *packageDetail, m []telemetry.MonthlyInstall) []telemetry.MonthlyInstall {
			p.UpdatedAt = "2026-02-01T00:00:00Z"
			return m
		},
		"installs total": func(p *packageDetail, m []telemetry.MonthlyInstall) []telemetry.MonthlyInstall {
			p.WpPackagesInstallsTotal++
			return m
		},
		"og image": func(p *packageDetail, m []telemetry.MonthlyInstall) []telemetry.MonthlyInstall {
			p.OGImageGeneratedAt = nil
			return m
		},
		"monthly installs": func(p *packageDetail, m []telemetry.MonthlyInstall) []telemetry.MonthlyInstall {
			return []telemetry.MonthlyInstall{{Month: "2026-12", Installs: 11}}
		},
	}
	for name, change := range changes {
		pkg, monthly := base()
		monthly = change(pkg, monthly)
		if etag(pkg, monthly) == want {
			t.Errorf("ETag unchanged when %s changed", name)
		}
	}
}
