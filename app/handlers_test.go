package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type mockRepo struct {
	pingErr       error
	timeline      []Tweet
	timelineErr   error
	lastLimit     int
	searchResults []Tweet
	searchErr     error
	lastQuery     string
	createErr     error
}

func (m *mockRepo) Ping(ctx context.Context) error {
	return m.pingErr
}

func (m *mockRepo) GetTimeline(ctx context.Context, limit int) ([]Tweet, error) {
	m.lastLimit = limit
	return m.timeline, m.timelineErr
}

func (m *mockRepo) SearchTweets(ctx context.Context, query string, limit int) ([]Tweet, error) {
	m.lastQuery = query
	m.lastLimit = limit
	return m.searchResults, m.searchErr
}

func (m *mockRepo) CreateTweet(ctx context.Context, username, content string) (Tweet, error) {
	if m.createErr != nil {
		return Tweet{}, m.createErr
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Tweet{}, err
	}
	return Tweet{
		ID:        "usr_" + id.String(),
		Username:  username,
		Content:   content,
		CreatedAt: time.Now().UTC(),
	}, nil
}

func testConfig() Config {
	return Config{
		ListenAddr:       "127.0.0.1:8081",
		AppMode:          "v2_fast",
		DeploySlot:       "chirp-b",
		TestUsername:     "bench_user",
		TimelineMaxLimit: 50,
		MaxTweetLength:   280,
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func assertIdentityHeaders(t *testing.T, res *http.Response, cfg Config) {
	t.Helper()
	if got := res.Header.Get("X-App-Version"); got != cfg.AppMode {
		t.Errorf("X-App-Version = %q, want %q", got, cfg.AppMode)
	}
	if got := res.Header.Get("X-Deploy-Slot"); got != cfg.DeploySlot {
		t.Errorf("X-Deploy-Slot = %q, want %q", got, cfg.DeploySlot)
	}
}

func TestHealthEndpoint(t *testing.T) {
	cfg := testConfig()

	t.Run("healthy returns 200", func(t *testing.T) {
		router := NewRouter(&mockRepo{}, cfg, discardLogger())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/health", nil)

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})

	t.Run("db down returns 503 without leaking internal error", func(t *testing.T) {
		repo := &mockRepo{pingErr: errors.New("password authentication failed for user chirp")}
		router := NewRouter(repo, cfg, discardLogger())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/health", nil)

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "password") {
			t.Fatalf("response leaked internal DB error: %s", rec.Body.String())
		}
	})
}

func TestTimelineEndpoint(t *testing.T) {
	cfg := testConfig()

	t.Run("default limit and empty array not null", func(t *testing.T) {
		repo := &mockRepo{timeline: nil}
		router := NewRouter(repo, cfg, discardLogger())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/timeline", nil)

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if repo.lastLimit != 20 {
			t.Errorf("limit = %d, want 20", repo.lastLimit)
		}
		if strings.TrimSpace(rec.Body.String()) != "[]" {
			t.Errorf("body = %q, want []", rec.Body.String())
		}
	})

	t.Run("clamps limit to TimelineMaxLimit", func(t *testing.T) {
		repo := &mockRepo{}
		router := NewRouter(repo, cfg, discardLogger())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/timeline?limit=999", nil)

		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if repo.lastLimit != cfg.TimelineMaxLimit {
			t.Errorf("limit = %d, want %d", repo.lastLimit, cfg.TimelineMaxLimit)
		}
	})

	t.Run("rejects invalid limit", func(t *testing.T) {
		router := NewRouter(&mockRepo{}, cfg, discardLogger())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/timeline?limit=-5", nil)

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})
}

func TestSearchEndpoint(t *testing.T) {
	cfg := testConfig()

	for _, tc := range []struct {
		name string
		url  string
	}{
		{"missing q", "/api/search"},
		{"blank q", "/api/search?q=%20%20"},
		{"too short q", "/api/search?q=a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRouter(&mockRepo{}, cfg, discardLogger())
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)

			router.ServeHTTP(rec, req)
			assertIdentityHeaders(t, rec.Result(), cfg)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
		})
	}

	t.Run("valid query returns 200 and array", func(t *testing.T) {
		repo := &mockRepo{searchResults: nil}
		router := NewRouter(repo, cfg, discardLogger())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/search?q=golang&limit=10", nil)

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if repo.lastQuery != "golang" || repo.lastLimit != 10 {
			t.Errorf("got query=%q limit=%d, want golang / 10", repo.lastQuery, repo.lastLimit)
		}
		if strings.TrimSpace(rec.Body.String()) != "[]" {
			t.Errorf("body = %q, want []", rec.Body.String())
		}
	})
}

func TestCreateTweetEndpoint(t *testing.T) {
	cfg := testConfig()

	t.Run("creates tweet with usr_ prefix", func(t *testing.T) {
		router := NewRouter(&mockRepo{}, cfg, discardLogger())
		body := bytes.NewBufferString(`{"text":"Hello from Chirp"}`)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/tweets", body)

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)

		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201", rec.Code)
		}

		var created Tweet
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if !strings.HasPrefix(created.ID, "usr_") {
			t.Errorf("tweet ID = %q, want prefix 'usr_'", created.ID)
		}
		if created.Username != cfg.TestUsername {
			t.Errorf("username = %q, want %q", created.Username, cfg.TestUsername)
		}
	})

	t.Run("rejects empty text", func(t *testing.T) {
		router := NewRouter(&mockRepo{}, cfg, discardLogger())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/tweets", bytes.NewBufferString(`{"text":"   "}`))

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("rejects overly long text", func(t *testing.T) {
		router := NewRouter(&mockRepo{}, cfg, discardLogger())
		longText := strings.Repeat("a", cfg.MaxTweetLength+1)
		payload, _ := json.Marshal(map[string]string{"text": longText})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/tweets", bytes.NewReader(payload))

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("rejects malformed JSON", func(t *testing.T) {
		router := NewRouter(&mockRepo{}, cfg, discardLogger())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/tweets", bytes.NewBufferString(`{"text":`))

		router.ServeHTTP(rec, req)
		assertIdentityHeaders(t, rec.Result(), cfg)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})
}
