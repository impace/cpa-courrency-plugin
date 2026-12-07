package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestLimitedRoundRobinFiveFastAccounts(t *testing.T) {
	diagnosticsFixture(t)
	configureAccountLimits(t, "account_limits: {a: 3, b: 3, c: 3, d: 3, e: 3}\n")
	diagnosticsCommand(t, "start", "a", 200)
	counts := map[string]int{}
	for i := 0; i < 50; i++ {
		requestID := fmt.Sprintf("fast-%d", i)
		candidates := []pluginapi.SchedulerAuthCandidate{}
		for j := 0; j < 5; j++ {
			// Reordering the same pool must not reset its turn.
			candidates = append(candidates, pluginapi.SchedulerAuthCandidate{ID: string(rune('a' + (i/5+j)%5)), Priority: 9})
		}
		candidates = append(candidates, pluginapi.SchedulerAuthCandidate{ID: "lower", Priority: 0})
		response, err := priorityPick(t, requestID, candidates)
		if err != nil || !response.Handled {
			t.Fatalf("pick failed: %#v %v", response, err)
		}
		counts[response.AuthID]++
		if _, err := complete(mustJSON(map[string]string{"RequestID": requestID})); err != nil {
			t.Fatal(err)
		}
		if (i+1)%5 == 0 {
			for _, id := range []string{"a", "b", "c", "d", "e"} {
				if counts[id] != (i+1)/5 {
					t.Fatalf("fast completions or reordering biased rotation at turn %d: %v", i, counts)
				}
			}
		}
	}
	for _, event := range schedulerDiagnostics.snapshot(true).Events {
		if event.Phase != "scheduler" {
			continue
		}
		if event.Reason != "limited_round_robin" || event.RoundRobinStartRef == "" {
			t.Fatalf("missing rotation diagnostic: %#v", event)
		}
		for _, candidate := range event.Candidates {
			if candidate.RankingInFlight != nil {
				t.Fatal("round robin still reports occupancy ranking")
			}
		}
	}
}

func TestLimitedRoundRobinUnequalOccupancy(t *testing.T) {
	authority, cfg := mixedFixture(t)
	ids := []string{"a", "b", "c", "d", "e"}
	cfg.AccountLimits = accountLimits{"a": 3, "b": 3, "c": 3, "d": 3, "e": 3}
	for i, id := range ids {
		for j := 0; j < i%3; j++ {
			lease, err := authority.TryAcquire(context.Background(), accountKey("cpa", id), 3, 0, classCold)
			if err != nil {
				t.Fatal(err)
			}
			defer authority.Release(context.Background(), lease)
		}
	}
	counts := map[string]int{}
	for i := 0; i < 100; i++ {
		counts[mixedSelect(t, authority, cfg, ids...)]++
	}
	for i, id := range ids {
		usage, _ := authority.Snapshot(context.Background(), accountKey("cpa", id), 3, 0)
		if counts[id] != 20 || usage.InFlight != i%3 {
			t.Fatalf("idle account stole turns or altered held leases: counts=%v usage=%#v", counts, usage)
		}
	}
}

func TestLimitedRoundRobinFullAccountRejoins(t *testing.T) {
	authority, cfg := mixedFixture(t)
	cfg.AccountLimits = accountLimits{"a": 1, "b": 1, "c": 1}
	held, err := authority.TryAcquire(context.Background(), accountKey("cpa", "a"), 1, 0, classCold)
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Release(context.Background(), held)
	counts := map[string]int{}
	for i := 0; i < 20; i++ {
		counts[mixedSelect(t, authority, cfg, "a", "b", "c")]++
	}
	if counts["a"] != 0 || counts["b"] != 10 || counts["c"] != 10 {
		t.Fatalf("full account was not skipped fairly: %v", counts)
	}
	_ = authority.Release(context.Background(), held)
	counts = map[string]int{}
	for i := 0; i < 30; i++ {
		counts[mixedSelect(t, authority, cfg, "a", "b", "c")]++
	}
	if counts["a"] != 10 || counts["b"] != 10 || counts["c"] != 10 || len(mixedRotation.pools) != 1 {
		t.Fatalf("released account did not rejoin the existing rotation: %v", counts)
	}
}
