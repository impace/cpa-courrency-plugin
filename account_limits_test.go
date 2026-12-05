package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func configureAccountLimits(t testing.TB, config string) {
	t.Helper()
	if err := configure(mustJSON(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte(config)})); err != nil {
		t.Fatal(err)
	}
}

func accountLimitAdmission(t testing.TB, requestID, authID string) pluginapi.RequestInterceptResponse {
	t.Helper()
	if _, err := interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: requestID})); err != nil {
		t.Fatal(err)
	}
	out, err := interceptAfter(mustJSON(testRequestInterceptRequest{RequestID: requestID, AuthID: authID}))
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	var response pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(out, &env); err != nil || !env.OK {
		t.Fatalf("admission envelope = %s, err=%v", out, err)
	}
	if err := json.Unmarshal(env.Result, &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func TestAccountLimitsConfiguration(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "max_concurrency: 2\naccount_limits:\n  ' runtime-small ': 1\n  runtime-large: 6\n")
	state.mu.Lock()
	cfg := state.cfg
	state.mu.Unlock()
	for id, want := range map[string]int{"runtime-small": 1, "runtime-large": 6, "unknown": 0, "Runtime-large": 0} {
		if got := cfg.limitFor(id); got != want {
			t.Fatalf("limitFor(%q) = %d, want %d", id, got, want)
		}
	}
	for _, invalid := range []struct{ config, message string }{
		{"account_limits: {'': 1}", "non-empty"},
		{"account_limits: {'   ': 1}", "non-empty"},
		{"account_limits: {a: 0}", "greater than zero"},
		{"account_limits: {a: -1}", "greater than zero"},
		{"account_limits: {a: text}", "must be an integer"},
		{"account_limits: {a: 1.9}", "must be an integer"},
		{"account_limits: {a: -1.9}", "must be an integer"},
		{"account_limits: {a: 1.0}", "must be an integer"},
		{"account_limits: {a: 1e1}", "must be an integer"},
		{"account_limits: {a: .nan}", "must be an integer"},
		{"account_limits: {a: .inf}", "must be an integer"},
		{"account_limits: {a: true}", "must be an integer"},
		{"account_limits: {a: '2'}", "must be an integer"},
		{"account_limits: {a: null}", "must be an integer"},
		{"account_limits: {a: 1, ' a ': 2}", "duplicate"},
		{"max_concurrency: 3\nwarm_reserved_slots: 1\naccount_limits: {a: 1}", "warm_reserved_slots"},
	} {
		err := configure(mustJSON(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte(invalid.config)}))
		if err == nil || !strings.Contains(err.Error(), invalid.message) {
			t.Fatalf("config %q: error = %v, want %q", invalid.config, err, invalid.message)
		}
		state.mu.Lock()
		got := state.cfg.limitFor("runtime-large")
		state.mu.Unlock()
		if got != 6 {
			t.Fatalf("invalid configuration replaced live limits: %d", got)
		}
	}
	configureAccountLimits(t, "max_concurrency: 3\n")
	state.mu.Lock()
	got := state.cfg.limitFor("runtime-large")
	state.mu.Unlock()
	if got != 0 {
		t.Fatalf("removed account is still limited: %d", got)
	}
	for _, field := range pluginRegistration().Metadata.ConfigFields {
		if field.Name == "account_limits" {
			t.Fatal("account_limits must be managed by the dedicated editor")
		}
	}
}

func TestAccountLimitsPreservesIntegerAliasesAndMergedLimits(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "base: &limits {a: &limit 3}\naccount_limits:\n  <<: *limits\n  b: *limit\n")
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.cfg.limitFor("a") != 3 || state.cfg.limitFor("b") != 3 {
		t.Fatalf("integer aliases or merged limits lost: %v", state.cfg.AccountLimits)
	}
}

func TestAccountLimitsRejectsFractionalAliasesAndOverflowWithoutReplacingPolicy(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "account_limits: {a: 6}\n")
	for _, config := range []string{
		"limit: &limit 1.9\naccount_limits: {a: *limit}\n",
		"limits: &limits {a: 1.9}\naccount_limits: {<<: *limits}\n",
		"account_limits: {a: 18446744073709551616}\n",
	} {
		if err := configure(mustJSON(lifecycleRequest{ConfigYAML: []byte(config)})); err == nil {
			t.Fatalf("invalid account limit accepted: %s", config)
		}
		state.mu.Lock()
		limit := state.cfg.limitFor("a")
		state.mu.Unlock()
		if limit != 6 {
			t.Fatalf("rejected configuration replaced running limit: %d", limit)
		}
	}
}

func TestAccountLimitsPostAuthAdmissionAndRelease(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "wait_timeout: 1ms\naccount_limits: {small: 1, large: 3, default: 2}\n")
	for id, limit := range map[string]int{"small": 1, "large": 3, "default": 2} {
		for i := 0; i < limit; i++ {
			if response := accountLimitAdmission(t, fmt.Sprintf("%s-%d", id, i), id); response.Terminate {
				t.Fatalf("%s request %d rejected below its limit", id, i)
			}
		}
		if response := accountLimitAdmission(t, id+"-overflow", id); !response.Terminate {
			t.Fatalf("%s exceeded its independent limit %d", id, limit)
		}
		if _, err := complete(mustJSON(pluginapi.RequestCompletion{RequestID: id + "-0", Outcome: pluginapi.RequestCompletionSucceeded})); err != nil {
			t.Fatal(err)
		}
		if response := accountLimitAdmission(t, id+"-replacement", id); response.Terminate {
			t.Fatalf("%s did not regain capacity after completion", id)
		}
	}
}

func TestAccountLimitsEmptyConfigurationDoesNotLimitOrTrackAccounts(t *testing.T) {
	for _, config := range []string{"", "account_limits: {}", "account_limits:", "account_limits: null", "max_concurrency: 3\naccount_limits: {}"} {
		t.Run(config, func(t *testing.T) {
			resetTestState()
			t.Cleanup(resetTestState)
			configureAccountLimits(t, config+"\nwait_timeout: 1ms\n")
			for _, id := range []string{"account-a", "account-b"} {
				for i := 0; i < 20; i++ {
					if response := accountLimitAdmission(t, fmt.Sprintf("%s-%d", id, i), id); response.Terminate {
						t.Fatalf("unlisted %s request %d rejected", id, i)
					}
				}
			}
			if len(state.requests) != 0 || len(state.leases) != 0 || len(state.pending) != 0 {
				t.Fatal("empty policy retained request state")
			}
		})
	}
}

func TestAccountLimitsSchedulerUsesAllIndependentCapacity(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "account_limits: {small: 1, large: 3, default: 2}\n")
	counts := make(map[string]int)
	for i := 0; i < 6; i++ {
		requestID := fmt.Sprintf("mixed-%d", i)
		raw := schedulerTestPayload(t, requestID, pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "small"}, {ID: "large"}, {ID: "default"}}})
		out, err := schedulerPick(raw)
		if err != nil {
			t.Fatalf("pick %d rejected: %v", i, err)
		}
		var env envelope
		var selected pluginapi.SchedulerPickResponse
		if err := json.Unmarshal(out, &env); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(env.Result, &selected); err != nil {
			t.Fatal(err)
		}
		counts[selected.AuthID]++
		if response := accountLimitAdmission(t, requestID, selected.AuthID); response.Terminate {
			t.Fatal("post-auth rejected its exact scheduler reservation")
		}
	}
	for id, want := range map[string]int{"small": 1, "large": 3, "default": 2} {
		if counts[id] != want {
			t.Fatalf("%s picked %d times, want %d", id, counts[id], want)
		}
	}
	raw := schedulerTestPayload(t, "mixed-overflow", pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "small"}, {ID: "large"}, {ID: "default"}}})
	if _, err := schedulerPick(raw); err == nil {
		t.Fatal("scheduler exceeded total pool capacity")
	}
}

func TestAccountLimitsStrictAffinityHonorsOverride(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "max_concurrency: 2\naccount_limits: {large: 3}\n")
	for i := 0; i < 4; i++ {
		raw := schedulerTestPayload(t, fmt.Sprintf("strict-limit-%d", i), pluginapi.SchedulerPickRequest{
			Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{"pinned_auth_id": "large"}},
			Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "large"}, {ID: "default"}},
		})
		out, err := schedulerPick(raw)
		if i < 3 {
			if err != nil || !strings.Contains(string(out), `"AuthID":"large"`) {
				t.Fatalf("strict pick %d = %s, err=%v", i, out, err)
			}
		} else if err == nil {
			t.Fatal("strict affinity exceeded its limit or switched to a different account")
		}
	}
}

func TestUnlistedAccountBypassesLimitWithoutLeasesAndKeepsAttemptIdentity(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "account_limits: {limited: 1}\nwait_timeout: 1ms\n")
	if response := accountLimitAdmission(t, "full", "limited"); response.Terminate {
		t.Fatal("configured request rejected")
	}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("unlimited-%d", i)
		raw := schedulerTestPayload(t, id, pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "limited"}, {ID: "unlisted"}}})
		out, err := schedulerPick(raw)
		if err != nil || !strings.Contains(string(out), `"AuthID":"unlisted"`) {
			t.Fatalf("mixed pick: %s, %v", out, err)
		}
		if response := afterForTest(t, id, "limited"); !response.Terminate {
			t.Fatal("stale configured callback was admitted")
		}
		if response := afterForTest(t, id, "unlisted"); response.Terminate {
			t.Fatal("unlisted account was limited")
		}
		finishForTest(t, id)
	}
	raw := schedulerTestPayload(t, "unlisted-only", pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "unlisted"}, {ID: "other-unlisted"}}})
	out, err := schedulerPick(raw)
	if err != nil || !strings.Contains(string(out), `"Handled":false`) {
		t.Fatalf("unlisted pool did not defer to CPA: %s %v", out, err)
	}
	finishForTest(t, "unlisted-only")
	state.mu.Lock()
	leases := len(state.leases)
	pending := len(state.pending)
	state.mu.Unlock()
	if leases != 1 || pending != 0 {
		t.Fatalf("unlisted accounts consumed leases: %d/%d", leases, pending)
	}
}

func TestAccountLimitsWarmReservationUsesEffectiveLimit(t *testing.T) {
	cfg := pluginConfig{MaxConcurrency: 3, WarmReservedSlots: 1, AccountLimits: map[string]int{"small": 2, "large": 5}}
	for id, limit := range cfg.AccountLimits {
		a := newLocalAuthority()
		for i := 0; i < limit-1; i++ {
			if _, _, err := chooseAndReserve(context.Background(), a, []string{id}, cfg, classCold); err != nil {
				t.Fatalf("%s cold pick %d: %v", id, i, err)
			}
		}
		if _, _, err := chooseAndReserve(context.Background(), a, []string{id}, cfg, classCold); err == nil {
			t.Fatalf("%s consumed its warm-only slot with a cold request", id)
		}
		if _, _, err := chooseAndReserve(context.Background(), a, []string{id}, cfg, classWarm); err != nil {
			t.Fatalf("%s warm pick: %v", id, err)
		}
		if _, _, err := chooseAndReserve(context.Background(), a, []string{id}, cfg, classWarm); err == nil {
			t.Fatalf("%s exceeded its hard cap", id)
		}
	}
}

func TestAccountLimitsConcurrentSchedulerHardCaps(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "account_limits: {small: 1, large: 4, default: 2}\n")
	var wg sync.WaitGroup
	var mu sync.Mutex
	counts := make(map[string]int)
	start := make(chan struct{})
	for _, id := range []string{"small", "large", "default"} {
		for i := 0; i < 24; i++ {
			raw := schedulerTestPayload(t, fmt.Sprintf("parallel-%s-%d", id, i), pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: id}}})
			wg.Add(1)
			go func(id string, raw []byte) {
				defer wg.Done()
				<-start
				_, err := schedulerPick(raw)
				if err == nil {
					mu.Lock()
					counts[id]++
					mu.Unlock()
					return
				}
				var capacity *AdmissionError
				if !errors.As(err, &capacity) || capacity.Code != "account_concurrency_limit" {
					t.Errorf("unexpected scheduler error: %v", err)
				}
			}(id, raw)
		}
	}
	close(start)
	wg.Wait()
	for id, want := range map[string]int{"small": 1, "large": 4, "default": 2} {
		if counts[id] != want {
			t.Fatalf("concurrent %s admissions = %d, want %d", id, counts[id], want)
		}
	}
}

func TestAccountLimitsManagementRowsUseRuntimeIdentity(t *testing.T) {
	resetTestState()
	oldInvoker := hostAuthInvoker
	t.Cleanup(func() { hostAuthInvoker = oldInvoker; resetTestState() })
	configureAccountLimits(t, "max_concurrency: 2\naccount_limits: {runtime-small: 1, runtime-large: 5, disk-only.json: 3, disabled: 100}\n")
	entries := []pluginapi.HostAuthFileEntry{
		{ID: "runtime-small", Name: "large.json"},
		{ID: "runtime-large", Name: "small.json"},
		{Name: "disk-only.json"},
		{ID: "default", Name: "default.json"},
		{ID: "disabled", Disabled: true},
	}
	hostAuthInvoker = func() hostAuthListCallResult {
		return hostAuthListCallResult{raw: mustJSON(envelope{OK: true, Result: mustJSON(hostAuthListResponse{Files: entries})})}
	}
	if response := accountLimitAdmission(t, "management-active", "runtime-large"); response.Terminate {
		t.Fatal("large account unexpectedly rejected")
	}
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || len(snapshot.Accounts) != 4 || snapshot.Summary.Total.Limit != 109 || snapshot.Summary.Total.InFlight != 1 {
		t.Fatalf("heterogeneous management snapshot = %#v", snapshot)
	}
	wants := map[string]int{accountKey("cpa", "runtime-small"): 1, accountKey("cpa", "runtime-large"): 5, accountKey("cpa", "disk-only.json"): 3, accountKey("cpa", "disabled"): 100}
	for _, account := range snapshot.Accounts {
		if want, ok := wants[account.Key]; !ok || account.Limit != want {
			t.Fatalf("incorrect effective limit in management row: %#v", account)
		}
		if account.Key == accountKey("cpa", "disabled") && account.Availability != "disabled" {
			t.Fatalf("disabled account must not claim availability: %#v", account)
		}
	}
}

func TestAccountLimitsReloadDoesNotResetActiveUsage(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "max_concurrency: 2\nwait_timeout: 1ms\naccount_limits: {large: 3}\n")
	for i := 0; i < 2; i++ {
		if response := accountLimitAdmission(t, fmt.Sprintf("reload-%d", i), "large"); response.Terminate {
			t.Fatal("initial request rejected")
		}
	}
	configureAccountLimits(t, "max_concurrency: 2\nwait_timeout: 1ms\naccount_limits: {large: 1}\n")
	for i := 0; i < 2; i++ {
		if response := accountLimitAdmission(t, fmt.Sprintf("reload-blocked-%d", i), "large"); !response.Terminate {
			t.Fatal("lowering the limit reset or ignored active usage")
		}
		if _, err := complete(mustJSON(pluginapi.RequestCompletion{RequestID: fmt.Sprintf("reload-%d", i), Outcome: pluginapi.RequestCompletionSucceeded})); err != nil {
			t.Fatal(err)
		}
	}
	if response := accountLimitAdmission(t, "reload-drained", "large"); response.Terminate {
		t.Fatal("drained account did not regain capacity")
	}
	if response := accountLimitAdmission(t, "reload-full", "large"); !response.Terminate {
		t.Fatal("new lower limit was not enforced")
	}
}

// Compare the whole selection/reservation/release path, including the existing
// account-key hashing and sorting, rather than a map lookup in isolation.
func BenchmarkAccountSelection(b *testing.B) {
	for _, count := range []int{8, 64} {
		for _, overrides := range []int{0, 100, 10000, -10000} {
			name := "default"
			if overrides != 0 {
				name = fmt.Sprintf("overrides_%d", overrides)
			}
			if overrides < 0 {
				name = "overrides_10000_miss"
			}
			b.Run(fmt.Sprintf("accounts_%d/%s", count, name), func(b *testing.B) {
				ids := make([]string, count)
				for i := range ids {
					ids[i] = fmt.Sprintf("account-%d", i)
				}
				a := newLocalAuthority()
				cfg := pluginConfig{MaxConcurrency: 2}
				entries, prefix := overrides, "account"
				if overrides < 0 {
					entries, prefix = -overrides, "other"
				}
				if entries > 0 {
					cfg.AccountLimits = make(map[string]int, entries)
					for i := 0; i < entries; i++ {
						cfg.AccountLimits[fmt.Sprintf("%s-%d", prefix, i)] = 2
					}
				}
				ctx := context.Background()
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_, lease, err := chooseAndReserve(ctx, a, ids, cfg, classCold)
					if err != nil {
						b.Fatal(err)
					}
					if err := a.Release(ctx, lease); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
