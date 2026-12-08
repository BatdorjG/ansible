package main

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

//go:embed static
var embeddedStaticFS embed.FS

const (
	maxEventBodyBytes = 64 << 10 // 64 KiB
	liveFeedLimit     = 10
)

type DashboardAPI struct {
	store      *StateStore
	token      string
	nginxURL   string
	httpClient *http.Client
	logger     *slog.Logger
}

func NewDashboardRouter(store *StateStore, token, nginxURL, staticDir string, logger *slog.Logger) http.Handler {
	api := &DashboardAPI{
		store:    store,
		token:    token,
		nginxURL: strings.TrimRight(nginxURL, "/"),
		httpClient: &http.Client{
			Timeout: 3 * time.Second,
		},
		logger: logger,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", api.handleHealth)
	mux.HandleFunc("POST /api/event", api.handlePostEvent)
	mux.HandleFunc("GET /api/state", api.handleGetState)
	mux.HandleFunc("GET /api/live-feed", api.handleLiveFeed)

	var staticHandler http.Handler
	if staticDir != "" {
		staticHandler = http.FileServer(http.Dir(staticDir))
	} else {
		sub, err := fs.Sub(embeddedStaticFS, "static")
		if err != nil {
			panic("failed to load embedded static assets: " + err.Error())
		}
		staticHandler = http.FileServer(http.FS(sub))
	}
	mux.Handle("/", staticHandler)

	return withRequestLogging(mux, logger)
}

func (a *DashboardAPI) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *DashboardAPI) handlePostEvent(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="mission-control"`)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxEventBodyBytes)
	var ev DeployEvent
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "request body must contain a single JSON object")
		return
	}

	if err := ValidateEvent(ev); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := a.store.AppendEvent(ev); err != nil {
		a.logger.Error("append_event_failed", "deploy_id", ev.DeployID, "phase", ev.Phase, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to persist event")
		return
	}

	a.logger.Info("deploy_event_recorded",
		"deploy_id", ev.DeployID,
		"phase", ev.Phase,
		"slot", ev.Slot,
		"build", ev.Build,
	)

	writeJSON(w, http.StatusCreated, ev)
}

func (a *DashboardAPI) handleGetState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, a.store.Snapshot())
}

type liveFeedResponse struct {
	AppVersion string            `json:"app_version"`
	DeploySlot string            `json:"deploy_slot"`
	FetchedAt  string            `json:"fetched_at"`
	Tweets     []json.RawMessage `json:"tweets"`
}

func (a *DashboardAPI) handleLiveFeed(w http.ResponseWriter, r *http.Request) {
	target := a.nginxURL + "/api/timeline?limit=10"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to construct upstream request")
		return
	}
	req.Header.Set("X-Canary", "auto")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		a.logger.Warn("live_feed_upstream_error", "err", err)
		writeError(w, http.StatusBadGateway, "upstream timeline unavailable")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		a.logger.Warn("live_feed_upstream_status", "status", resp.StatusCode)
		writeError(w, http.StatusBadGateway, "upstream returned non-200 status")
		return
	}

	var tweets []json.RawMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tweets); err != nil {
		a.logger.Warn("live_feed_decode_error", "err", err)
		writeError(w, http.StatusBadGateway, "invalid upstream JSON response")
		return
	}
	if tweets == nil {
		tweets = []json.RawMessage{}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, liveFeedResponse{
		AppVersion: resp.Header.Get("X-App-Version"),
		DeploySlot: resp.Header.Get("X-Deploy-Slot"),
		FetchedAt:  time.Now().UTC().Format(time.RFC3339),
		Tweets:     tweets,
	})
}

func (a *DashboardAPI) authorized(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	provided := auth[len(prefix):]
	if len(provided) == 0 || len(a.token) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(a.token)) == 1
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func withRequestLogging(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		// Never log Authorization headers, tokens, or request bodies.
		logger.Info("dashboard_http_request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", float64(time.Since(start).Microseconds())/1000.0,
		)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
