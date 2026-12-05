package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func diagnosticsFixture(t *testing.T) {
	t.Helper()
	resetTestState()
	schedulerDiagnostics.clear()
	t.Cleanup(func() { schedulerDiagnostics.clear(); resetTestState() })
	configureAccountLimits(t, "account_limits: {limited: 5}\nwarm_reserved_slots: 0\nwait_timeout: 1ms\n")
}

func diagnosticsCommand(t *testing.T, action, focus string, want int) diagnosticSnapshot {
	t.Helper()
	response, err := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{
		Method: http.MethodPost, Path: "/v0/management" + diagnosticsPath,
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    mustJSON(map[string]string{"action": action, "focus_auth_id": focus}),
	})
	if err != nil || response.StatusCode != want {
		t.Fatalf("diagnostics action %s: status=%d err=%v body=%s", action, response.StatusCode, err, response.Body)
	}
	var snapshot diagnosticSnapshot
	if want == http.StatusOK {
		if err := json.Unmarshal(response.Body, &snapshot); err != nil {
			t.Fatal(err)
		}
	}
	return snapshot
}

func diagnosticPick(t *testing.T, requestID string, ids ...string) (pluginapi.SchedulerPickResponse, error) {
	t.Helper()
	if _, err := interceptBefore(mustJSON(map[string]any{"RequestID": requestID})); err != nil {
		t.Fatal(err)
	}
	candidates := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		candidates = append(candidates, map[string]string{"ID": id})
	}
	raw, err := schedulerPick(mustJSON(map[string]any{
		"Options":    map[string]any{"Headers": http.Header{reservationRequestHeader: {requestID}}},
		"Candidates": candidates,
	}))
	if err != nil {
		return pluginapi.SchedulerPickResponse{}, err
	}
	var envelope struct {
		Result pluginapi.SchedulerPickResponse
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Result, nil
}

func TestDiagnosticsDisabledHasZeroCaptureAllocations(t *testing.T) {
	var recorder diagnosticRecorder
	cfg := defaultConfig()
	ids := []string{"limited", "unlimited"}
	if allocations := testing.AllocsPerRun(1000, func() {
		trace := recorder.begin("scheduler", "synthetic-request")
		if trace != nil {
			t.Fatal("default must be disabled")
		}
		trace.candidates(ids, cfg)
		trace.observe("limited", 0, 1, true, true, "below_capacity")
		trace.observe("unlimited", 1, 0, false, true, "unlisted_not_counted")
		trace.decide("occupancy_ranking", "unlimited", true)
		trace.finish(nil)
	}); allocations != 0 {
		t.Fatalf("disabled capture allocates: %v", allocations)
	}
	if snapshot := recorder.snapshot(true); snapshot.Enabled || snapshot.StoredEvents != 0 {
		t.Fatalf("unexpected disabled state: %#v", snapshot)
	}
}

func TestDiagnosticsReportsMixedRankingAndKeepsFiveSlotCap(t *testing.T) {
	diagnosticsFixture(t)
	diagnosticsCommand(t, "start", "limited", http.StatusOK)
	defer func() {
		for _, id := range []string{"hold", "mixed", "capacity-0", "capacity-1", "capacity-2", "capacity-3", "overflow", "post-overflow"} {
			_, _ = complete(mustJSON(map[string]string{"RequestID": id}))
		}
	}()
	first, err := diagnosticPick(t, "hold", "limited")
	if err != nil || first.AuthID != "limited" {
		t.Fatalf("first selection: %#v %v", first, err)
	}
	selected, err := diagnosticPick(t, "mixed", "unlimited", "limited")
	if err != nil || selected.AuthID != "unlimited" {
		t.Fatalf("observation changed existing mixed selection: %#v %v", selected, err)
	}
	snapshot := schedulerDiagnostics.snapshot(true)
	event := snapshot.Events[len(snapshot.Events)-1]
	if event.Focus == nil || event.Focus.InFlight == nil || *event.Focus.InFlight != 1 ||
		event.Focus.Eligible == nil || !*event.Focus.Eligible || event.Focus.Limit != 5 || event.SelectedRef == snapshot.Focus.AccountRef {
		t.Fatalf("missing under-capacity focus evidence: %#v", event)
	}
	unlimited := event.Candidates[0]
	if unlimited.InFlight != nil || unlimited.RankingInFlight != nil || unlimited.Observation != "unlisted_not_counted" ||
		event.Reason != "mixed_round_robin" || event.RoundRobinStartRef != event.SelectedRef || snapshot.SchedulerPolicy != schedulerPolicy {
		t.Fatalf("unknown occupancy was misrepresented: %#v", unlimited)
	}
	for i := 0; i < 4; i++ {
		if _, err := diagnosticPick(t, fmt.Sprintf("capacity-%d", i), "limited"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := diagnosticPick(t, "overflow", "limited"); diagnosticErrorCode(err) != "account_concurrency_limit" {
		t.Fatalf("sixth slot was not rejected: %v", err)
	}
	snapshot = schedulerDiagnostics.snapshot(true)
	event = snapshot.Events[len(snapshot.Events)-1]
	if event.ErrorCode != "account_concurrency_limit" || event.Focus.InFlight == nil ||
		*event.Focus.InFlight != 5 || event.Focus.Eligible == nil || *event.Focus.Eligible {
		t.Fatalf("capacity rejection not observed: %#v", event)
	}
	_, _ = interceptBefore(mustJSON(map[string]string{"RequestID": "post-overflow"}))
	_, _ = interceptAfter(mustJSON(map[string]any{"RequestID": "post-overflow", "Metadata": map[string]string{"selected_auth_id": "limited"}}))
	snapshot = schedulerDiagnostics.snapshot(true)
	event = snapshot.Events[len(snapshot.Events)-1]
	if event.Phase != "post_auth" || event.Reason != "admission_rejected" || event.ErrorCode != "account_concurrency_limit" {
		t.Fatalf("post-auth rejection not captured: %#v", event)
	}
}

func TestDiagnosticsDistinguishesAbsentFocusAndHostChoice(t *testing.T) {
	diagnosticsFixture(t)
	diagnosticsCommand(t, "start", "limited", http.StatusOK)
	response, err := diagnosticPick(t, "host-choice", "unlimited")
	if err != nil || response.Handled {
		t.Fatalf("host choice changed: %#v %v", response, err)
	}
	_, _ = interceptAfter(mustJSON(map[string]any{"RequestID": "host-choice", "Metadata": map[string]string{"selected_auth_id": "unlimited"}}))
	_, _ = complete(mustJSON(map[string]string{"RequestID": "host-choice"}))
	snapshot := schedulerDiagnostics.snapshot(true)
	if snapshot.FocusAbsent != 1 || snapshot.FocusPresent != 0 || snapshot.FocusSelected != 0 || len(snapshot.Events) != 2 {
		t.Fatalf("incorrect totals: %#v", snapshot)
	}
	if snapshot.Events[0].FocusInCandidates == nil || *snapshot.Events[0].FocusInCandidates ||
		snapshot.Events[0].Reason != "no_limited_candidate_host_selects" || snapshot.Events[0].SelectedRef != "" {
		t.Fatal("scheduler must not claim to know the host-selected account")
	}
	if snapshot.Events[1].Phase != "post_auth" || snapshot.Events[1].SelectedRef == "" || snapshot.Events[1].Reason != "admitted" {
		t.Fatal("actual host admission was not recorded")
	}
}

func TestDiagnosticsBoundsAnonymizationStopClearAndExpiration(t *testing.T) {
	var recorder diagnosticRecorder
	focus := "sk-synthetic-focus-secret"
	cfg := defaultConfig()
	cfg.AccountLimits = accountLimits{focus: 5}
	if err := recorder.start(cfg, focus); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, diagnosticsCandidates+12)
	for i := range ids {
		ids[i] = fmt.Sprintf("sk-synthetic-other-secret-%d", i)
	}
	ids[len(ids)-1] = focus
	for i := 0; i < diagnosticsCapacity+7; i++ {
		trace := recorder.begin("scheduler", "Bearer synthetic-request-secret")
		trace.candidates(ids, cfg)
		trace.observe(focus, len(ids)-1, 1, true, true, "below_capacity")
		trace.decide("occupancy_ranking", ids[0], true)
		trace.finish(errors.New("https://secret.invalid/?key=synthetic-error-secret"))
	}
	snapshot := recorder.snapshot(true)
	if snapshot.StoredEvents != diagnosticsCapacity || snapshot.Overwritten != 7 || len(snapshot.Events) != diagnosticsCapacity ||
		snapshot.Events[0].Sequence != 8 || snapshot.FocusPresent != diagnosticsCapacity+7 {
		t.Fatalf("ring/counters not bounded: %#v", snapshot)
	}
	last := snapshot.Events[len(snapshot.Events)-1]
	if len(last.Candidates) != diagnosticsCandidates || last.Focus == nil || *last.Focus.InFlight != 1 || last.CandidatesTruncated != 12 {
		t.Fatal("truncation lost focus or failed to bound candidates")
	}
	raw := string(mustJSON(snapshot))
	for _, secret := range []string{focus, "sk-synthetic-other", "Bearer", "synthetic-request-secret", "synthetic-error-secret", "secret.invalid"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("diagnostic export retained sensitive input: %s", secret)
		}
	}
	late := recorder.begin("scheduler", "late")
	recorder.stop("manual")
	late.finish(nil)
	if recorder.begin("scheduler", "after-stop") != nil || recorder.snapshot(true).TotalEvents != diagnosticsCapacity+7 {
		t.Fatal("stopped session accepted a late record")
	}
	oldRef := snapshot.Focus.AccountRef
	recorder.clear()
	if recorder.snapshot(true).StoredEvents != 0 {
		t.Fatal("clear retained export data")
	}
	if err := recorder.start(cfg, focus); err != nil {
		t.Fatal(err)
	}
	if recorder.snapshot(false).Focus.AccountRef == oldRef {
		t.Fatal("new session reused the previous anonymous identity")
	}
	s := recorder.active.Load()
	s.mu.Lock()
	past := time.Now().Add(-time.Second)
	s.status.ExpiresAt = &past
	s.mu.Unlock()
	if recorder.begin("scheduler", "expired") != nil || recorder.snapshot(false).Enabled || recorder.snapshot(false).StopReason != "expired" {
		t.Fatal("expired capture was not stopped")
	}
}

func TestDiagnosticsManagementValidationAndReloadBoundary(t *testing.T) {
	diagnosticsFixture(t)
	diagnosticsCommand(t, "start", "not-listed", http.StatusConflict)
	diagnosticsCommand(t, "start", "limited", http.StatusOK)
	diagnosticsCommand(t, "start", "limited", http.StatusConflict)
	for _, request := range []pluginapi.ManagementRequest{
		{Method: http.MethodPost, Path: diagnosticsPath, Body: []byte("{}")},
		{Method: http.MethodPost, Path: diagnosticsPath, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte("{\"action\":\"stop\"} {}")},
		{Method: http.MethodPost, Path: diagnosticsPath, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte("{\"action\":\"stop\",\"unexpected\":1}")},
	} {
		response, err := diagnosticsManagement(request)
		if err != nil || response.StatusCode != http.StatusBadRequest {
			t.Fatalf("unsafe command accepted: %#v %v", response, err)
		}
	}
	for _, prefix := range []string{"", "/v0/management", "/v8/management"} {
		for _, path := range []string{diagnosticsPath, diagnosticsExportPath} {
			response, err := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{Method: http.MethodGet, Path: prefix + path})
			if err != nil || response.StatusCode != http.StatusOK || response.Headers.Get("Cache-Control") != "no-store" {
				t.Fatalf("diagnostic route failed: %#v %v", response, err)
			}
		}
	}
	if err := configure(mustJSON(lifecycleRequest{ConfigYAML: []byte("account_limits: {limited: 0}\n")})); err == nil {
		t.Fatal("invalid reload accepted")
	}
	if !schedulerDiagnostics.snapshot(false).Enabled {
		t.Fatal("failed reload stopped a valid capture")
	}
	configureAccountLimits(t, "account_limits: {limited: 3}\n")
	snapshot := schedulerDiagnostics.snapshot(false)
	if snapshot.Enabled || snapshot.StopReason != "configuration_changed" || snapshot.Focus.Limit != 5 {
		t.Fatalf("reload mixed policies: %#v", snapshot)
	}
}

func TestDiagnosticsConcurrentControlsAndCapture(t *testing.T) {
	var recorder diagnosticRecorder
	cfg := defaultConfig()
	cfg.AccountLimits = accountLimits{"limited": 5}
	if err := recorder.start(cfg, "limited"); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := 0; j < 100; j++ {
				trace := recorder.begin("scheduler", "concurrent")
				trace.candidates([]string{"limited", "unlimited"}, cfg)
				trace.observe("limited", 0, 1, true, true, "below_capacity")
				trace.decide("occupancy_ranking", "unlimited", true)
				trace.finish(nil)
				_ = recorder.snapshot(true)
			}
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for i := 0; i < 20; i++ {
			recorder.stop("manual")
			recorder.clear()
			_ = recorder.start(cfg, "limited")
		}
	}()
	workers.Wait()
	recorder.clear()
}

func BenchmarkDiagnosticsCapture(b *testing.B) {
	cfg := defaultConfig()
	cfg.AccountLimits = accountLimits{"limited": 5}
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprintf("enabled=%v", enabled), func(b *testing.B) {
			var recorder diagnosticRecorder
			if enabled {
				if err := recorder.start(cfg, "limited"); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				trace := recorder.begin("scheduler", "benchmark")
				trace.candidates([]string{"limited", "unlimited"}, cfg)
				trace.observe("limited", 0, 1, true, true, "below_capacity")
				trace.observe("unlimited", 1, 0, false, true, "unlisted_not_counted")
				trace.decide("occupancy_ranking", "unlimited", true)
				trace.finish(nil)
			}
		})
	}
}
