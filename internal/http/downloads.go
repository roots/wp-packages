package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/getsentry/sentry-go"

	"github.com/roots/wp-packages/internal/app"
	"github.com/roots/wp-packages/internal/telemetry"
)

type notifyBatchRequest struct {
	Downloads []downloadEntry `json:"downloads"`
}

type downloadEntry struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

const (
	maxDownloadsRequestBodyBytes = 1 << 20 // 1 MiB
	maxDownloadsPerRequest       = 1000
	// Real names top out around 140 characters and versions around 20; the
	// limits keep hostile payloads from bloating the spool and the
	// ingester's batches.
	maxPackageNameLength = 255
	maxVersionLength     = 128
)

func handleDownloads(a *app.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req notifyBatchRequest
		r.Body = http.MaxBytesReader(w, r.Body, maxDownloadsRequestBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}

		// Composer sends every installed package from this repository in one
		// request, so the cap is only an abuse limit; it must stay well above
		// any real project's dependency count.
		downloads := req.Downloads
		if len(downloads) > maxDownloadsPerRequest {
			a.Logger.Warn("truncating oversized install notification", "count", len(downloads), "kept", maxDownloadsPerRequest)
			downloads = downloads[:maxDownloadsPerRequest]
		}

		ip := clientIP(r)
		ipHash := telemetry.HashIP(ip)
		uaHash := telemetry.HashUserAgent(r.Header.Get("User-Agent"))
		receivedAt := time.Now()

		events := make([]telemetry.SpoolEvent, 0, len(downloads))
		for _, dl := range downloads {
			// Names from other vendors can never be counted; don't put them on disk.
			if dl.Version == "" || len(dl.Version) > maxVersionLength ||
				len(dl.Name) > maxPackageNameLength || !telemetry.IsPackageName(dl.Name) {
				continue
			}
			events = append(events, telemetry.SpoolEvent{
				PackageName:   dl.Name,
				Version:       dl.Version,
				IPHash:        ipHash,
				UserAgentHash: uaHash,
				ReceivedAt:    receivedAt,
			})
		}

		// A client disconnect must not cancel storing the events.
		recordInstalls(context.WithoutCancel(r.Context()), a, events)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}
}

// directRecordTimeout bounds a direct write to the main database when the
// spool is unavailable, so requests can't pile up behind a long-held lock. It
// stays under the server's 10s shutdown drain so a restart doesn't cut a
// direct write off midway.
const directRecordTimeout = 8 * time.Second

// recordInstalls stores received install events. They go to the spool
// rather than the main database: Composer gives up after 3 seconds and never
// retries, so the request must not wait on the main database's write lock.
// The background ingester moves spooled events into install_events. If the
// spool is unavailable or an append fails, the events are written directly
// to the main database instead, which only loses them if it stays locked.
func recordInstalls(ctx context.Context, a *app.App, events []telemetry.SpoolEvent) {
	if len(events) == 0 {
		return
	}
	if a.InstallSpool != nil {
		err := a.InstallSpool.Append(ctx, events)
		if err == nil {
			return
		}
		a.Logger.Error("failed to spool install events; recording directly", "count", len(events), "error", err)
		reportThrottled(&lastSpoolFailureReport, fmt.Errorf("spooling %d install events: %w", len(events), err))
	}

	ctx, cancel := context.WithTimeout(ctx, directRecordTimeout)
	defer cancel()
	if err := telemetry.RecordDirect(ctx, a.TelemetryDB(), events, a.Config.Telemetry.DedupeWindowSeconds); err != nil {
		a.Logger.Error("failed to record install events; they are lost", "count", len(events), "error", err)
		reportThrottled(&lastDirectFailureReport, fmt.Errorf("recording %d install events directly: %w", len(events), err))
	}
}

// A failure on the /downloads path tends to repeat on every request, so each
// kind is reported to Sentry at most once a minute; every occurrence is
// still logged.
const installFailureReportEvery = time.Minute

var lastSpoolFailureReport, lastDirectFailureReport atomic.Int64

func reportThrottled(last *atomic.Int64, err error) {
	now := time.Now().UnixNano()
	prev := last.Load()
	if now-prev < int64(installFailureReportEvery) || !last.CompareAndSwap(prev, now) {
		return
	}
	sentry.CaptureException(err)
}

// clientIP extracts the IP address from RemoteAddr, stripping the port.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr // fallback if no port
	}
	return host
}

// rateLimitKey returns the key per-client rate limits count against. A single
// IPv6 client usually controls a whole /64, so those addresses share a key;
// otherwise it could avoid a limit by changing address.
func rateLimitKey(r *http.Request) string {
	ip := clientIP(r)
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
}
