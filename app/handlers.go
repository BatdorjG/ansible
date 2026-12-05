package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	defaultTimelineLimit = 20
	minSearchQueryLength = 2
	maxSearchQueryLength = 200
	maxTweetBodyBytes    = 16 << 10 // 16 KiB
)

// ChirpStore decouples HTTP handlers from *Repository for unit testing.
type ChirpStore interface {
	Ping(ctx context.Context) error
	GetTimeline(ctx context.Context, limit int) ([]Tweet, error)
	SearchTweets(ctx context.Context, query string, limit int) ([]Tweet, error)
	CreateTweet(ctx context.Context, username, content string) (Tweet, error)
}

type API struct {
	repo   ChirpStore
	cfg    Config
	logger *slog.Logger
}

func NewRouter(repo ChirpStore, cfg Config, logger *slog.Logger) http.Handler {
	api := &API{
		repo:   repo,
		cfg:    cfg,
		logger: logger,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", api.handleHealth)
	mux.HandleFunc("GET /api/timeline", api.handleTimeline)
	mux.HandleFunc("GET /api/search", api.handleSearch)
	mux.HandleFunc("POST /api/tweets", api.handleCreateTweet)

	return withHeadersAndLogging(mux, cfg, logger)
}

func (a *API) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := a.repo.Ping(r.Context()); err != nil {
		a.logger.Error("health_check_failed", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "unavailable",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status": "ok",
	})
}

func (a *API) handleTimeline(w http.ResponseWriter, r *http.Request) {
	limit, err := a.parseLimit(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	tweets, err := a.repo.GetTimeline(r.Context(), limit)
	if err != nil {
		a.logger.Error("timeline_query_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load timeline")
		return
	}
	if tweets == nil {
		tweets = []Tweet{}
	}

	writeJSON(w, http.StatusOK, tweets)
}

func (a *API) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	qLen := utf8.RuneCountInString(q)
	if qLen < minSearchQueryLength || qLen > maxSearchQueryLength {
		writeError(w, http.StatusBadRequest, "query parameter 'q' must be between 2 and 200 characters")
		return
	}

	limit, err := a.parseLimit(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	tweets, err := a.repo.SearchTweets(r.Context(), q, limit)
	if err != nil {
		a.logger.Error("search_query_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to search tweets")
		return
	}
	if tweets == nil {
		tweets = []Tweet{}
	}

	writeJSON(w, http.StatusOK, tweets)
}

type createTweetRequest struct {
	Text string `json:"text"`
}

func (a *API) handleCreateTweet(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxTweetBodyBytes)

	var req createTweetRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "request body must contain a single JSON object")
		return
	}

	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeError(w, http.StatusBadRequest, "tweet text must not be empty")
		return
	}
	if utf8.RuneCountInString(text) > a.cfg.MaxTweetLength {
		writeError(w, http.StatusBadRequest, "tweet text exceeds maximum length")
		return
	}

	tweet, err := a.repo.CreateTweet(r.Context(), a.cfg.TestUsername, text)
	if err != nil {
		a.logger.Error("create_tweet_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to create tweet")
		return
	}

	writeJSON(w, http.StatusCreated, tweet)
}

func (a *API) parseLimit(r *http.Request) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return min(defaultTimelineLimit, a.cfg.TimelineMaxLimit), nil
	}

	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, errors.New("limit must be a positive integer")
	}
	if n > a.cfg.TimelineMaxLimit {
		return a.cfg.TimelineMaxLimit, nil
	}
	return n, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
