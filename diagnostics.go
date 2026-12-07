package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const (
	diagnosticsPath       = "/plugins/" + pluginID + "/scheduler-diagnostics"
	diagnosticsExportPath = diagnosticsPath + "/export"
	diagnosticsTTL        = 5 * time.Minute
	diagnosticsCapacity   = 256
	diagnosticsCandidates = 32
	diagnosticsPolicies   = 128
)

// This is an opt-in observation buffer, not a second scheduler or authority.
// A disabled request pays one atomic load. Enabled capture reuses the snapshots
// already obtained by ranking; it never queries host metadata, disk, or network.
var schedulerDiagnostics diagnosticRecorder

type diagnosticCandidate struct {
	AccountRef        string `json:"account_ref"`
	InputPosition     int    `json:"input_position"`
	SelectionPosition *int   `json:"selection_input_position,omitempty"`
	HostPriority      int    `json:"host_priority"`
	PriorityEligible  bool   `json:"host_priority_eligible"`
	Limit             int    `json:"limit"`
	Reserved          int    `json:"reserved"`
	InFlight          *int   `json:"observed_in_flight"`
	RankingInFlight   *int   `json:"ranking_in_flight"`
	Eligible          *bool  `json:"eligible"`
	Observation       string `json:"observation"`
	ReservationResult string `json:"reservation_result,omitempty"`
}

type diagnosticPolicy struct {
	AccountRef string `json:"account_ref"`
	Limit      int    `json:"limit"`
	Focus      bool   `json:"focus"`
}

type diagnosticEvent struct {
	Sequence             uint64                `json:"sequence"`
	At                   time.Time             `json:"at"`
	Phase                string                `json:"phase"`
	RequestRef           string                `json:"request_ref,omitempty"`
	CandidateCount       int                   `json:"candidate_count"`
	CandidatesTruncated  int                   `json:"candidates_truncated"`
	Candidates           []diagnosticCandidate `json:"candidates"`
	FocusInCandidates    *bool                 `json:"focus_in_candidates"`
	Focus                *diagnosticCandidate  `json:"focus,omitempty"`
	SelectedRef          string                `json:"selected_ref,omitempty"`
	Handled              bool                  `json:"handled"`
	Reason               string                `json:"reason"`
	ErrorCode            string                `json:"error_code,omitempty"`
	RequestClass         string                `json:"request_class,omitempty"`
	HintRef              string                `json:"hint_ref,omitempty"`
	StrictAffinity       bool                  `json:"strict_affinity"`
	RoundRobinStartRef   string                `json:"round_robin_start_ref,omitempty"`
	HighestHostPriority  *int                  `json:"highest_host_priority,omitempty"`
	SelectedHostPriority *int                  `json:"selected_host_priority,omitempty"`
	PreviousLeasePresent bool                  `json:"previous_lease_present"`
	PreviousAccountRef   string                `json:"previous_account_ref,omitempty"`
	SelectedLimit        int                   `json:"selected_limit"`
	AdmissionPath        string                `json:"admission_path,omitempty"`
	CapacityWaitMS       int64                 `json:"capacity_wait_ms,omitempty"`
	CapacityRetries      int                   `json:"capacity_retries,omitempty"`
	CapacityWaitOutcome  string                `json:"capacity_wait_outcome,omitempty"`
}

type diagnosticSnapshot struct {
	SchemaVersion   int                `json:"schema_version"`
	SchedulerPolicy string             `json:"scheduler_policy"`
	Enabled         bool               `json:"enabled"`
	StartedAt       *time.Time         `json:"started_at,omitempty"`
	ExpiresAt       *time.Time         `json:"expires_at,omitempty"`
	StoppedAt       *time.Time         `json:"stopped_at,omitempty"`
	StopReason      string             `json:"stop_reason,omitempty"`
	Capacity        int                `json:"capacity"`
	MaxCandidates   int                `json:"max_candidates_per_event"`
	TotalEvents     uint64             `json:"total_events"`
	StoredEvents    int                `json:"stored_events"`
	Overwritten     uint64             `json:"overwritten_events"`
	Focus           diagnosticPolicy   `json:"focus"`
	ConfiguredCount int                `json:"configured_count"`
	PolicyTruncated int                `json:"policy_truncated"`
	Configured      []diagnosticPolicy `json:"configured_accounts"`
	Reserved        int                `json:"warm_reserved_slots"`
	SchedulerEvents uint64             `json:"scheduler_events"`
	FocusPresent    uint64             `json:"focus_present_events"`
	FocusAbsent     uint64             `json:"focus_absent_events"`
	FocusSelected   uint64             `json:"focus_selected_events"`
	Events          []diagnosticEvent  `json:"events,omitempty"`
	Scope           string             `json:"scope"`
}

type diagnosticSession struct {
	mu     sync.Mutex
	salt   [32]byte
	status diagnosticSnapshot
	ring   []diagnosticEvent
	next   int
}

type diagnosticRecorder struct {
	active  atomic.Pointer[diagnosticSession]
	mu      sync.Mutex
	session *diagnosticSession
}

type schedulerTrace struct {
	session *diagnosticSession
	event   diagnosticEvent
}

func (s *diagnosticSession) reference(kind, id string) string {
	if id == "" {
		return ""
	}
	h := sha256.New()
	h.Write(s.salt[:])
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(id))
	return kind + "_" + hex.EncodeToString(h.Sum(nil)[:12])
}

func (d *diagnosticRecorder) start(cfg pluginConfig, focus string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session != nil {
		d.expire(d.session, time.Now())
		if d.active.Load() != nil {
			return errors.New("diagnostics_already_running")
		}
	}
	s := &diagnosticSession{ring: make([]diagnosticEvent, diagnosticsCapacity)}
	if _, err := rand.Read(s.salt[:]); err != nil {
		return errors.New("diagnostics_initialization_failed")
	}
	now := time.Now().UTC()
	expires := now.Add(diagnosticsTTL)
	s.status = diagnosticSnapshot{
		SchemaVersion: 1, SchedulerPolicy: schedulerPolicy, Enabled: true, StartedAt: &now, ExpiresAt: &expires,
		Capacity: diagnosticsCapacity, MaxCandidates: diagnosticsCandidates,
		ConfiguredCount: len(cfg.AccountLimits), Reserved: cfg.WarmReservedSlots,
		Focus: diagnosticPolicy{AccountRef: s.reference("account", focus), Limit: cfg.limitFor(focus), Focus: true},
		Scope: "single_process; scheduler candidates supplied by CPA only; unlisted occupancy is unknown; no upstream outcome or host cooldown reason",
	}
	ids := make([]string, 0, len(cfg.AccountLimits))
	for id := range cfg.AccountLimits {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// Always retain the focus policy even if a very large policy is truncated.
	s.status.Configured = append(s.status.Configured, s.status.Focus)
	for _, id := range ids {
		if id != focus && len(s.status.Configured) < diagnosticsPolicies {
			s.status.Configured = append(s.status.Configured, diagnosticPolicy{AccountRef: s.reference("account", id), Limit: cfg.limitFor(id)})
		}
	}
	s.status.PolicyTruncated = len(ids) - len(s.status.Configured)
	d.session = s
	d.active.Store(s)
	return nil
}

func (d *diagnosticRecorder) stop(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.active.Swap(nil); s != nil {
		s.mu.Lock()
		now := time.Now().UTC()
		s.status.Enabled, s.status.StoppedAt, s.status.StopReason = false, &now, reason
		s.mu.Unlock()
	}
}

func (d *diagnosticRecorder) clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.active.Swap(nil); s != nil {
		s.mu.Lock()
		s.status.Enabled = false
		s.mu.Unlock()
	}
	d.session = nil
}

func (d *diagnosticRecorder) expire(s *diagnosticSession, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status.Enabled && !now.Before(*s.status.ExpiresAt) {
		s.status.Enabled, s.status.StoppedAt, s.status.StopReason = false, s.status.ExpiresAt, "expired"
		d.active.CompareAndSwap(s, nil)
	}
}

func (d *diagnosticRecorder) begin(phase, requestID string) *schedulerTrace {
	s := d.active.Load()
	if s == nil {
		return nil
	}
	now := time.Now().UTC()
	d.expire(s, now)
	if d.active.Load() != s {
		return nil
	}
	return &schedulerTrace{session: s, event: diagnosticEvent{At: now, Phase: phase,
		RequestRef: s.reference("request", requestID), Reason: "not_completed",
		Candidates: make([]diagnosticCandidate, 0, diagnosticsCandidates)}}
}

func (t *schedulerTrace) candidates(ids []string, cfg pluginConfig) {
	if t == nil {
		return
	}
	t.candidatesEnabled(ids, cfg, nil, 0, false)
}

func (t *schedulerTrace) candidatesWithPriorities(ids []string, cfg pluginConfig, priorities map[string]int, highest int, known bool) {
	if t != nil {
		t.candidatesEnabled(ids, cfg, priorities, highest, known)
	}
}

func (t *schedulerTrace) candidatesEnabled(ids []string, cfg pluginConfig, priorities map[string]int, highest int, known bool) {
	t.event.CandidateCount = len(ids)
	if known {
		t.event.HighestHostPriority = &highest
	}
	present := false
	for i, id := range ids {
		c := diagnosticCandidate{AccountRef: t.session.reference("account", id), InputPosition: i,
			Limit: cfg.limitFor(id), Reserved: cfg.WarmReservedSlots, Observation: "not_ranked",
			HostPriority: priorities[id], PriorityEligible: !known || priorities[id] == highest}
		if !c.PriorityEligible {
			eligible := false
			c.Eligible, c.Observation = &eligible, "lower_host_priority"
		}
		if c.AccountRef == t.session.status.Focus.AccountRef {
			present = true
			copy := c
			t.event.Focus = &copy
		}
		if i < diagnosticsCandidates {
			t.event.Candidates = append(t.event.Candidates, c)
		}
	}
	t.event.FocusInCandidates = &present
	t.event.CandidatesTruncated = maxInt(0, len(ids)-len(t.event.Candidates))
}

func (t *schedulerTrace) observe(id string, position, inFlight int, known, eligible bool, note string) {
	if t == nil {
		return
	}
	t.observeEnabled(id, position, inFlight, known, eligible, note)
}

// Keep escaping pointer parameters in an enabled-only call. Passing addresses
// from ranking, or taking argument addresses before this guard, allocates even
// for a nil trace on Go's disabled path.
func (t *schedulerTrace) observeEnabled(id string, position, inFlight int, known, eligible bool, note string) {
	ref := t.session.reference("account", id)
	update := func(c *diagnosticCandidate) {
		c.SelectionPosition, c.Eligible, c.Observation = &position, &eligible, note
		ranking := 0
		if known {
			c.InFlight = &inFlight
			ranking = inFlight
		}
		c.RankingInFlight = &ranking
	}
	for i := range t.event.Candidates {
		if t.event.Candidates[i].AccountRef == ref {
			update(&t.event.Candidates[i])
		}
	}
	if t.event.Focus != nil && t.event.Focus.AccountRef == ref {
		update(t.event.Focus)
	}
}

func (t *schedulerTrace) affinity(hint string, strict, warm bool) {
	if t != nil {
		t.event.HintRef, t.event.StrictAffinity = t.session.reference("account", hint), strict
		t.event.RequestClass = "cold"
		if warm {
			t.event.RequestClass = "warm"
		}
	}
}

func (t *schedulerTrace) previousAttempt(authID string, active bool) {
	if t != nil && active {
		t.event.PreviousLeasePresent = true
		t.event.PreviousAccountRef = t.session.reference("account", authID)
	}
}

func (t *schedulerTrace) admissionAccount(limit int) {
	if t != nil {
		t.event.SelectedLimit = limit
		t.event.AdmissionPath = "pending_or_acquire"
		if limit == 0 {
			t.event.AdmissionPath = "unlisted_bypass"
		}
	}
}

func (t *schedulerTrace) admissionPath(path string) {
	if t != nil {
		t.event.AdmissionPath = path
	}
}

func (t *schedulerTrace) roundRobin(start string) {
	if t == nil {
		return
	}
	t.event.RoundRobinStartRef = t.session.reference("account", start)
	for i := range t.event.Candidates {
		t.event.Candidates[i].RankingInFlight = nil
	}
	if t.event.Focus != nil {
		t.event.Focus.RankingInFlight = nil
	}
}

func (t *schedulerTrace) reserve(id string, err error) {
	if t == nil {
		return
	}
	ref, result := t.session.reference("account", id), "acquired"
	if err != nil {
		result = diagnosticErrorCode(err)
	}
	for i := range t.event.Candidates {
		if t.event.Candidates[i].AccountRef == ref {
			t.event.Candidates[i].ReservationResult = result
		}
	}
	if t.event.Focus != nil && t.event.Focus.AccountRef == ref {
		t.event.Focus.ReservationResult = result
	}
}

func (t *schedulerTrace) decide(reason, id string, handled bool) {
	if t != nil {
		t.event.Reason, t.event.SelectedRef, t.event.Handled = reason, t.session.reference("account", id), handled
	}
}

func diagnosticErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var a *AdmissionError
	if errors.As(err, &a) {
		switch a.Code {
		case "account_concurrency_limit", "account_concurrency_identity_unavailable", "account_concurrency_identity_conflict",
			"account_concurrency_request_unavailable", "account_concurrency_state_limit", "account_concurrency_authority_unavailable",
			"invalid_request_id":
			return a.Code
		}
	}
	return "plugin_error" // Never retain arbitrary errors, URLs, or response bodies.
}

func (t *schedulerTrace) admission(err *AdmissionError) ([]byte, error) {
	if t != nil {
		t.event.Reason, t.event.ErrorCode = "admission_rejected", diagnosticErrorCode(err)
		if err == nil {
			t.event.ErrorCode = "account_concurrency_authority_unavailable"
		}
	}
	return admissionResponse(err)
}

func (t *schedulerTrace) finish(err error) {
	if t == nil {
		return
	}
	if err != nil {
		t.event.ErrorCode = diagnosticErrorCode(err)
	}
	s := t.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.status.Enabled || !time.Now().Before(*s.status.ExpiresAt) {
		return
	}
	s.status.TotalEvents++
	t.event.Sequence = s.status.TotalEvents
	if t.event.Phase == "scheduler" {
		s.status.SchedulerEvents++
		if t.event.FocusInCandidates != nil {
			if *t.event.FocusInCandidates {
				s.status.FocusPresent++
			} else {
				s.status.FocusAbsent++
			}
		}
		if t.event.SelectedRef == s.status.Focus.AccountRef {
			s.status.FocusSelected++
		}
	}
	s.ring[s.next] = t.event
	s.next = (s.next + 1) % len(s.ring)
	if s.status.StoredEvents < len(s.ring) {
		s.status.StoredEvents++
	} else {
		s.status.Overwritten++
	}
}

func (d *diagnosticRecorder) snapshot(includeEvents bool) diagnosticSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.session
	if s == nil {
		return diagnosticSnapshot{SchemaVersion: 1, SchedulerPolicy: schedulerPolicy, Capacity: diagnosticsCapacity, MaxCandidates: diagnosticsCandidates}
	}
	d.expire(s, time.Now())
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.status
	out.Configured = append([]diagnosticPolicy(nil), s.status.Configured...)
	if includeEvents {
		out.Events = make([]diagnosticEvent, 0, s.status.StoredEvents)
		start := (s.next - s.status.StoredEvents + len(s.ring)) % len(s.ring)
		for i := 0; i < s.status.StoredEvents; i++ {
			// Stored events are immutable after publication; retaining their slices
			// is safe while a later capture overwrites a different ring entry.
			out.Events = append(out.Events, s.ring[(start+i)%len(s.ring)])
		}
	}
	return out
}

func diagnosticsManagement(req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	reply := func(status int, payload any) (pluginapi.ManagementResponse, error) {
		body, err := json.Marshal(payload)
		return pluginapi.ManagementResponse{StatusCode: status, Body: body, Headers: http.Header{
			"Content-Type": {"application/json; charset=utf-8"}, "Cache-Control": {"no-store"}, "X-Content-Type-Options": {"nosniff"},
		}}, err
	}
	if req.Method == http.MethodGet {
		return reply(http.StatusOK, schedulerDiagnostics.snapshot(req.Path == diagnosticsExportPath))
	}
	if req.Method != http.MethodPost || req.Path != diagnosticsPath {
		return reply(http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
	}
	if len(req.Body) > 4096 || !strings.HasPrefix(strings.ToLower(req.Headers.Get("Content-Type")), "application/json") {
		return reply(http.StatusBadRequest, map[string]string{"error": "invalid_diagnostics_request"})
	}
	var command struct {
		Action string `json:"action"`
		Focus  string `json:"focus_auth_id"`
	}
	decoder := json.NewDecoder(bytes.NewReader(req.Body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&command); err != nil || decoder.Decode(new(any)) != io.EOF {
		return reply(http.StatusBadRequest, map[string]string{"error": "invalid_diagnostics_request"})
	}
	switch command.Action {
	case "start":
		state.gate.RLock()
		defer state.gate.RUnlock()
		state.mu.Lock()
		cfg, ready := state.cfg, !state.stopping && !state.uncertain && state.authority != nil
		state.mu.Unlock()
		focus := canonicalAuthID(command.Focus)
		if !ready || !cfg.Enabled || cfg.limitFor(focus) == 0 {
			return reply(http.StatusConflict, map[string]string{"error": "select_an_applied_limited_account"})
		}
		if err := schedulerDiagnostics.start(cfg, focus); err != nil {
			return reply(http.StatusConflict, map[string]string{"error": err.Error()})
		}
	case "stop":
		schedulerDiagnostics.stop("manual")
	case "clear":
		schedulerDiagnostics.clear()
	default:
		return reply(http.StatusBadRequest, map[string]string{"error": "invalid_diagnostics_action"})
	}
	return reply(http.StatusOK, schedulerDiagnostics.snapshot(false))
}
