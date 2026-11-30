package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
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
			if dl.Name == "" || dl.Version == "" {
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

		// Spool instead of writing to the main database: Composer gives up
		// after 3 seconds and never retries, so the request must not wait on
		// the main database's write lock. The background ingester moves
		// spooled events into install_events. A client disconnect must not
		// cancel the append.
		ctx := context.WithoutCancel(r.Context())
		if a.InstallSpool == nil {
			// Spool unavailable (see ListenAndServe): write directly.
			if err := telemetry.RecordDirect(ctx, a.DB, events, a.Config.Telemetry.DedupeWindowSeconds); err != nil {
				a.Logger.Error("failed to record install events without spool", "count", len(events), "error", err)
				sentry.CaptureException(fmt.Errorf("recording %d install events without spool: %w", len(events), err))
			}
		} else if err := a.InstallSpool.Append(ctx, events); err != nil {
			a.Logger.Error("failed to spool install events; they are lost", "count", len(events), "error", err)
			sentry.CaptureException(fmt.Errorf("spooling %d install events: %w", len(events), err))
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}
}

// clientIP extracts the IP address from RemoteAddr, stripping the port.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr // fallback if no port
	}
	return host
}
