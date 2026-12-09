package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestPostEventAuthAndValidation(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStateStore(filepath.Join(dir, "state.json"), filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}

	const secret = "super-secret-dashboard-token"
	router := NewDashboardRouter(store, secret, "http://127.0.0.1:8080", "", discardLogger())

	validPayload := `{
		"deploy_id": "dep-001",
		"timestamp": "2026-12-08T14:00:00Z",
		"phase": "SLA_EVALUATION",
		"slot": "chirp-b",
		"build": "v2_fast",
		"weights": {"chirp-a": 90, "chirp-b": 10},
		"metrics": {"timeline_p95_ms": 1.2, "timeline_p99_ms": 2.4, "timeline_requests": 1800, "error_rate": 0.0},
		"sla_result": "PASS",
		"sla_thresholds": {
			"latency_regression_tolerance": 1.15,
			"latency_absolute_floor_ms": 5,
			"max_error_rate_increase": 0.005,
			"minimum_total_requests": 1000,
			"minimum_operation_requests": 100,
			"evaluate_p1": false
		},
		"reason": "Canary met thresholds"
	}`

	t.Run("missing auth returns 401", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/event", bytes.NewBufferString(validPayload))
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("wrong token returns 401", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/event", bytes.NewBufferString(validPayload))
		req.Header.Set("Authorization", "Bearer wrong-token")
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("unknown phase returns 400", func(t *testing.T) {
		bad := `{"deploy_id":"dep-001","timestamp":"2026-12-08T14:00:00Z","phase":"NOT_A_PHASE"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/event", bytes.NewBufferString(bad))
		req.Header.Set("Authorization", "Bearer "+secret)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("invalid sla_result returns 400", func(t *testing.T) {
		bad := `{"deploy_id":"dep-001","timestamp":"2026-12-08T14:00:00Z","phase":"SLA_EVALUATION","sla_result":"MAYBE"}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/event", bytes.NewBufferString(bad))
		req.Header.Set("Authorization", "Bearer "+secret)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("valid event persists and returns 201", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/event", bytes.NewBufferString(validPayload))
		req.Header.Set("Authorization", "Bearer "+secret)
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body.String())
		}
	})
}

func TestPersistenceAndStateReconstruction(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	eventsFile := filepath.Join(dir, "events.jsonl")

	// Authoritative state.json written by Ansible.
	stateJSON := `{
		"stable_slot": "chirp-b",
		"stable_build": "v2_fast",
		"stable_app_mode": "v2_fast",
		"canary_slot": "chirp-a",
		"canary_build": "v1",
		"canary_app_mode": "v1",
		"weights": {"chirp-a": 0, "chirp-b": 100},
		"last_deploy_id": "dep-002",
		"updated_at": "2026-12-08T14:10:00Z"
	}`
	if err := os.WriteFile(stateFile, []byte(stateJSON), 0o600); err != nil {
		t.Fatalf("write state.json: %v", err)
	}

	store1, err := NewStateStore(stateFile, eventsFile)
	if err != nil {
		t.Fatalf("NewStateStore(1): %v", err)
	}

	pass := "PASS"
	events := []DeployEvent{
		{
			DeployID:  "dep-002",
			Timestamp: "2026-12-08T14:01:00Z",
			Phase:     "BASELINE_BENCHMARK",
			Slot:      "chirp-a",
			Build:     "v1",
			Metrics:   &Metrics{TimelineP95Ms: 3.1, TimelineP99Ms: 3.5, TimelineRequests: 1800},
		},
		{
			DeployID:  "dep-002",
			Timestamp: "2026-12-08T14:02:00Z",
			Phase:     "CANARY_BENCHMARK",
			Slot:      "chirp-b",
			Build:     "v2_fast",
			Metrics:   &Metrics{TimelineP95Ms: 1.0, TimelineP99Ms: 2.1, TimelineRequests: 1800},
		},
		{
			DeployID:  "dep-002",
			Timestamp: "2026-12-08T14:03:00Z",
			Phase:     "PROMOTED",
			Slot:      "chirp-b",
			Build:     "v2_fast",
			SLAResult: &pass,
			Reason:    "Promoted chirp-b",
		},
	}
	for _, ev := range events {
		if err := store1.AppendEvent(ev); err != nil {
			t.Fatalf("AppendEvent(%s): %v", ev.Phase, err)
		}
	}

	// Simulate Mission Control restart with a fresh StateStore instance.
	store2, err := NewStateStore(stateFile, eventsFile)
	if err != nil {
		t.Fatalf("NewStateStore(2): %v", err)
	}

	router := NewDashboardRouter(store2, "tok", "http://127.0.0.1:8080", "", discardLogger())
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/state status = %d, want 200", rec.Code)
	}

	var snap DashboardState
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode state: %v", err)
	}

	if snap.Phase != "PROMOTED" {
		t.Errorf("phase = %q, want PROMOTED", snap.Phase)
	}
	if snap.StableSlot != "chirp-b" || snap.StableBuild != "v2_fast" {
		t.Errorf("stable = %s/%s, want chirp-b/v2_fast", snap.StableSlot, snap.StableBuild)
	}
	if snap.Weights["chirp-b"] != 100 || snap.Weights["chirp-a"] != 0 {
		t.Errorf("weights = %v, want chirp-a:0 chirp-b:100", snap.Weights)
	}
	if snap.BaselineMetrics == nil || snap.BaselineMetrics.TimelineP95Ms != 3.1 {
		t.Errorf("baseline_metrics = %+v, want timeline_p95_ms=3.1", snap.BaselineMetrics)
	}
	if snap.CanaryMetrics == nil || snap.CanaryMetrics.TimelineP95Ms != 1.0 {
		t.Errorf("canary_metrics = %+v, want timeline_p95_ms=1.0", snap.CanaryMetrics)
	}
	if snap.SLAResult == nil || *snap.SLAResult != "PASS" {
		t.Errorf("sla_result = %v, want PASS", snap.SLAResult)
	}
	if len(snap.Events) != 3 {
		t.Errorf("len(events) = %d, want 3", len(snap.Events))
	}
}

func TestLiveFeedHeaderForwarding(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/timeline" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-App-Version", "v2_fast")
		w.Header().Set("X-Deploy-Slot", "chirp-b")
		_, _ = w.Write([]byte(`[{"id":"usr_123","username":"bench","content":"hello"}]`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	store, err := NewStateStore(filepath.Join(dir, "state.json"), filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	router := NewDashboardRouter(store, "tok", upstream.URL, "", discardLogger())
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/live-feed", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	var got liveFeedResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode live-feed: %v", err)
	}
	if got.AppVersion != "v2_fast" || got.DeploySlot != "chirp-b" {
		t.Errorf("headers = (%q, %q), want (v2_fast, chirp-b)", got.AppVersion, got.DeploySlot)
	}
	if len(got.Tweets) != 1 {
		t.Errorf("len(tweets) = %d, want 1", len(got.Tweets))
	}
}

func TestSecondDeployAfterSlotFlip(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	eventsFile := filepath.Join(dir, "events.jsonl")

	// After a promotion, chirp-b is stable and chirp-a is the inactive/canary slot.
	stateJSON := `{
		"stable_slot": "chirp-b",
		"stable_build": "v2_fast",
		"stable_app_mode": "v2_fast",
		"canary_slot": "chirp-a",
		"canary_build": null,
		"canary_app_mode": null,
		"weights": {"chirp-a": 0, "chirp-b": 100},
		"last_deploy_id": "dep-002",
		"updated_at": "2026-12-08T14:10:00Z"
	}`
	if err := os.WriteFile(stateFile, []byte(stateJSON), 0o600); err != nil {
		t.Fatalf("write state.json: %v", err)
	}

	store, err := NewStateStore(stateFile, eventsFile)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	if err := store.AppendEvent(DeployEvent{
		DeployID:  "dep-003",
		Timestamp: "2026-12-08T14:20:00Z",
		Phase:     "CANARY_DEPLOY",
		Slot:      "chirp-a",
		Build:     "v2_buggy",
		AppMode:   "v2_buggy",
		Reason:    "Deploying v2_buggy to inactive slot chirp-a",
	}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	snap := store.Snapshot()
	if snap.StableSlot != "chirp-b" || snap.CanarySlot != "chirp-a" {
		t.Fatalf("slots = (stable=%s, canary=%s), want (chirp-b, chirp-a)", snap.StableSlot, snap.CanarySlot)
	}
	if snap.CanaryBuild != "v2_buggy" || snap.CanaryAppMode != "v2_buggy" {
		t.Fatalf("canary = (%q, %q), want (v2_buggy, v2_buggy)", snap.CanaryBuild, snap.CanaryAppMode)
	}
}
