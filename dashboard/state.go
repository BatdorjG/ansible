package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const maxAuditEventsReturned = 100

// Shared deployment phase enum (AGENT.md Section 9.3).
var validPhases = map[string]struct{}{
	"IDLE":                {},
	"PREFLIGHT":           {},
	"CANARY_DEPLOY":       {},
	"CANARY_HEALTH_CHECK": {},
	"BASELINE_WARMUP":     {},
	"CANARY_WARMUP":       {},
	"BASELINE_BENCHMARK":  {},
	"CANARY_BENCHMARK":    {},
	"CANARY_OBSERVATION":  {},
	"SLA_EVALUATION":      {},
	"PROMOTING":           {},
	"PROMOTED":            {},
	"ROLLING_BACK":        {},
	"ROLLED_BACK":         {},
	"ABORTED":             {},
	"FAILED":              {},
}

var validSLAResults = map[string]struct{}{
	"PASS":    {},
	"FAIL":    {},
	"INVALID": {},
}

type Metrics struct {
	TimelineP95Ms    float64 `json:"timeline_p95_ms,omitempty"`
	TimelineP99Ms    float64 `json:"timeline_p99_ms,omitempty"`
	TimelineRequests int     `json:"timeline_requests,omitempty"`
	SearchP95Ms      float64 `json:"search_p95_ms,omitempty"`
	SearchP99Ms      float64 `json:"search_p99_ms,omitempty"`
	SearchRequests   int     `json:"search_requests,omitempty"`
	PostP95Ms        float64 `json:"post_p95_ms,omitempty"`
	PostP99Ms        float64 `json:"post_p99_ms,omitempty"`
	PostRequests     int     `json:"post_requests,omitempty"`
	TotalRequests    int     `json:"total_requests,omitempty"`
	ErrorRate        float64 `json:"error_rate"`
}

type SLAThresholds struct {
	LatencyRegressionTolerance float64 `json:"latency_regression_tolerance,omitempty"`
	LatencyAbsoluteFloorMs     float64 `json:"latency_absolute_floor_ms,omitempty"`
	MaxErrorRateIncrease       float64 `json:"max_error_rate_increase,omitempty"`
	MinimumTotalRequests       int     `json:"minimum_total_requests,omitempty"`
	MinimumOperationRequests   int     `json:"minimum_operation_requests,omitempty"`
	EvaluateP1                 bool    `json:"evaluate_p1,omitempty"`
}

type DeployEvent struct {
	DeployID      string         `json:"deploy_id"`
	Timestamp     string         `json:"timestamp"`
	Phase         string         `json:"phase"`
	Slot          string         `json:"slot,omitempty"`
	Build         string         `json:"build,omitempty"`
	AppMode       string         `json:"app_mode,omitempty"`
	Weights       map[string]int `json:"weights,omitempty"`
	Metrics       *Metrics       `json:"metrics,omitempty"`
	SLAResult     *string        `json:"sla_result"`
	SLAThresholds *SLAThresholds `json:"sla_thresholds,omitempty"`
	Reason        string         `json:"reason,omitempty"`
}

// PersistentState mirrors /var/lib/chirp-deploy/state.json (AGENT.md Section 9.1).
type PersistentState struct {
	StableSlot    string         `json:"stable_slot"`
	StableBuild   string         `json:"stable_build"`
	StableAppMode string         `json:"stable_app_mode"`
	CanarySlot    string         `json:"canary_slot"`
	CanaryBuild   *string        `json:"canary_build"`
	CanaryAppMode *string        `json:"canary_app_mode"`
	Weights       map[string]int `json:"weights"`
	LastDeployID  *string        `json:"last_deploy_id"`
	UpdatedAt     string         `json:"updated_at"`
}

// DashboardState is returned by GET /api/state.
type DashboardState struct {
	Phase           string         `json:"phase"`
	DeployID        string         `json:"deploy_id"`
	StableSlot      string         `json:"stable_slot"`
	StableBuild     string         `json:"stable_build"`
	StableAppMode   string         `json:"stable_app_mode"`
	CanarySlot      string         `json:"canary_slot"`
	CanaryBuild     string         `json:"canary_build"`
	CanaryAppMode   string         `json:"canary_app_mode"`
	Weights         map[string]int `json:"weights"`
	BaselineMetrics *Metrics       `json:"baseline_metrics,omitempty"`
	CanaryMetrics   *Metrics       `json:"canary_metrics,omitempty"`
	LatestMetrics   *Metrics       `json:"latest_metrics,omitempty"`
	SLAResult       *string        `json:"sla_result"`
	SLAThresholds   *SLAThresholds `json:"sla_thresholds,omitempty"`
	Reason          string         `json:"reason,omitempty"`
	UpdatedAt       string         `json:"updated_at"`
	Events          []DeployEvent  `json:"events"`
}

func ValidateEvent(ev DeployEvent) error {
	if strings.TrimSpace(ev.DeployID) == "" {
		return errors.New("deploy_id is required")
	}
	if strings.TrimSpace(ev.Timestamp) == "" {
		return errors.New("timestamp is required")
	}
	if _, err := time.Parse(time.RFC3339, ev.Timestamp); err != nil {
		return errors.New("timestamp must be valid RFC3339")
	}
	if _, ok := validPhases[ev.Phase]; !ok {
		return fmt.Errorf("unknown phase %q", ev.Phase)
	}
	if ev.SLAResult != nil && *ev.SLAResult != "" {
		if _, ok := validSLAResults[*ev.SLAResult]; !ok {
			return fmt.Errorf("invalid sla_result %q (expected PASS, FAIL, or INVALID)", *ev.SLAResult)
		}
	}
	return nil
}

type StateStore struct {
	mu         sync.RWMutex
	stateFile  string
	eventsFile string
	events     []DeployEvent
}

func NewStateStore(stateFile, eventsFile string) (*StateStore, error) {
	s := &StateStore{
		stateFile:  stateFile,
		eventsFile: eventsFile,
		events:     []DeployEvent{},
	}
	if err := s.loadEvents(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *StateStore) loadEvents() error {
	f, err := os.Open(s.eventsFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open events file: %w", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var loaded []DeployEvent
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev DeployEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		loaded = append(loaded, ev)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan events file: %w", err)
	}
	s.events = loaded
	return nil
}

func (s *StateStore) AppendEvent(ev DeployEvent) error {
	if err := ValidateEvent(ev); err != nil {
		return err
	}

	line, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	line = append(line, '\n')

	s.mu.Lock()
	defer s.mu.Unlock()

	if dir := filepath.Dir(s.eventsFile); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create events dir: %w", err)
		}
	}

	f, err := os.OpenFile(s.eventsFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open events file for append: %w", err)
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("write event: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync events file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close events file: %w", err)
	}

	s.events = append(s.events, ev)
	return nil
}

func (s *StateStore) readPersistentState() (*PersistentState, error) {
	data, err := os.ReadFile(s.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var ps PersistentState
	if err := json.Unmarshal(data, &ps); err != nil {
		return nil, err
	}
	return &ps, nil
}

// Snapshot reconstructs the current dashboard state by seeding slot identity from
// state.json, replaying the durable events.jsonl audit log, and overlaying
// state.json's authoritative stable/weight fields.
func (s *StateStore) Snapshot() DashboardState {
	s.mu.RLock()
	eventsCopy := make([]DeployEvent, len(s.events))
	copy(eventsCopy, s.events)
	s.mu.RUnlock()

	state := DashboardState{
		Phase:         "IDLE",
		StableSlot:    "chirp-a",
		StableBuild:   "v1",
		StableAppMode: "v1",
		CanarySlot:    "chirp-b",
		Weights: map[string]int{
			"chirp-a": 100,
			"chirp-b": 0,
		},
		Events: []DeployEvent{},
	}

	ps, psErr := s.readPersistentState()

	// 1. Seed StableSlot / CanarySlot from state.json first so event replay
	// matches the active canary slot even after a promotion flips slots.
	if psErr == nil && ps != nil {
		if ps.StableSlot != "" {
			state.StableSlot = ps.StableSlot
		}
		if ps.CanarySlot != "" {
			state.CanarySlot = ps.CanarySlot
		}
	}

	// 2. Replay events to reconstruct phase, active deploy metrics, SLA, and canary metadata.
	for _, ev := range eventsCopy {
		if ev.DeployID != state.DeployID {
			state.DeployID = ev.DeployID
			state.BaselineMetrics = nil
			state.CanaryMetrics = nil
			state.LatestMetrics = nil
			state.SLAResult = nil
			state.SLAThresholds = nil
			state.CanaryBuild = ""
			state.CanaryAppMode = ""
		}
		state.Phase = ev.Phase
		state.UpdatedAt = ev.Timestamp
		if ev.Reason != "" {
			state.Reason = ev.Reason
		}
		if len(ev.Weights) > 0 {
			state.Weights = cloneWeights(ev.Weights)
		}
		if ev.Slot != "" && ev.Slot == state.CanarySlot {
			if ev.Build != "" {
				state.CanaryBuild = ev.Build
			}
			if ev.AppMode != "" {
				state.CanaryAppMode = ev.AppMode
			} else if ev.Build != "" && state.CanaryAppMode == "" {
				state.CanaryAppMode = ev.Build
			}
		}
		if ev.Metrics != nil {
			mCopy := *ev.Metrics
			state.LatestMetrics = &mCopy
			switch ev.Phase {
			case "BASELINE_BENCHMARK":
				state.BaselineMetrics = &mCopy
			case "CANARY_BENCHMARK":
				state.CanaryMetrics = &mCopy
			}
		}
		if ev.SLAResult != nil && *ev.SLAResult != "" {
			val := *ev.SLAResult
			state.SLAResult = &val
		}
		if ev.SLAThresholds != nil {
			tCopy := *ev.SLAThresholds
			state.SLAThresholds = &tCopy
		}
	}

	// 3. Overlay authoritative state.json fields.
	if psErr == nil && ps != nil {
		if ps.StableSlot != "" {
			state.StableSlot = ps.StableSlot
		}
		if ps.StableBuild != "" {
			state.StableBuild = ps.StableBuild
		}
		if ps.StableAppMode != "" {
			state.StableAppMode = ps.StableAppMode
		}
		if ps.CanarySlot != "" {
			state.CanarySlot = ps.CanarySlot
		}
		if ps.CanaryBuild != nil && *ps.CanaryBuild != "" {
			state.CanaryBuild = *ps.CanaryBuild
		}
		if ps.CanaryAppMode != nil && *ps.CanaryAppMode != "" {
			state.CanaryAppMode = *ps.CanaryAppMode
		}
		if len(ps.Weights) > 0 {
			state.Weights = cloneWeights(ps.Weights)
		}
		if state.DeployID == "" && ps.LastDeployID != nil {
			state.DeployID = *ps.LastDeployID
		}
		if ps.UpdatedAt != "" && ps.UpdatedAt > state.UpdatedAt {
			state.UpdatedAt = ps.UpdatedAt
		}
	}

	// 4. Return most recent events in reverse chronological order.
	start := 0
	if len(eventsCopy) > maxAuditEventsReturned {
		start = len(eventsCopy) - maxAuditEventsReturned
	}
	recent := make([]DeployEvent, 0, len(eventsCopy)-start)
	for i := len(eventsCopy) - 1; i >= start; i-- {
		recent = append(recent, eventsCopy[i])
	}
	state.Events = recent

	return state
}

func cloneWeights(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
