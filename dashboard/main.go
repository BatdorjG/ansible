package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	token := strings.TrimSpace(os.Getenv("DASHBOARD_TOKEN"))
	if token == "" {
		logger.Error("startup_failed", "err", "DASHBOARD_TOKEN is required")
		os.Exit(1)
	}

	listenAddr := envOrDefault("LISTEN_ADDR", "127.0.0.1:9090")
	stateFile := envOrDefault("STATE_FILE", "/var/lib/chirp-deploy/state.json")
	eventsFile := envOrDefault("EVENTS_FILE", "/var/lib/chirp-deploy/events.jsonl")
	nginxURL := envOrDefault("NGINX_URL", "http://127.0.0.1:8080")
	staticDir := strings.TrimSpace(os.Getenv("STATIC_DIR"))

	store, err := NewStateStore(stateFile, eventsFile)
	if err != nil {
		logger.Error("state_store_init_failed", "err", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           NewDashboardRouter(store, token, nginxURL, staticDir, logger),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("mission_control_starting",
			"addr", listenAddr,
			"state_file", stateFile,
			"events_file", eventsFile,
			"nginx_url", nginxURL,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("mission_control_failed", "err", err)
			os.Exit(1)
		}
	case <-sigCtx.Done():
		logger.Info("shutdown_signal_received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("mission_control_shutdown_failed", "err", err)
		os.Exit(1)
	}

	logger.Info("mission_control_stopped")
}
