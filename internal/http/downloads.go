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

const maxDownloadsRequestBodyBytes = 1 << 20 // 1 MiB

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

		// Cap batch size
		downloads := req.Downloads
		if len(downloads) > 100 {
			downloads = downloads[:100]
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
		if err := a.InstallSpool.Append(context.WithoutCancel(r.Context()), events); err != nil {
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
