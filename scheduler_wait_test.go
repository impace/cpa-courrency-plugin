package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// Signal after an actual full observation, so release happens during admission
// rather than relying on sleep to guess when a goroutine has started.
type capacityObservedAuthority struct {
	*localAuthority
	full chan struct{}
	once sync.Once
}

func (a *capacityObservedAuthority) Snapshot(ctx context.Context, key string, limit, reserved int) (Usage, error) {
	u, err := a.localAuthority.Snapshot(ctx, key, limit, reserved)
	if err == nil && u.InFlight >= limit {
		a.once.Do(func() { close(a.full) })
	}
	return u, err
}

func (a *capacityObservedAuthority) TryAcquire(ctx context.Context, key string, limit, reserved int, class requestClass) (Lease, error) {
	lease, err := a.localAuthority.TryAcquire(ctx, key, limit, reserved, class)
	if isCapacityError(err) {
		a.once.Do(func() { close(a.full) })
	}
	return lease, err
}

func TestSchedulerWaitUsesReleasedCapacity(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(fmt.Sprint(pinned), func(t *testing.T) {
			diagnosticsFixture(t)
			configureAccountLimits(t, "account_limits: {a: 1, b: 1}\nwait_timeout: 500ms\n")
			diagnosticsCommand(t, "start", "a", 200)
			if _, err := diagnosticPick(t, "holder", "a"); err != nil {
				t.Fatal(err)
			}
			a := &capacityObservedAuthority{localAuthority: localAuthorityShared, full: make(chan struct{})}
			state.mu.Lock()
			state.authority = a
			state.mu.Unlock()
			_, _ = interceptBefore(mustJSON(map[string]string{"RequestID": "waiter"}))
			metadata := map[string]any{}
			candidates := []pluginapi.SchedulerAuthCandidate{{ID: "a"}}
			if pinned {
				metadata["pinned_auth_id"] = "a"
				candidates = append(candidates, pluginapi.SchedulerAuthCandidate{ID: "b"})
			}
			released := make(chan error, 1)
			go func() {
				select {
				case <-a.full:
					_, err := complete(mustJSON(map[string]string{"RequestID": "holder"}))
					released <- err
				case <-time.After(time.Second):
					released <- errors.New("no capacity observation")
				}
			}()
			_, err := schedulerPick(mustJSON(pluginapi.SchedulerPickRequest{
				Options:    pluginapi.SchedulerOptions{Headers: map[string][]string{reservationRequestHeader: {"waiter"}}, Metadata: metadata},
				Candidates: candidates,
			}))
			if releaseErr := <-released; releaseErr != nil {
				t.Fatal(releaseErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			events := schedulerDiagnostics.snapshot(true).Events
			last := events[len(events)-1]
			if last.CapacityWaitOutcome != "acquired" || last.CapacityRetries < 1 || last.SelectedRef != last.Focus.AccountRef {
				t.Fatalf("wait did not acquire the correct account: %#v", last)
			}
			_, _ = complete(mustJSON(map[string]string{"RequestID": "waiter"}))
			if len(a.active) != 0 || len(schedulerWaiters) != 0 {
				t.Fatal("admission leaked slots or waiters")
			}
		})
	}
}

func TestSchedulerWaitTimeoutDoesNotPoisonAuthority(t *testing.T) {
	diagnosticsFixture(t)
	configureAccountLimits(t, "account_limits: {a: 1}\nwait_timeout: 20ms\n")
	diagnosticsCommand(t, "start", "a", 200)
	_, _ = diagnosticPick(t, "held", "a")
	started := time.Now()
	_, err := diagnosticPick(t, "overflow", "a")
	elapsed := time.Since(started)
	if !isCapacityError(err) || elapsed < 15*time.Millisecond || elapsed > time.Second {
		t.Fatalf("unbounded or immediate rejection: %v %s", err, elapsed)
	}
	events := schedulerDiagnostics.snapshot(true).Events
	if events[len(events)-1].CapacityWaitOutcome != "timeout" || state.uncertain {
		t.Fatal("timeout lost diagnostic or poisoned the authority")
	}
	_, _ = complete(mustJSON(map[string]string{"RequestID": "held"}))
	if _, err := diagnosticPick(t, "recovered", "a"); err != nil {
		t.Fatal(err)
	}
	_, _ = complete(mustJSON(map[string]string{"RequestID": "recovered"}))
	_, _ = complete(mustJSON(map[string]string{"RequestID": "overflow"}))
}

func TestSchedulerWaitBoundsAndErrors(t *testing.T) {
	for i := 0; i < maxSchedulerWaiters; i++ {
		schedulerWaiters <- struct{}{}
	}
	defer func() {
		for len(schedulerWaiters) > 0 {
			<-schedulerWaiters
		}
	}()
	trace := &schedulerTrace{}
	calls := 0
	attempt := func(context.Context) (string, Lease, error) { calls++; return "", Lease{}, capacityAdmissionError() }
	_, _, err := waitForSchedulerCapacity(context.Background(), time.Second, trace, attempt)
	if !isCapacityError(err) || calls != 1 || trace.event.CapacityWaitOutcome != "waiter_limit" {
		t.Fatal("full waiting room was not bounded")
	}
	_, lease, err := waitForSchedulerCapacity(context.Background(), time.Second, nil, func(context.Context) (string, Lease, error) {
		return "a", Lease{Token: "immediate"}, nil
	})
	if err != nil || lease.Token != "immediate" {
		t.Fatal("waiting room blocked available capacity")
	}
	for len(schedulerWaiters) > 0 {
		<-schedulerWaiters
	}
	calls = 0
	_, _, err = waitForSchedulerCapacity(context.Background(), time.Second, nil, func(context.Context) (string, Lease, error) {
		calls++
		return "", Lease{}, ErrAuthorityUnavailable
	})
	if !errors.Is(err, ErrAuthorityUnavailable) || calls != 1 {
		t.Fatal("authority error was retried")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = waitForSchedulerCapacity(ctx, time.Second, trace, attempt)
	if !isCapacityError(err) || trace.event.CapacityWaitOutcome != "canceled" || len(schedulerWaiters) != 0 {
		t.Fatal("cancellation leaked or misclassified a waiter")
	}
}

func TestPriorityNineFallsBackToSevenAndReturns(t *testing.T) {
	diagnosticsFixture(t)
	configureAccountLimits(t, "account_limits: {a: 1, b: 1, c: 1, d: 1, e: 1}\nwait_timeout: 20ms\n")
	diagnosticsCommand(t, "start", "d", 200)
	candidates := []pluginapi.SchedulerAuthCandidate{{ID: "a", Priority: 9}, {ID: "b", Priority: 9}, {ID: "c", Priority: 9}, {ID: "d", Priority: 7}, {ID: "e", Priority: 7}}
	counts := map[string]int{}
	for i := 0; i < 3; i++ {
		response, err := priorityPick(t, fmt.Sprint("high-", i), candidates)
		if err != nil {
			t.Fatal(err)
		}
		counts[response.AuthID]++
	}
	if counts["a"] != 1 || counts["b"] != 1 || counts["c"] != 1 {
		t.Fatal(counts)
	}
	for i := 0; i < 10; i++ {
		id := fmt.Sprint("low-", i)
		response, err := priorityPick(t, id, candidates)
		if err != nil {
			t.Fatal(err)
		}
		counts[response.AuthID]++
		events := schedulerDiagnostics.snapshot(true).Events
		last := events[len(events)-1]
		if last.SelectedHostPriority == nil || *last.SelectedHostPriority != 7 || last.CapacityWaitOutcome != "" {
			t.Fatalf("did not immediately use tier 7: %#v", last)
		}
		_, _ = complete(mustJSON(map[string]string{"RequestID": id}))
	}
	if counts["d"] != 5 || counts["e"] != 5 {
		t.Fatal(counts)
	}
	_, _ = complete(mustJSON(map[string]string{"RequestID": "high-0"}))
	response, err := priorityPick(t, "back-high", candidates)
	if err != nil || (response.AuthID != "a" && response.AuthID != "b" && response.AuthID != "c") {
		t.Fatalf("did not return to 9: %#v %v", response, err)
	}
	for _, id := range []string{"high-1", "high-2", "back-high"} {
		_, _ = complete(mustJSON(map[string]string{"RequestID": id}))
	}
}

func TestRegistrationRequestsCrossPriorityCandidates(t *testing.T) {
	var registration map[string]any
	if err := json.Unmarshal(mustJSON(pluginRegistration()), &registration); err != nil {
		t.Fatal(err)
	}
	capabilities, ok := registration["capabilities"].(map[string]any)
	if !ok || capabilities["scheduler_across_priorities"] != true {
		t.Fatalf("host would hide lower priority candidates: %#v", registration)
	}
}

func TestPriorityFallbackNeverOverridesExplicitPin(t *testing.T) {
	diagnosticsFixture(t)
	configureAccountLimits(t, "account_limits: {a: 1, b: 1}\nwait_timeout: 10ms\n")
	_, _ = diagnosticPick(t, "pinned-holder", "a")
	_, _ = interceptBefore(mustJSON(map[string]string{"RequestID": "pinned-waiter"}))
	_, err := schedulerPick(mustJSON(pluginapi.SchedulerPickRequest{
		Options:    pluginapi.SchedulerOptions{Headers: map[string][]string{reservationRequestHeader: {"pinned-waiter"}}, Metadata: map[string]any{"pinned_auth_id": "a"}},
		Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "a", Priority: 7}, {ID: "b", Priority: 9}},
	}))
	if !isCapacityError(err) {
		t.Fatalf("full pinned account switched tiers: %v", err)
	}
	u, _ := localAuthorityShared.Snapshot(context.Background(), accountKey("cpa", "b"), 1, 0)
	if u.InFlight != 0 {
		t.Fatal("unrelated account acquired")
	}
	_, _ = complete(mustJSON(map[string]string{"RequestID": "pinned-holder"}))
	_, _ = complete(mustJSON(map[string]string{"RequestID": "pinned-waiter"}))
}

func TestConcurrentWaitersRespectHardCap(t *testing.T) {
	authority, cfg := mixedFixture(t)
	cfg.AccountLimits = accountLimits{"a": 1}
	held, _ := authority.TryAcquire(context.Background(), accountKey("cpa", "a"), 1, 0, classCold)
	var workers sync.WaitGroup
	results := make(chan Lease, 96)
	start := make(chan struct{})
	for i := 0; i < 96; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, lease, err := waitForSchedulerCapacity(context.Background(), 30*time.Millisecond, nil, func(ctx context.Context) (string, Lease, error) {
				return chooseAndReserve(ctx, authority, []string{"a"}, cfg, classCold)
			})
			if err == nil {
				results <- lease
			} else if !isCapacityError(err) {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	_ = authority.Release(context.Background(), held)
	workers.Wait()
	close(results)
	if len(results) != 1 || len(schedulerWaiters) != 0 {
		t.Fatalf("hard cap or waiter leak: leases=%d waiters=%d", len(results), len(schedulerWaiters))
	}
	for lease := range results {
		_ = authority.Release(context.Background(), lease)
	}
}

func TestSchedulerWaitCapsLargeConfiguration(t *testing.T) {
	calls := 0
	_, _, err := waitForSchedulerCapacity(context.Background(), time.Hour, nil, func(ctx context.Context) (string, Lease, error) {
		calls++
		if calls == 1 {
			return "", Lease{}, capacityAdmissionError()
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > authorityCallTimeout {
			t.Error("waiting deadline is not capped")
		}
		return "a", Lease{Token: "bounded"}, nil
	})
	if err != nil || calls != 2 || len(schedulerWaiters) != 0 {
		t.Fatalf("bounded wait failed: %v calls=%d", err, calls)
	}
}

type unavailableSnapshotAuthority struct{ *localAuthority }

func (a unavailableSnapshotAuthority) Snapshot(context.Context, string, int, int) (Usage, error) {
	return Usage{}, ErrAuthorityUnavailable
}

func TestPriorityFallbackDoesNotMaskAuthorityFailure(t *testing.T) {
	authority, cfg := mixedFixture(t)
	cfg.AccountLimits = accountLimits{"a": 1}
	id, _, err := choosePriorityAndReserve(context.Background(), unavailableSnapshotAuthority{authority},
		[][]string{{"a"}, {"unlisted"}}, map[string]int{"a": 9, "unlisted": 7}, cfg, classCold, nil)
	if !errors.Is(err, ErrAuthorityUnavailable) || id != "" {
		t.Fatalf("authority failure bypassed into lower tier: %s %v", id, err)
	}
}
