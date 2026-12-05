package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func decodeIntercept(t testing.TB, raw []byte, err error) pluginapi.RequestInterceptResponse {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	var response pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("interceptor envelope = %s, err=%v", raw, err)
	}
	if err := json.Unmarshal(env.Result, &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func pickForTest(t testing.TB, requestID, authID string) Lease {
	t.Helper()
	payload := schedulerTestPayload(t, requestID, pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: authID}}})
	if _, err := schedulerPick(payload); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.pending[requestID].lease
}

func afterForTest(t testing.TB, requestID, authID string) pluginapi.RequestInterceptResponse {
	t.Helper()
	payload, _ := json.Marshal(postAuthInterceptRequest{RequestID: requestID, Headers: http.Header{reservationRequestHeader: []string{requestID}, "X-Keep": []string{"unchanged"}}, Metadata: map[string]any{"selected_auth_id": authID}})
	out, err := interceptAfter(payload)
	return decodeIntercept(t, out, err)
}

func finishForTest(t testing.TB, requestID string) {
	t.Helper()
	payload, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: requestID, Outcome: pluginapi.RequestCompletionCanceled})
	if _, err := complete(payload); err != nil {
		t.Fatal(err)
	}
}

func TestReservationsFollowRequestIDWhenPostAuthArrivesOutOfOrder(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	state.cfg.WarmReservedSlots = 0
	first := pickForTest(t, "first", "acct")
	second := pickForTest(t, "second", "acct")
	if first.Token == second.Token {
		t.Fatal("two executions received the same reservation")
	}
	for _, item := range []struct{ id, token string }{{"second", second.Token}, {"first", first.Token}} {
		if response := afterForTest(t, item.id, "acct"); response.Terminate {
			t.Fatalf("post-auth terminated: %s", response.ResponseBody)
		}
		state.mu.Lock()
		got := state.leases[item.id].Token
		state.mu.Unlock()
		if got != item.token {
			t.Fatalf("%s acquired token %s, want its own token %s", item.id, got, item.token)
		}
		finishForTest(t, item.id)
	}
}

func TestUnrelatedRequestCannotConsumeAnotherRequestsReservation(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	state.cfg.AccountLimits, state.cfg.WarmReservedSlots = testAccountLimits(1), 0
	reserved := pickForTest(t, "owner", "acct")
	if response := afterForTest(t, "unrelated", "acct"); !response.Terminate {
		t.Fatal("unrelated execution consumed the owner's reserved capacity")
	}
	state.mu.Lock()
	got := state.pending["owner"].lease.Token
	state.mu.Unlock()
	if got != reserved.Token {
		t.Fatal("unrelated execution changed the owner's reservation")
	}
	if response := afterForTest(t, "owner", "acct"); response.Terminate {
		t.Fatal("reservation owner was rejected")
	}
	finishForTest(t, "owner")
}

func TestStaleAccountCallbackPreservesTheCurrentAttemptReservation(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	reserved := pickForTest(t, "owner", "current-account")
	if response := afterForTest(t, "owner", "old-account"); !response.Terminate {
		t.Fatal("stale callback for a different account was admitted")
	}
	state.mu.Lock()
	got := state.pending["owner"].lease.Token
	state.mu.Unlock()
	if got != reserved.Token {
		t.Fatal("stale callback destroyed the current attempt reservation")
	}
	if response := afterForTest(t, "owner", "current-account"); response.Terminate {
		t.Fatal("current attempt was rejected after the stale callback")
	}
	finishForTest(t, "owner")
}

func TestReservationHandoffSurvivesPolicyRemoval(t *testing.T) {
	for name, policy := range map[string]string{
		"empty policy":       "account_limits: {}\n",
		"removed account":    "account_limits: {other: 2}\n",
		"disabled plugin":    "enabled: false\naccount_limits: {a: 1}\n",
		"disabled and empty": "enabled: false\naccount_limits: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			resetTestState()
			t.Cleanup(resetTestState)
			configureAccountLimits(t, "account_limits: {a: 1}\nwarm_reserved_slots: 0\nwait_timeout: 1ms\n")
			reserved := pickForTest(t, "handoff", "a")
			configureAccountLimits(t, policy)
			if response := afterForTest(t, "handoff", "other"); !response.Terminate {
				t.Fatal("policy removal allowed a stale account to claim the reservation")
			}
			if response := afterForTest(t, "handoff", "a"); response.Terminate {
				t.Fatalf("existing reservation was rejected: %s", response.ResponseBody)
			}
			state.mu.Lock()
			lease, pending := state.leases["handoff"], len(state.pending)
			state.mu.Unlock()
			if lease.Token != reserved.Token || pending != 0 {
				t.Fatalf("execution lost its original reservation: lease=%#v pending=%d", lease, pending)
			}
			configureAccountLimits(t, "account_limits: {a: 1}\nwarm_reserved_slots: 0\nwait_timeout: 1ms\n")
			if err := expirePendingReservations(state.authority, time.Now().Add(2*schedulerReservationTTL)); err != nil {
				t.Fatal(err)
			}
			if response := afterForTest(t, "handoff", "a"); response.Terminate {
				t.Fatal("duplicate handoff was not idempotent")
			}
			if response := accountLimitAdmission(t, "while-running", "a"); !response.Terminate {
				t.Fatal("policy change or expiry released an executing request's slot")
			}
			finishForTest(t, "handoff")
			finishForTest(t, "handoff")
			if response := accountLimitAdmission(t, "after-completion", "a"); response.Terminate {
				t.Fatal("completion did not restore capacity")
			}
			finishForTest(t, "after-completion")
		})
	}
}

func TestPolicyRemovalAllowsHostRetryWithoutKeepingThePreviousAttempt(t *testing.T) {
	for name, policy := range map[string]string{
		"empty policy":    "account_limits: {}\n",
		"disabled plugin": "enabled: false\naccount_limits: {a: 1}\n",
	} {
		t.Run(name, func(t *testing.T) {
			resetTestState()
			t.Cleanup(resetTestState)
			configureAccountLimits(t, "account_limits: {a: 1}\nwarm_reserved_slots: 0\nwait_timeout: 1ms\n")
			pickForTest(t, "retry-after-removal", "a")
			if response := afterForTest(t, "retry-after-removal", "a"); response.Terminate {
				t.Fatal("initial attempt was rejected")
			}
			configureAccountLimits(t, policy)
			raw, err := schedulerPick(mustJSON(pluginapi.SchedulerPickRequest{
				Options:    pluginapi.SchedulerOptions{Headers: http.Header{reservationRequestHeader: []string{"retry-after-removal"}}},
				Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "b"}},
			}))
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Result pluginapi.SchedulerPickResponse
			}
			if err := json.Unmarshal(raw, &result); err != nil || result.Result.Handled {
				t.Fatalf("unlimited retry was not delegated to CPA: %s, %v", raw, err)
			}
			if response := afterForTest(t, "retry-after-removal", "b"); response.Terminate {
				t.Fatalf("host-selected retry was rejected after removing policy: %s", response.ResponseBody)
			}
			usage, err := state.authority.Snapshot(context.Background(), accountKey("cpa", "a"), 1, 0)
			if err != nil || usage.InFlight != 0 {
				t.Fatalf("ended attempt retained occupancy: %#v, %v", usage, err)
			}
			finishForTest(t, "retry-after-removal")
		})
	}
}

func TestCompletionBeforePostAuthReleasesReservationAndRejectsLateCallback(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	pickForTest(t, "cancelled", "acct")
	finishForTest(t, "cancelled")
	if response := afterForTest(t, "cancelled", "acct"); !response.Terminate {
		t.Fatal("late post-auth was allowed after request completion")
	}
	usage, _ := state.authority.Snapshot(context.Background(), accountKey("cpa", "acct"), 2, 1)
	state.mu.Lock()
	remaining := len(state.pending) + len(state.leases)
	state.mu.Unlock()
	if usage.InFlight != 0 || remaining != 0 {
		t.Fatalf("cancelled execution leaked capacity: usage=%#v tracked=%d", usage, remaining)
	}
}

func TestBackgroundWorkerReclaimsAbandonedReservationWithoutNewCallbacks(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	pickForTest(t, "abandoned", "acct")
	state.mu.Lock()
	pending := state.pending["abandoned"]
	if remaining := time.Until(pending.expiresAt); remaining < 4*time.Second || remaining > schedulerReservationTTL {
		state.mu.Unlock()
		t.Fatalf("reservation TTL = %v", remaining)
	}
	pending.expiresAt = time.Now().Add(5 * time.Millisecond)
	state.pending["abandoned"] = pending
	state.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		usage, err := state.authority.Snapshot(context.Background(), accountKey("cpa", "acct"), 2, 1)
		if err == nil && usage.InFlight == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("background worker did not reclaim the abandoned reservation")
}

func TestExpiredReservationCannotBeTransferredAfterAnotherRequestReserves(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	state.cfg.AccountLimits, state.cfg.WarmReservedSlots = testAccountLimits(1), 0
	pickForTest(t, "expired", "acct")
	if err := expirePendingReservations(state.authority, time.Now().Add(schedulerReservationTTL)); err != nil {
		t.Fatal(err)
	}
	current := pickForTest(t, "current", "acct")
	if response := afterForTest(t, "expired", "acct"); !response.Terminate {
		t.Fatal("expired execution consumed another execution's reservation")
	}
	state.mu.Lock()
	got := state.pending["current"].lease.Token
	state.mu.Unlock()
	if got != current.Token {
		t.Fatal("current reservation was lost")
	}
}

func TestSameAccountRetryReleasesPreviousAttemptBeforeSelection(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	state.cfg.AccountLimits, state.cfg.WarmReservedSlots = testAccountLimits(1), 0
	previous := pickForTest(t, "retry", "acct")
	if response := afterForTest(t, "retry", "acct"); response.Terminate {
		t.Fatal("first attempt was rejected")
	}
	// Retries retain the original before-auth headers; the host does not create
	// a second execution RequestID for each account/model attempt.
	payload, _ := json.Marshal(pluginapi.SchedulerPickRequest{Options: pluginapi.SchedulerOptions{Headers: http.Header{reservationRequestHeader: []string{"retry"}}}, Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "acct"}}})
	if _, err := schedulerPick(payload); err != nil {
		t.Fatalf("same-account retry blocked on its previous attempt: %v", err)
	}
	state.mu.Lock()
	current := state.pending["retry"].lease
	state.mu.Unlock()
	if current.Token == previous.Token {
		t.Fatal("new attempt reused the previous attempt's lease")
	}
	if response := afterForTest(t, "retry", "acct"); response.Terminate {
		t.Fatal("retry reservation could not be transferred")
	}
	finishForTest(t, "retry")
	usage, _ := state.authority.Snapshot(context.Background(), accountKey("cpa", "acct"), 1, 0)
	if usage.InFlight != 0 {
		t.Fatal("retry leaked its final slot")
	}
}

func TestInternalCorrelationHeaderOverridesClientInputAndIsClearedAfterAuth(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	raw, _ := json.Marshal(pluginapi.RequestInterceptRequest{RequestID: "host-execution", Headers: http.Header{reservationRequestHeader: []string{"client-forged"}, "X-Keep": []string{"unchanged"}}})
	out, err := interceptBefore(raw)
	before := decodeIntercept(t, out, err)
	if before.Terminate || before.Headers.Get(reservationRequestHeader) != "host-execution" || before.Headers.Get("X-Keep") != "unchanged" {
		t.Fatalf("before-auth headers = %#v", before.Headers)
	}
	response := afterForTest(t, "host-execution", "acct")
	if response.Terminate || response.Headers.Get(reservationRequestHeader) != "" || response.Headers.Get("X-Keep") != "unchanged" {
		t.Fatalf("after-auth headers = %#v", response)
	}
	if len(response.ClearHeaders) != 1 || !strings.EqualFold(response.ClearHeaders[0], reservationRequestHeader) {
		t.Fatal("internal correlation header was not explicitly cleared")
	}
}

func TestSchedulerRejectsMissingOrUnregisteredExecutionIdentity(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	for _, requestID := range []string{"", "not-seen-in-before-auth"} {
		raw, _ := json.Marshal(pluginapi.SchedulerPickRequest{Options: pluginapi.SchedulerOptions{Headers: http.Header{reservationRequestHeader: []string{requestID}}}, Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "acct"}}})
		if _, err := schedulerPick(raw); err == nil {
			t.Fatalf("scheduler accepted unregistered execution %q", requestID)
		}
	}
}

func TestInternalHeaderIsClearedIfAdmissionIsDisabledBetweenCallbacks(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	state.mu.Lock()
	state.cfg.Enabled = false
	state.mu.Unlock()
	response := afterForTest(t, "disabled", "acct")
	if response.Terminate || response.Headers.Get(reservationRequestHeader) != "" || len(response.ClearHeaders) == 0 {
		t.Fatalf("disabled callback leaked its internal header: %#v", response)
	}
}

func TestRequestHistoryCapRejectsNewWorkButStillAllowsCompletion(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "active"}))
	if response := afterForTest(t, "active", "acct"); response.Terminate {
		t.Fatal("initial request was rejected")
	}
	state.mu.Lock()
	for i := len(state.requests); i < maxRequestStates; i++ {
		state.requests[fmt.Sprintf("protected-%d", i)] = &requestLifecycle{}
	}
	state.mu.Unlock()
	out, err := interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "new"}))
	if response := decodeIntercept(t, out, err); !response.Terminate || !strings.Contains(string(response.ResponseBody), "account_concurrency_state_limit") {
		t.Fatalf("history cap response = %#v", response)
	}
	finishForTest(t, "active")
	state.mu.Lock()
	count, active := len(state.requests), len(state.leases)
	state.mu.Unlock()
	if count != maxRequestStates-1 || active != 0 {
		t.Fatalf("history cap or completion failed: records=%d active=%d", count, active)
	}
}

func TestHistoryPruningPinsCallbacksAndNeverExpiresActiveLease(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "long-stream"}))
	if response := afterForTest(t, "long-stream", "acct"); response.Terminate {
		t.Fatal("active request was rejected")
	}
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "idle"}))
	pinned, err := retainRequest("idle", false)
	if err != nil {
		t.Fatal(err)
	}
	finishForTest(t, "idle")
	state.mu.Lock()
	pruneRequestStateLocked(time.Now().Add(2 * requestStateTTL))
	activePresent := state.requests["long-stream"] != nil
	pinnedPresent := state.requests["idle"] == pinned
	state.mu.Unlock()
	if !activePresent || !pinnedPresent {
		t.Fatal("pruning removed an active lease or a callback's retained lifecycle")
	}
	releaseRequest("idle", pinned)
}

func TestCompletedTrafficDoesNotExhaustRequestCapacity(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	for i := 0; i < maxRequestStates+100; i++ {
		id := fmt.Sprintf("completed-%d", i)
		rs, err := retainRequest(id, true)
		if err != nil {
			t.Fatalf("completed traffic exhausted capacity at %d: %v", i, err)
		}
		rs.mu.Lock()
		rs.started, rs.terminal, rs.completed = true, true, true
		rs.mu.Unlock()
		releaseRequest(id, rs)
	}
	state.mu.Lock()
	count := len(state.requests)
	state.mu.Unlock()
	if count != 0 {
		t.Fatalf("completed traffic retained %d records", count)
	}
	if response := afterForTest(t, "completed-0", "acct"); !response.Terminate {
		t.Fatal("late callback resurrected an evicted request")
	}
}

func TestConcurrentExpiryTransferAndCompletionDoNotLeakOrDoubleCount(t *testing.T) {
	for i := 0; i < 40; i++ {
		resetTestState()
		id := fmt.Sprintf("race-%d", i)
		pickForTest(t, id, "acct")
		payload, _ := json.Marshal(postAuthInterceptRequest{RequestID: id, Metadata: map[string]any{"selected_auth_id": "acct"}})
		completion, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: id})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); _, _ = interceptAfter(payload) }()
		go func() { defer wg.Done(); _, _ = complete(completion) }()
		go func() {
			defer wg.Done()
			_ = expirePendingReservations(state.authority, time.Now().Add(schedulerReservationTTL))
		}()
		wg.Wait()
		usage, _ := state.authority.Snapshot(context.Background(), accountKey("cpa", "acct"), 2, 1)
		state.mu.Lock()
		remaining := len(state.pending) + len(state.leases)
		state.mu.Unlock()
		if usage.InFlight != 0 || remaining != 0 {
			t.Fatalf("race leaked capacity: usage=%#v remaining=%d", usage, remaining)
		}
	}
	resetTestState()
}

func TestShutdownStopsMaintenanceWorker(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	pickForTest(t, "shutdown-pending", "acct")
	state.mu.Lock()
	done := state.maintenanceDone
	state.mu.Unlock()
	cliproxyPluginShutdown()
	select {
	case <-done:
	default:
		t.Fatal("maintenance worker outlived plugin shutdown")
	}
}

func BenchmarkRequestHistoryBookkeeping(b *testing.B) {
	resetTestState()
	b.Cleanup(resetTestState)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rs, err := retainRequest("completed-request", true)
		if err != nil {
			b.Fatal(err)
		}
		releaseRequest("completed-request", rs)
	}
}
