//go:build integration

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRepositoryIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	baseCfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() failed: %v", err)
	}

	db, err := OpenDB(ctx, baseCfg)
	if err != nil {
		t.Fatalf("OpenDB() failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// 1. Verify seeded dataset IDs never use the usr_ prefix (Section 6.2).
	t.Run("seeded_ids_never_start_with_usr_prefix", func(t *testing.T) {
		var badCount int
		err := db.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM tweets t
			JOIN users u ON u.id = t.user_id
			WHERE t.id LIKE 'usr\_%' ESCAPE '\' AND u.username <> $1
		`, baseCfg.TestUsername).Scan(&badCount)
		if err != nil {
			t.Fatalf("failed to check dataset ID namespace: %v", err)
		}
		if badCount > 0 {
			t.Fatalf("found %d non-test tweets with 'usr_' prefix", badCount)
		}
	})

	// 2. Verify Repository directly across v1, v2_buggy, and v2_fast.
	modes := []string{"v1", "v2_buggy", "v2_fast"}
	for _, mode := range modes {
		t.Run("mode_"+mode, func(t *testing.T) {
			cfg := baseCfg
			cfg.AppMode = mode

			repo, err := NewRepository(ctx, db, cfg)
			if err != nil {
				t.Fatalf("NewRepository(%s) failed: %v", mode, err)
			}
			t.Cleanup(func() { _ = repo.Close() })

			if err := repo.Ping(ctx); err != nil {
				t.Fatalf("Ping(%s) failed: %v", mode, err)
			}

			// Timeline check + timing
			tlStart := time.Now()
			timeline, err := repo.GetTimeline(ctx, 20)
			tlDur := time.Since(tlStart)
			if err != nil {
				t.Fatalf("GetTimeline(%s) failed: %v", mode, err)
			}
			if len(timeline) == 0 {
				t.Fatalf("GetTimeline(%s) returned 0 rows; expected seeded tweets", mode)
			}
			t.Logf("[%s] GetTimeline(20): %d rows in %v", mode, len(timeline), tlDur)

			// CreateTweet check + usr_ prefix + guaranteed cleanup
			created, err := repo.CreateTweet(ctx, cfg.TestUsername, "integration test tweet "+mode)
			if err != nil {
				t.Fatalf("CreateTweet(%s) failed: %v", mode, err)
			}
			t.Cleanup(func() {
				cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cleanCancel()
				if _, err := db.ExecContext(cleanCtx, `DELETE FROM tweets WHERE id = $1`, created.ID); err != nil {
					t.Errorf("cleanup failed for tweet %s: %v", created.ID, err)
				}
			})

			if !strings.HasPrefix(created.ID, "usr_") {
				t.Fatalf("[%s] CreateTweet ID = %q, want prefix 'usr_'", mode, created.ID)
			}
			t.Logf("[%s] CreateTweet created %s (scheduled for cleanup)", mode, created.ID)
		})
	}

	// 3. Time SearchTweets and GET /api/search against the full dataset.
	t.Run("search_latency_smoke", func(t *testing.T) {
		cfg := baseCfg
		cfg.AppMode = "v1"

		repo, err := NewRepository(ctx, db, cfg)
		if err != nil {
			t.Fatalf("NewRepository failed: %v", err)
		}
		t.Cleanup(func() { _ = repo.Close() })

		router := NewRouter(repo, cfg, discardLogger())

		for _, term := range []string{"the", "linux", "formula"} {
			start := time.Now()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/search?q="+term+"&limit=20", nil)
			router.ServeHTTP(rec, req)
			elapsed := time.Since(start)

			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/search?q=%s status = %d, want 200 (body: %s)", term, rec.Code, rec.Body.String())
			}
			t.Logf("[search] q=%q -> HTTP %d in %v (%d bytes)", term, rec.Code, elapsed, rec.Body.Len())
		}
	})
}
