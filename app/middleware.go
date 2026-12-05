package main

import (
	"log/slog"
	"net/http"
	"time"
)

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// withHeadersAndLogging attaches deployment identity headers to every response
// (including errors) and logs structured request metadata without sensitive data.
func withHeadersAndLogging(next http.Handler, cfg Config, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		w.Header().Set("X-App-Version", cfg.AppMode)
		w.Header().Set("X-Deploy-Slot", cfg.DeploySlot)

		rec := &statusRecorder{
			ResponseWriter: w,
			status:         http.StatusOK,
		}

		next.ServeHTTP(rec, r)

		logger.Info("http_request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", float64(time.Since(start).Microseconds())/1000.0,
			"version", cfg.AppMode,
			"slot", cfg.DeploySlot,
		)
	})
}
