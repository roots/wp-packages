package http

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/roots/wp-packages/internal/app"
	"github.com/roots/wp-packages/internal/db"
	"github.com/roots/wp-packages/internal/telemetry"
)

// systemdListener returns a net.Listener from a socket fd passed by systemd
// socket activation (sd_listen_fds protocol). Returns nil if not running
// under socket activation.
func systemdListener() (net.Listener, error) {
	pid, err := strconv.Atoi(os.Getenv("LISTEN_PID"))
	if err != nil || pid != os.Getpid() {
		return nil, nil
	}
	nfds, err := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	if err != nil || nfds < 1 {
		return nil, nil
	}

	f := os.NewFile(3, "systemd-socket")
	ln, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("creating listener from systemd fd: %w", err)
	}

	_ = os.Unsetenv("LISTEN_PID")
	_ = os.Unsetenv("LISTEN_FDS")
	return ln, nil
}

func ListenAndServe(a *app.App) error {
	// Install telemetry writes to the main database through its own
	// connection: while it waits for the write lock (up to busy_timeout), it
	// must not hold the server's only connection and stall every page.
	if a.InstallDB == nil {
		if installDB, err := db.Open(a.Config.DB.Path); err != nil {
			a.Logger.Error("opening install telemetry connection; sharing the server's", "error", err)
			sentry.CaptureException(fmt.Errorf("opening install telemetry connection: %w", err))
		} else {
			defer func() { _ = installDB.Close() }()
			a.InstallDB = installDB
		}
	}

	if a.InstallSpool == nil {
		if spool := openInstallSpool(a); spool != nil {
			defer func() { _ = spool.Close() }()
			a.InstallSpool = spool
		}
	}

	if a.InstallSpool != nil {
		// Move spooled install events into the main database in the background.
		ingestCtx, stopIngest := context.WithCancel(context.Background())
		ingestDone := make(chan struct{})
		go func() {
			defer close(ingestDone)
			(&telemetry.Ingester{
				Spool:               a.InstallSpool,
				DB:                  a.TelemetryDB(),
				DedupeWindowSeconds: a.Config.Telemetry.DedupeWindowSeconds,
				Logger:              a.Logger,
			}).Run(ingestCtx)
		}()
		// Runs after the server has drained, so in-flight requests finish
		// spooling first, and before the spool and connection close. Anything
		// not yet ingested stays in the spool for the next start.
		defer func() {
			stopIngest()
			<-ingestDone
		}()
	}

	router := NewRouter(a)

	csrfProtection := http.NewCrossOriginProtection()
	handler := csrfProtection.Handler(router)

	srv := &http.Server{
		Addr:         a.Config.Server.Addr,
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	errCh := make(chan error, 1)

	ln, err := systemdListener()
	if err != nil {
		return err
	}

	if ln != nil {
		a.Logger.Info("using systemd socket activation")
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("server error: %w", err)
			}
			close(errCh)
		}()
	} else {
		a.Logger.Info("starting server", "addr", a.Config.Server.Addr)
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("server error: %w", err)
			}
			close(errCh)
		}()
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case <-sigCtx.Done():
		a.Logger.Info("shutting down", "cause", context.Cause(sigCtx))
		stop()
	case err := <-errCh:
		if err != nil {
			sentry.CaptureException(err)
			sentry.Flush(2 * time.Second)
			return err
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		shutdownErr := fmt.Errorf("shutdown: %w", err)
		sentry.CaptureException(shutdownErr)
		sentry.Flush(2 * time.Second)
		return shutdownErr
	}

	a.Logger.Info("server stopped")
	return nil
}

// openInstallSpool opens the install spool. A spool that can't be opened must
// not take the whole site down. A corrupt file is moved aside, keeping
// whatever it holds for manual recovery (docs/telemetry.md), and a fresh one
// is created. For anything else (unwritable, disk full, ...) the file is left
// alone. If there's still no spool, it returns nil and /downloads writes
// directly to the main database.
func openInstallSpool(a *app.App) *telemetry.Spool {
	path := telemetry.SpoolPath(a.Config.DB.Path)
	spool, err := telemetry.OpenSpool(path)
	if err == nil {
		return spool
	}
	report := func(msg string, err error) {
		a.Logger.Error(msg, "path", path, "error", err)
		sentry.CaptureException(fmt.Errorf("%s: %w", msg, err))
	}

	if telemetry.IsCorrupt(err) {
		aside := fmt.Sprintf("%s.broken-%d", path, time.Now().Unix())
		report("install spool unusable; moving it aside to "+aside, err)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if renameErr := os.Rename(path+suffix, aside+suffix); renameErr != nil && !os.IsNotExist(renameErr) {
				report("moving install spool aside", renameErr)
			}
		}
		if spool, err = telemetry.OpenSpool(path); err == nil {
			return spool
		}
	}

	report("install spool unavailable; recording installs directly to the main database", err)
	return nil
}
