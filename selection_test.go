package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func mixedFixture(t *testing.T) (*localAuthority, pluginConfig) {
	t.Helper()
	mixedRotation.clear()
	t.Cleanup(mixedRotation.clear)
	cfg := defaultConfig()
	cfg.AccountLimits = accountLimits{"limited": 5, "other-limited": 2}
	return newLocalAuthority(), cfg
}

func mixedSelect(t *testing.T, authority Authority, cfg pluginConfig, ids ...string) string {
	t.Helper()
	id, lease, err := chooseAndReserve(context.Background(), authority, ids, cfg, classCold)
	if err != nil {
		t.Fatal(err)
	}
	if lease.Token != "" {
		if err := authority.Release(context.Background(), lease); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestMixedRoundRobinSharesIdleCandidates(t *testing.T) {
	authority, cfg := mixedFixture(t)
	counts := map[string]int{}
	for i := 0; i < 128; i++ {
		counts[mixedSelect(t, authority, cfg, "unlimited", "limited")]++
	}
	if counts["limited"] != 64 || counts["unlimited"] != 64 {
		t.Fatalf("fixed candidate order still starves an idle account: %v", counts)
	}
}

func TestMixedRoundRobinIncludesBusyButUnderLimitAccount(t *testing.T) {
	authority, cfg := mixedFixture(t)
	held, err := authority.TryAcquire(context.Background(), accountKey("cpa", "limited"), 5, 0, classCold)
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Release(context.Background(), held)
	counts := map[string]int{}
	for i := 0; i < 128; i++ {
		counts[mixedSelect(t, authority, cfg, "unlimited", "limited")]++
	}
	if counts["limited"] != 64 || counts["unlimited"] != 64 {
		t.Fatalf("1/5 occupancy lost fair turns to untracked occupancy: %v", counts)
	}
	usage, _ := authority.Snapshot(context.Background(), held.Key, 5, 0)
	if usage.InFlight != 1 {
		t.Fatalf("rotation leaked or released someone else's slot: %#v", usage)
	}
}

func TestMixedRoundRobinIndependentPoolsAndReorderedCandidates(t *testing.T) {
	authority, cfg := mixedFixture(t)
	a, b := map[string]int{}, map[string]int{}
	for i := 0; i < 128; i++ {
		first := []string{"unlimited-a", "limited"}
		second := []string{"unlimited-b", "other-limited"}
		if i%2 == 1 {
			first[0], first[1] = first[1], first[0]
		}
		if i%3 == 0 {
			second[0], second[1] = second[1], second[0]
		}
		a[mixedSelect(t, authority, cfg, first...)]++
		b[mixedSelect(t, authority, cfg, second...)]++
	}
	if a["limited"] != 64 || b["other-limited"] != 64 || len(mixedRotation.pools) != 2 {
		t.Fatalf("pool interference or host ordering bias: %v %v pools=%d", a, b, len(mixedRotation.pools))
	}
}

func TestMixedRoundRobinThreeCandidatePermutations(t *testing.T) {
	authority, cfg := mixedFixture(t)
	permutations := [][]string{
		{"unlimited", "limited", "other-limited"}, {"other-limited", "unlimited", "limited"},
		{"other-limited", "limited", "unlimited"}, {"limited", "other-limited", "unlimited"},
		{"limited", "unlimited", "other-limited"}, {"unlimited", "other-limited", "limited"},
	}
	counts := map[string]int{}
	for i := 0; i < 360; i++ {
		counts[mixedSelect(t, authority, cfg, permutations[i%len(permutations)]...)]++
	}
	for _, id := range permutations[0] {
		if counts[id] != 120 {
			t.Fatalf("candidate permutations changed fair turns: %v", counts)
		}
	}
	if len(mixedRotation.pools) != 1 {
		t.Fatal("permutations must share a cursor")
	}
}

func TestMixedRoundRobinSkipsFullAndReturnsAfterRelease(t *testing.T) {
	authority, cfg := mixedFixture(t)
	held := []Lease{}
	for i := 0; i < 5; i++ {
		lease, err := authority.TryAcquire(context.Background(), accountKey("cpa", "limited"), 5, 0, classCold)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, lease)
	}
	defer func() {
		for _, lease := range held {
			_ = authority.Release(context.Background(), lease)
		}
	}()
	for i := 0; i < 12; i++ {
		if selected := mixedSelect(t, authority, cfg, "unlimited", "limited"); selected != "unlimited" {
			t.Fatal("full account was selected")
		}
	}
	_ = authority.Release(context.Background(), held[0])
	if selected := mixedSelect(t, authority, cfg, "unlimited", "limited"); selected != "limited" {
		t.Fatal("released account did not regain a turn")
	}
}

type mixedCapacityRace struct {
	*localAuthority
	attempts int
}

func (a *mixedCapacityRace) TryAcquire(context.Context, string, int, int, requestClass) (Lease, error) {
	a.attempts++
	return Lease{}, capacityAdmissionError()
}

func TestMixedRoundRobinCapacityRaceFallsThrough(t *testing.T) {
	base, cfg := mixedFixture(t)
	authority := &mixedCapacityRace{localAuthority: base}
	id, lease, err := chooseAndReserve(context.Background(), authority, []string{"limited", "unlimited"}, cfg, classCold)
	if err != nil || id != "unlimited" || lease.Token != "" || authority.attempts != 1 {
		t.Fatalf("stale capacity did not fail over: id=%s lease=%#v err=%v attempts=%d", id, lease, err, authority.attempts)
	}
}

func TestMixedRoundRobinConcurrentHardCap(t *testing.T) {
	authority, cfg := mixedFixture(t)
	var workers sync.WaitGroup
	var mu sync.Mutex
	counts, leases := map[string]int{}, []Lease{}
	for i := 0; i < 128; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			id, lease, err := chooseAndReserve(context.Background(), authority, []string{"unlimited", "limited"}, cfg, classCold)
			if err != nil {
				t.Errorf("mixed selection failed: %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			counts[id]++
			if lease.Token != "" {
				leases = append(leases, lease)
			}
		}()
	}
	workers.Wait()
	if counts["limited"] != 5 || counts["unlimited"] != 123 || len(leases) != 5 {
		t.Fatalf("hard cap/work conservation failed: %v leases=%d", counts, len(leases))
	}
	for _, lease := range leases {
		_ = authority.Release(context.Background(), lease)
	}
	if len(authority.active) != 0 || len(authority.usage) != 0 {
		t.Fatal("mixed rotation left leases or started counting unlisted accounts")
	}
}

func TestMixedRoundRobinCursorMemoryBound(t *testing.T) {
	var rotation mixedPoolRotation
	for i := 0; i < maxMixedPoolCursors+20; i++ {
		rotation.next([]string{"limited", fmt.Sprintf("unlimited-%d", i)}, []candidateScore{{index: 0}, {index: 1}})
	}
	if len(rotation.pools) != maxMixedPoolCursors || rotation.lru.Len() != maxMixedPoolCursors {
		t.Fatal("cursor history is not bounded")
	}
	rotation.clear()
	if len(rotation.pools) != 0 || rotation.lru.Len() != 0 {
		t.Fatal("cursor history survived clear")
	}
}

func TestMixedSchedulerStrictAffinityStillPinned(t *testing.T) {
	diagnosticsFixture(t)
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("mixed-pinned-%d", i)
		_, _ = interceptBefore(mustJSON(map[string]string{"RequestID": id}))
		raw, err := schedulerPick(mustJSON(map[string]any{
			"Options": map[string]any{"Headers": map[string][]string{reservationRequestHeader: {id}},
				"Metadata": map[string]string{"pinned_auth_id": "limited"}},
			"Candidates": []map[string]string{{"ID": "unlimited"}, {"ID": "limited"}},
		}))
		if err != nil {
			t.Fatal(err)
		}
		var response struct {
			Result pluginapi.SchedulerPickResponse
		}
		if err := json.Unmarshal(raw, &response); err != nil || response.Result.AuthID != "limited" {
			t.Fatalf("strict affinity was rotated: %s err=%v", raw, err)
		}
		_, _ = complete(mustJSON(map[string]string{"RequestID": id}))
	}
}

func TestMixedSchedulerDiagnosticsRetainedAndCursorReloaded(t *testing.T) {
	diagnosticsFixture(t)
	diagnosticsCommand(t, "start", "limited", 200)
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("diagnostic-turn-%d", i)
		if _, err := diagnosticPick(t, id, "unlimited", "limited"); err != nil {
			t.Fatal(err)
		}
		_, _ = complete(mustJSON(map[string]string{"RequestID": id}))
	}
	status := schedulerDiagnostics.snapshot(true)
	if status.SchedulerPolicy != schedulerPolicy || status.FocusSelected != 4 || len(status.Events) != 8 {
		t.Fatalf("diagnostic functionality lost: %#v", status)
	}
	for _, event := range status.Events {
		if event.Reason != "mixed_round_robin" || event.RoundRobinStartRef == "" ||
			event.Focus.RankingInFlight != nil || event.Candidates[0].RankingInFlight != nil {
			t.Fatal("diagnostic still claims mixed pools rank untracked occupancy")
		}
	}
	configureAccountLimits(t, "account_limits: {limited: 5}\n")
	if len(mixedRotation.pools) != 0 || schedulerDiagnostics.snapshot(false).Enabled {
		t.Fatal("reload failed to reset rotation or stop the capture")
	}
}

func priorityPick(t *testing.T, requestID string, candidates []pluginapi.SchedulerAuthCandidate) (pluginapi.SchedulerPickResponse, error) {
	t.Helper()
	if _, err := interceptBefore(mustJSON(map[string]string{"RequestID": requestID})); err != nil {
		t.Fatal(err)
	}
	raw, err := schedulerPick(mustJSON(pluginapi.SchedulerPickRequest{
		Options:    pluginapi.SchedulerOptions{Headers: map[string][]string{reservationRequestHeader: {requestID}}},
		Candidates: candidates,
	}))
	if err != nil {
		return pluginapi.SchedulerPickResponse{}, err
	}
	var response struct {
		Result pluginapi.SchedulerPickResponse
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	return response.Result, nil
}

func TestHostPriorityLimitsMixedRotationToHighestTier(t *testing.T) {
	diagnosticsFixture(t)
	diagnosticsCommand(t, "start", "limited", 200)
	counts := map[string]int{}
	for i := 0; i < 64; i++ {
		id := fmt.Sprintf("priority-rotation-%d", i)
		response, err := priorityPick(t, id, []pluginapi.SchedulerAuthCandidate{
			{ID: "low-priority", Priority: 1},
			{ID: "limited", Priority: 100},
			{ID: "unlimited", Priority: 100},
		})
		if err != nil {
			t.Fatal(err)
		}
		counts[response.AuthID]++
		_, _ = complete(mustJSON(map[string]string{"RequestID": id}))
	}
	if counts["limited"] != 32 || counts["unlimited"] != 32 || counts["low-priority"] != 0 {
		t.Fatalf("rotation violated priority or fairness: %v", counts)
	}
	status := schedulerDiagnostics.snapshot(true)
	for _, event := range status.Events {
		if event.HighestHostPriority == nil || *event.HighestHostPriority != 100 ||
			event.Focus.HostPriority != 100 || !event.Focus.PriorityEligible ||
			event.Focus.InputPosition != 1 || event.Focus.SelectionPosition == nil || *event.Focus.SelectionPosition != 0 {
			t.Fatalf("missing priority/order evidence: %#v", event)
		}
		lower := event.Candidates[0]
		if lower.PriorityEligible || lower.Eligible == nil || *lower.Eligible || lower.Observation != "lower_host_priority" {
			t.Fatal("low host priority was represented as eligible")
		}
	}
}

func TestHostHigherUnlistedPriorityDelegatesToCPA(t *testing.T) {
	diagnosticsFixture(t)
	diagnosticsCommand(t, "start", "limited", 200)
	response, err := priorityPick(t, "higher-unlimited", []pluginapi.SchedulerAuthCandidate{
		{ID: "limited", Priority: 1}, {ID: "unlimited", Priority: 100},
	})
	if err != nil || response.Handled || response.AuthID != "" {
		t.Fatalf("plugin bypassed the native higher tier: %#v %v", response, err)
	}
	event := schedulerDiagnostics.snapshot(true).Events[0]
	if event.FocusInCandidates == nil || !*event.FocusInCandidates || event.Focus.PriorityEligible ||
		event.Focus.Eligible == nil || *event.Focus.Eligible || event.Focus.InFlight != nil {
		t.Fatal("diagnostic confused present-but-lower-priority with missing/full")
	}
	_, _ = interceptAfter(mustJSON(map[string]any{"RequestID": "higher-unlimited", "Metadata": map[string]string{"selected_auth_id": "unlimited"}}))
	events := schedulerDiagnostics.snapshot(true).Events
	last := events[len(events)-1]
	if last.AdmissionPath != "unlisted_bypass" || last.SelectedLimit != 0 {
		t.Fatal("unlisted admission is not identifiable")
	}
	_, _ = complete(mustJSON(map[string]string{"RequestID": "higher-unlimited"}))
}

func TestHostPriorityDoesNotSilentlyDowngradeWhenFull(t *testing.T) {
	diagnosticsFixture(t)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("priority-held-%d", i)
		if _, err := priorityPick(t, id, []pluginapi.SchedulerAuthCandidate{{ID: "limited", Priority: 100}}); err != nil {
			t.Fatal(err)
		}
		defer complete(mustJSON(map[string]string{"RequestID": id}))
	}
	response, err := priorityPick(t, "priority-overflow", []pluginapi.SchedulerAuthCandidate{
		{ID: "unlimited", Priority: 0}, {ID: "limited", Priority: 100},
	})
	if diagnosticErrorCode(err) != "account_concurrency_limit" || response.AuthID != "" {
		t.Fatalf("full higher tier silently selected a lower account: %#v %v", response, err)
	}
	_, _ = complete(mustJSON(map[string]string{"RequestID": "priority-overflow"}))
}

func TestHostNegativePrioritiesAreComparedCorrectly(t *testing.T) {
	diagnosticsFixture(t)
	counts := map[string]int{}
	for i := 0; i < 32; i++ {
		id := fmt.Sprintf("negative-priority-%d", i)
		response, err := priorityPick(t, id, []pluginapi.SchedulerAuthCandidate{
			{ID: "lower", Priority: -20}, {ID: "unlimited", Priority: -5}, {ID: "limited", Priority: -5},
		})
		if err != nil {
			t.Fatal(err)
		}
		counts[response.AuthID]++
		_, _ = complete(mustJSON(map[string]string{"RequestID": id}))
	}
	if counts["limited"] != 16 || counts["unlimited"] != 16 || counts["lower"] != 0 {
		t.Fatalf("negative priorities lost their tier: %v", counts)
	}
}

func TestAdmissionDiagnosticsExposeAcquisitionAndRetryPaths(t *testing.T) {
	diagnosticsFixture(t)
	diagnosticsCommand(t, "start", "limited", 200)
	const id = "admission-paths"
	_, _ = interceptBefore(mustJSON(map[string]string{"RequestID": id}))
	after := mustJSON(map[string]any{"RequestID": id, "Metadata": map[string]string{"selected_auth_id": "limited"}})
	_, _ = interceptAfter(after)
	events := schedulerDiagnostics.snapshot(true).Events
	if events[len(events)-1].AdmissionPath != "direct_acquire" || events[len(events)-1].SelectedLimit != 5 {
		t.Fatal("direct admission metadata missing")
	}
	_, _ = interceptAfter(after)
	events = schedulerDiagnostics.snapshot(true).Events
	if events[len(events)-1].AdmissionPath != "already_bound" {
		t.Fatal("duplicate callback metadata missing")
	}
	if _, err := diagnosticPick(t, id, "limited"); err != nil {
		t.Fatal(err)
	}
	events = schedulerDiagnostics.snapshot(true).Events
	if !events[len(events)-1].PreviousLeasePresent || events[len(events)-1].PreviousAccountRef == "" {
		t.Fatal("retry release metadata missing")
	}
	_, _ = interceptAfter(after)
	events = schedulerDiagnostics.snapshot(true).Events
	if events[len(events)-1].AdmissionPath != "reservation_handoff" {
		t.Fatal("reservation handoff metadata missing")
	}
	_, _ = complete(mustJSON(map[string]string{"RequestID": id}))
}

func BenchmarkMixedAccountSelection(b *testing.B) {
	for _, size := range []int{2, 8, 64} {
		b.Run(fmt.Sprintf("candidates=%d", size), func(b *testing.B) {
			mixedRotation.clear()
			authority := newLocalAuthority()
			cfg := defaultConfig()
			cfg.AccountLimits = accountLimits{}
			ids := make([]string, size)
			for i := range ids {
				ids[i] = fmt.Sprintf("account-%d", i)
				if i > 0 {
					cfg.AccountLimits[ids[i]] = 5
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, lease, err := chooseAndReserve(context.Background(), authority, ids, cfg, classCold)
				if err != nil {
					b.Fatal(err)
				}
				if lease.Token != "" {
					_ = authority.Release(context.Background(), lease)
				}
			}
		})
	}
}
