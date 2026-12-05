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

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// Keep test payloads independent of the optional AuthID convenience field in
// newer host SDK checkouts. The plugin's post-auth wire decoder accepts this
// legacy field, while stock CPA uses Metadata.selected_auth_id.
type testRequestInterceptRequest struct {
	RequestID string
	AuthID    string `json:"AuthID,omitempty"`
	Model     string
	Metadata  map[string]any
}

func resetTestState() {
	hostAuthCallState.mu.Lock()
	hostAuthCallState.retiring = false
	hostAuthCallState.inFlight = false
	hostAuthCallState.activeWorkers = 0
	hostAuthCallState.done = nil
	hostAuthCallState.mu.Unlock()
	state.gate.Lock()
	defer state.gate.Unlock()
	stopMaintenance()
	state.mu.Lock()
	oldRequests := make([]*requestLifecycle, 0, len(state.requests))
	for _, rs := range state.requests {
		oldRequests = append(oldRequests, rs)
	}
	state.mu.Unlock()
	for _, rs := range oldRequests {
		rs.mu.Lock()
		rs.terminal = true
		rs.mu.Unlock()
	}
	state.mu.Lock()
	state.cfg = pluginConfig{Enabled: true, MaxConcurrency: 2, AccountLimits: testAccountLimits(2), WarmReservedSlots: 1, WaitTimeout: 2 * time.Millisecond, Authority: "local"}
	localAuthorityShared = newLocalAuthority()
	state.authority = localAuthorityShared
	state.leases = make(map[string]Lease)
	state.bound = make(map[string]string)
	state.requests = make(map[string]*requestLifecycle)
	state.idleRequests.Init()
	state.pending = make(map[string]pendingReservation)
	state.admissions = 0
	state.stopping = false
	state.uncertain = false
	state.reloadFence = false
	state.mu.Unlock()
}

// Legacy lifecycle tests now opt their fixture accounts into the policy.
func testAccountLimits(limit int) map[string]int {
	limits := make(map[string]int)
	for _, id := range []string{"a", "b", "acct", "acct-stock", "plus", "legacy-acct", "account-secret@example.com", "idle-a", "idle-b", "active", "idle", "local-a", "local-b", "local-c", "strict", "other", "current-account", "old-account"} {
		limits[id] = limit
	}
	return limits
}

// Exercise the stock host's before-auth -> scheduler header propagation rather
// than inventing a scheduler RequestID field that the SDK does not provide.
func schedulerTestPayload(t testing.TB, requestID string, req pluginapi.SchedulerPickRequest) []byte {
	t.Helper()
	raw, err := json.Marshal(pluginapi.RequestInterceptRequest{RequestID: requestID, Headers: http.Header(req.Options.Headers)})
	if err != nil {
		t.Fatal(err)
	}
	out, err := interceptBefore(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	var response pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(env.Result, &response); err != nil || response.Terminate {
		t.Fatalf("before-auth response = %s, err=%v", out, err)
	}
	req.Options.Headers = response.Headers
	raw, err = json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPluginRegistrationIncludesRequiredRepositoryMetadata(t *testing.T) {
	reg := pluginRegistration()
	if reg.Metadata.GitHubRepository != "https://github.com/impace/cpa-courrency-plugin" {
		t.Fatalf("GitHubRepository = %q", reg.Metadata.GitHubRepository)
	}
	if reg.Metadata.Name != pluginID || reg.Metadata.Version != "0.1.10" || reg.Metadata.Author != "impace" || !reg.Capabilities.Scheduler || !reg.Capabilities.RequestInterceptorEnforcesAdmission {
		t.Fatalf("registration = %#v", reg)
	}
	if !reg.Capabilities.ManagementAPI {
		t.Fatal("registration omitted management_api capability")
	}
}

func TestManagementRegistrationAndLiveSnapshotAreReadOnlyAndRedacted(t *testing.T) {
	resetTestState()
	state.cfg.AccountLimits = accountLimits{"account-secret@example.com": 2}
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() { hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout; resetTestState() })
	entry := pluginapi.HostAuthFileEntry{ID: "account-secret@example.com", Name: "account.json"}
	rawList, _ := json.Marshal(envelope{OK: true, Result: mustJSON(hostAuthListResponse{Files: []pluginapi.HostAuthFileEntry{entry}})})
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{raw: rawList} }
	reg, err := handleMethod(pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(reg), managementUsagePath) || !strings.Contains(string(reg), managementUIPath) {
		t.Fatalf("registration = %s", reg)
	}
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "mgmt", AuthID: "account-secret@example.com"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "mgmt"}))
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	before := len(state.leases)
	request, _ := json.Marshal(managementRPCRequest{ManagementRequest: pluginapi.ManagementRequest{Method: http.MethodGet, Path: managementUsagePath}})
	out, err := handleMethod(pluginabi.MethodManagementHandle, request)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "account-secret") || strings.Contains(string(out), "@example.com") {
		t.Fatalf("snapshot leaked account identity: %s", out)
	}
	var env envelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatal(err)
	}
	var managementResp pluginapi.ManagementResponse
	if err := json.Unmarshal(env.Result, &managementResp); err != nil {
		t.Fatal(err)
	}
	var snapshot concurrencySnapshot
	if err := json.Unmarshal(managementResp.Body, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Stale {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if len(snapshot.Accounts) != 1 {
		t.Fatalf("snapshot accounts = %#v, want one active account", snapshot.Accounts)
	}
	if got := snapshot.Accounts[0]; got.Label != "account.json" || got.Limit != 2 || got.Reserved != 1 || got.InFlight != 1 || got.WarmFlight != 0 {
		t.Fatalf("snapshot account = %#v", got)
	}
	serialized, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"label"`, `"limit"`, `"reserved"`, `"in_flight"`, `"warm_flight"`} {
		if !strings.Contains(string(serialized), field) {
			t.Fatalf("snapshot JSON missing nested field %s: %s", field, serialized)
		}
	}
	if strings.Contains(string(serialized), `"key"`) {
		t.Fatalf("snapshot JSON exposed authority key: %s", serialized)
	}
	for _, field := range []string{`"configured_limit"`, `"available_capacity"`} {
		if strings.Contains(string(serialized), field) {
			t.Fatalf("snapshot JSON exposed aggregate field %s: %s", field, serialized)
		}
	}
	if got := len(state.leases); got != before {
		t.Fatalf("snapshot mutated leases: before=%d after=%d", before, got)
	}
	if snapshot.Summary.Total.InFlight != 1 || snapshot.Summary.Total.Limit != 2 || snapshot.Summary.WarmReserved.InFlight != 0 || snapshot.Summary.WarmReserved.Reserved != 1 {
		t.Fatalf("snapshot summary = %#v", snapshot.Summary)
	}
}

func TestManagementUIContainsAuthenticatedRefreshAndFailureStates(t *testing.T) {
	resp, err := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{Method: http.MethodGet, Path: "/v0/resource/plugins/" + pluginID + "/ui"})
	if err != nil {
		t.Fatal(err)
	}
	body := string(resp.Body)
	if strings.Contains(body, `"in_flight":`) || strings.Contains(body, `"accounts_in_use":`) {
		t.Fatal("unauthenticated resource embeds live allocation values")
	}
	for _, want := range []string{"/v0/management/plugins/" + pluginID + "/usage", "管理认证", "account-limits#management-auth", "sessionStorage", "localStorage", "X-Management-Key", "credentials:'same-origin'", "正在加载实时用量", "无法加载实时用量", "管理认证失败", "aria-live", "summary-total", "summary-warm"} {
		if !strings.Contains(body, want) {
			t.Errorf("UI missing %q", want)
		}
	}
	for _, forbidden := range []string{"type=\"password\"", "使用密钥并加载", "?management", "Bearer test-secret", "/v0/management/auth-files", "account-secret@example.com", "user@example.com", "available_capacity", "Configured limit", "In flight", "Warm in flight", "General in flight"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("UI contains forbidden credential material %q", forbidden)
		}
	}
}

func TestAccountLabelPrecedence(t *testing.T) {
	key := "account-hash"
	if got := accountLabel(key, map[string]pluginapi.HostAuthFileEntry{key: {Email: "user@example.com", Name: "account.json"}}); got != "user@example.com" {
		t.Fatalf("email label = %q", got)
	}
	if got := accountLabel(key, map[string]pluginapi.HostAuthFileEntry{key: {Name: "account.json"}}); got != "account.json" {
		t.Fatalf("name label = %q", got)
	}
	if got := accountLabel(key, nil); got != "Account" {
		t.Fatalf("safe fallback label = %q", got)
	}
}

func TestHostAuthMetadataUsesIDFirstAndNameFallback(t *testing.T) {
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() {
		hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout
		hostAuthCallState.mu.Lock()
		hostAuthCallState.inFlight = false
		hostAuthCallState.mu.Unlock()
	})
	entryID := pluginapi.HostAuthFileEntry{ID: "runtime-id", Name: "runtime.json", Email: "id@example.com"}
	entryName := pluginapi.HostAuthFileEntry{Name: "disk.json", Email: "disk@example.com"}
	raw, _ := json.Marshal(envelope{OK: true, Result: mustJSON(hostAuthListResponse{Files: []pluginapi.HostAuthFileEntry{entryID, entryName}})})
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{raw: raw} }
	metadata, err := hostAuthMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if got := accountLabel(accountKey("cpa", "runtime-id"), metadata); got != "id@example.com" {
		t.Fatalf("ID mapping = %q", got)
	}
	if got := accountLabel(accountKey("cpa", "disk.json"), metadata); got != "disk@example.com" {
		t.Fatalf("Name fallback mapping = %q", got)
	}
	if got := accountLabel(accountKey("cpa", "runtime.json"), metadata); got != "Account" {
		t.Fatalf("unknown key fallback = %q", got)
	}
}

func TestAuthEntryUnavailableUsesOnlyExplicitStatusMetadata(t *testing.T) {
	future := time.Now().Add(time.Minute)
	cases := []struct {
		name  string
		entry pluginapi.HostAuthFileEntry
		want  bool
	}{
		{name: "disabled flag", entry: pluginapi.HostAuthFileEntry{Disabled: true}, want: true},
		{name: "unavailable flag", entry: pluginapi.HostAuthFileEntry{Unavailable: true}, want: true},
		{name: "unauthorized status", entry: pluginapi.HostAuthFileEntry{Status: "unauthorized"}, want: true},
		{name: "http 401 message", entry: pluginapi.HostAuthFileEntry{StatusMessage: "HTTP 401 Unauthorized; re-login required"}, want: true},
		{name: "failed status", entry: pluginapi.HostAuthFileEntry{Status: "authentication_error"}, want: true},
		{name: "authentication failure status", entry: pluginapi.HostAuthFileEntry{Status: "  Authentication Failure  "}, want: true},
		{name: "authentication failure message", entry: pluginapi.HostAuthFileEntry{StatusMessage: "authentication failure"}, want: true},
		{name: "retry window", entry: pluginapi.HostAuthFileEntry{NextRetryAfter: future}, want: true},
		{name: "usable status", entry: pluginapi.HostAuthFileEntry{Name: "account-401.json", Status: "active", StatusMessage: "ready"}, want: false},
		{name: "empty status", entry: pluginapi.HostAuthFileEntry{Name: "401.json"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := authEntryUnavailable(tc.entry); got != tc.want {
				t.Fatalf("authEntryUnavailable(%+v) = %v, want %v", tc.entry, got, tc.want)
			}
		})
	}
}

func TestHostAuthMetadataFiltersUnavailableWithoutInspectingNames(t *testing.T) {
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() {
		hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout
		hostAuthCallState.mu.Lock()
		hostAuthCallState.inFlight = false
		hostAuthCallState.mu.Unlock()
	})
	entries := []pluginapi.HostAuthFileEntry{
		{ID: "auth-401", Name: "usable-401.json", Status: "active"},
		{ID: "auth-unauthorized", Name: "still-available.json", StatusMessage: "HTTP 401 Unauthorized"},
		{ID: "auth-disabled", Name: "disabled-but-no-name-heuristic.json", Disabled: true},
	}
	raw := mustJSON(envelope{OK: true, Result: mustJSON(hostAuthListResponse{Files: entries})})
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{raw: raw} }
	metadata, err := hostAuthMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata) != 1 {
		t.Fatalf("filtered metadata = %#v, want one usable entry", metadata)
	}
	if _, ok := metadata[accountKey("cpa", "auth-401")]; !ok {
		t.Fatalf("usable 401-named account was filtered: %#v", metadata)
	}
}

func TestHostAuthMetadataFailuresAreBoundedAndRedacted(t *testing.T) {
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() {
		hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout
		hostAuthCallState.mu.Lock()
		hostAuthCallState.inFlight = false
		hostAuthCallState.mu.Unlock()
	})
	hostAuthTimeout = 5 * time.Millisecond
	cases := []struct {
		name   string
		result hostAuthListCallResult
	}{
		{name: "callback error", result: hostAuthListCallResult{code: 7}},
		{name: "malformed", result: hostAuthListCallResult{raw: []byte("not-json")}},
		{name: "empty", result: hostAuthListCallResult{raw: mustJSON(envelope{OK: true, Result: mustJSON(hostAuthListResponse{})})}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hostAuthInvoker = func() hostAuthListCallResult { return tc.result }
			if metadata, err := hostAuthMetadata(); err == nil || metadata != nil {
				t.Fatalf("metadata=%v err=%v", metadata, err)
			}
		})
	}
	blocked := make(chan struct{})
	hostAuthInvoker = func() hostAuthListCallResult { <-blocked; return hostAuthListCallResult{} }
	started := time.Now()
	if _, err := hostAuthMetadata(); err == nil || time.Since(started) > 100*time.Millisecond {
		t.Fatalf("timeout err=%v elapsed=%s", err, time.Since(started))
	}
	close(blocked)
	deadline := time.Now().Add(100 * time.Millisecond)
	for {
		hostAuthCallState.mu.Lock()
		pending := hostAuthCallState.inFlight
		hostAuthCallState.mu.Unlock()
		if !pending || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHostAuthTimeoutIsJoinedBeforeLifecycleReturns(t *testing.T) {
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() {
		hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout
		resetTestState()
	})
	hostAuthTimeout = 5 * time.Millisecond
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	active, maxActive, calls := 0, 0, 0
	lifetimeEnded := false
	hostAuthInvoker = func() hostAuthListCallResult {
		mu.Lock()
		active++
		calls++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()
		close(started)
		<-release
		mu.Lock()
		if lifetimeEnded {
			t.Errorf("host callback accessed state after plugin lifetime ended")
		}
		active--
		mu.Unlock()
		return hostAuthListCallResult{code: 7}
	}
	result := make(chan error, 1)
	go func() {
		_, err := hostAuthMetadata()
		result <- err
	}()
	<-started
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("timeout result = %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("host metadata did not honor timeout")
	}
	joined := make(chan struct{})
	go func() {
		cliproxyPluginShutdown()
		mu.Lock()
		lifetimeEnded = true
		mu.Unlock()
		close(joined)
	}()
	select {
	case <-joined:
		t.Fatal("shutdown returned while timed-out host callback was still running")
	case <-time.After(20 * time.Millisecond):
	}
	mu.Lock()
	if calls != 1 || maxActive != 1 || active != 1 {
		t.Fatalf("worker state before release: calls=%d max=%d active=%d", calls, maxActive, active)
	}
	mu.Unlock()
	if _, err := hostAuthMetadata(); err == nil || !strings.Contains(err.Error(), "still pending") {
		t.Fatalf("second metadata lookup while worker pending: %v", err)
	}
	mu.Lock()
	if calls != 1 || maxActive != 1 {
		t.Fatalf("second lookup accumulated a worker: calls=%d max=%d", calls, maxActive)
	}
	mu.Unlock()
	close(release)
	select {
	case <-joined:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("shutdown did not join timed-out host callback")
	}
	mu.Lock()
	if active != 0 || maxActive != 1 {
		t.Fatalf("worker state after shutdown: max=%d active=%d", maxActive, active)
	}
	mu.Unlock()
	hostAuthCallState.mu.Lock()
	if hostAuthCallState.activeWorkers != 0 || hostAuthCallState.done != nil {
		hostAuthCallState.mu.Unlock()
		t.Fatalf("tracked workers after shutdown: active=%d done=%v", hostAuthCallState.activeWorkers, hostAuthCallState.done != nil)
	}
	hostAuthCallState.mu.Unlock()
	if _, err := hostAuthMetadata(); err == nil {
		t.Fatal("host callback started after shutdown lifetime fence")
	}
	mu.Lock()
	if calls != 1 {
		t.Fatalf("post-shutdown callback count = %d, want 1", calls)
	}
	mu.Unlock()

	// Reconfigure is also a lifetime boundary: it must join a prior worker
	// before returning and then permit one fresh callback after the fence lifts.
	resetTestState()
	started = make(chan struct{})
	release = make(chan struct{})
	hostAuthTimeout = 5 * time.Millisecond
	hostAuthInvoker = func() hostAuthListCallResult {
		close(started)
		<-release
		return hostAuthListCallResult{code: 7}
	}
	metadataDone := make(chan struct{})
	go func() {
		_, _ = hostAuthMetadata()
		close(metadataDone)
	}()
	<-started
	time.Sleep(10 * time.Millisecond)
	config, _ := json.Marshal(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte("authority: local\n")})
	configured := make(chan error, 1)
	go func() { configured <- configure(config) }()
	select {
	case err := <-configured:
		t.Fatalf("reconfigure returned before worker joined: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-configured:
		if err != nil {
			t.Fatalf("reconfigure error = %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("reconfigure did not join timed-out host callback")
	}
	select {
	case <-metadataDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("host metadata wrapper did not finish after worker join")
	}
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{code: 7} }
	if _, err := hostAuthMetadata(); err == nil {
		t.Fatal("host callback remained permanently fenced after reconfigure")
	}
}

func mustJSON(value any) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

func TestAccountUsageJSONUsesUIContract(t *testing.T) {
	account := AccountUsage{Key: "acct-hash", Limit: 4, Reserved: 1, InFlight: 2, WarmFlight: 1}
	raw, err := json.Marshal(account)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]float64{"limit": 4, "reserved": 1, "in_flight": 2, "warm_flight": 1} {
		got, ok := fields[key]
		if !ok {
			t.Fatalf("serialized AccountUsage missing %q: %s", key, raw)
		}
		if got != want {
			t.Fatalf("serialized %s = %#v, want %v", key, got, want)
		}
	}
	if _, ok := fields["key"]; ok {
		t.Fatalf("serialized AccountUsage exposed authority key: %s", raw)
	}
}

func TestAvailableIdleAccountsAreIncludedInSnapshot(t *testing.T) {
	resetTestState()
	state.cfg.AccountLimits = accountLimits{"idle-a": 2, "idle-b": 2}
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() {
		hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout
		resetTestState()
	})
	entries := []pluginapi.HostAuthFileEntry{
		{ID: "idle-a", Email: "idle-a@example.com"},
		{ID: "idle-b", Name: "idle-b.json"},
	}
	raw, _ := json.Marshal(envelope{OK: true, Result: mustJSON(hostAuthListResponse{Files: entries})})
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{raw: raw} }

	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || snapshot.Error != "" {
		t.Fatalf("idle snapshot unexpectedly stale: %#v", snapshot)
	}
	if snapshot.InFlight != 0 || !snapshot.Empty || snapshot.AccountsInUse != 0 {
		t.Fatalf("idle aggregate = %#v", snapshot)
	}
	if snapshot.Summary.Total.InFlight != 0 || snapshot.Summary.Total.Limit != 4 || snapshot.Summary.WarmReserved.InFlight != 0 || snapshot.Summary.WarmReserved.Reserved != 2 {
		t.Fatalf("idle summary = %#v", snapshot.Summary)
	}
	if len(snapshot.Accounts) != len(entries) {
		t.Fatalf("idle accounts = %#v, want %d rows", snapshot.Accounts, len(entries))
	}
	for _, account := range snapshot.Accounts {
		if account.InFlight != 0 || account.WarmFlight != 0 || account.Limit != 2 || account.Reserved != 1 {
			t.Fatalf("idle account usage = %#v", account)
		}
		if account.Label == "" || account.Label == account.Key {
			t.Fatalf("idle account label = %#v", account)
		}
	}
}

func TestAvailableMixedActiveAndIdleAccountsAreIncludedInSnapshot(t *testing.T) {
	resetTestState()
	state.cfg.AccountLimits = accountLimits{"active": 2, "idle": 2}
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() {
		hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout
		resetTestState()
	})
	entries := []pluginapi.HostAuthFileEntry{
		{ID: "active", Email: "active@example.com"},
		{ID: "idle", Email: "idle@example.com"},
	}
	raw, _ := json.Marshal(envelope{OK: true, Result: mustJSON(hostAuthListResponse{Files: entries})})
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{raw: raw} }
	authority := state.authority.(*localAuthority)
	lease, err := authority.Acquire(context.Background(), accountKey("cpa", "active"), 2, 1, classCold)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authority.Release(context.Background(), lease) })

	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || snapshot.Error != "" {
		t.Fatalf("mixed snapshot unexpectedly stale: %#v", snapshot)
	}
	if snapshot.InFlight != 1 || snapshot.Empty || snapshot.AccountsInUse != 1 {
		t.Fatalf("mixed aggregate = %#v", snapshot)
	}
	if snapshot.Summary.Total.InFlight != 1 || snapshot.Summary.Total.Limit != 4 || snapshot.Summary.WarmReserved.InFlight != 0 || snapshot.Summary.WarmReserved.Reserved != 2 {
		t.Fatalf("mixed summary = %#v", snapshot.Summary)
	}
	if len(snapshot.Accounts) != 2 {
		t.Fatalf("mixed accounts = %#v, want active and idle rows", snapshot.Accounts)
	}
	for _, account := range snapshot.Accounts {
		switch account.Label {
		case "active@example.com":
			if account.InFlight != 1 || account.WarmFlight != 0 {
				t.Fatalf("active account usage = %#v", account)
			}
		case "idle@example.com":
			if account.InFlight != 0 || account.WarmFlight != 0 {
				t.Fatalf("idle account usage = %#v", account)
			}
		default:
			t.Fatalf("unexpected account row = %#v", account)
		}
	}
}

func TestLocalSnapshotIncludesConfiguredUnavailableRowsWithExplicitStatus(t *testing.T) {
	resetTestState()
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() { hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout; resetTestState() })
	entries := []pluginapi.HostAuthFileEntry{
		{ID: "local-a", Name: "usable-401.json", Status: "active"},
		{ID: "local-b", Name: "needs-login.json", Status: "unauthorized"},
		{ID: "local-c", Name: "disabled.json", Disabled: true},
	}
	raw := mustJSON(envelope{OK: true, Result: mustJSON(hostAuthListResponse{Files: entries})})
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{raw: raw} }
	state.mu.Lock()
	state.cfg.AccountLimits, state.cfg.WarmReservedSlots = accountLimits{"local-a": 3, "local-b": 3, "local-c": 3}, 1
	state.mu.Unlock()
	a := state.authority.(*localAuthority)
	lease, err := a.Acquire(context.Background(), accountKey("cpa", "local-a"), 3, 1, classWarm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Release(context.Background(), lease) })
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || len(snapshot.Accounts) != 3 {
		t.Fatalf("configured snapshot = %#v", snapshot)
	}
	if snapshot.Accounts[0].Label != "usable-401.json" || snapshot.Accounts[0].InFlight != 1 {
		t.Fatalf("local available row = %#v", snapshot.Accounts[0])
	}
	if snapshot.Accounts[1].Availability != "unavailable" || snapshot.Accounts[2].Availability != "disabled" {
		t.Fatalf("availability was invented: %#v", snapshot.Accounts)
	}
	if snapshot.Summary.Total.InFlight != 1 || snapshot.Summary.Total.Limit != 9 || snapshot.Summary.WarmReserved.InFlight != 1 || snapshot.Summary.WarmReserved.Reserved != 3 {
		t.Fatalf("configured summary = %#v", snapshot.Summary)
	}
}

func TestAccountListFailureNeverClaimsAvailableRows(t *testing.T) {
	resetTestState()
	state.cfg.AccountLimits = accountLimits{"hidden": 2}
	oldInvoker, oldTimeout := hostAuthInvoker, hostAuthTimeout
	t.Cleanup(func() { hostAuthInvoker, hostAuthTimeout = oldInvoker, oldTimeout; resetTestState() })
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{code: 7} }
	a := state.authority
	lease, err := a.Acquire(context.Background(), accountKey("cpa", "hidden"), 2, 1, classWarm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Release(context.Background(), lease) })
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || snapshot.MetadataWarning == "" || len(snapshot.Accounts) != 1 || snapshot.Accounts[0].Availability != "unknown" {
		t.Fatalf("failed host list snapshot = %#v", snapshot)
	}
	if snapshot.InFlight != 1 || snapshot.WarmInFlight != 1 {
		t.Fatalf("local usage was not retained truthfully = %#v", snapshot)
	}
	if snapshot.Summary.Total.InFlight != 1 || snapshot.Summary.Total.Limit != 2 {
		t.Fatalf("metadata failure hid configured local usage = %#v", snapshot.Summary)
	}
}

func TestManagementSnapshotReportsUnavailableLocalAuthority(t *testing.T) {
	resetTestState()
	state.mu.Lock()
	state.authority = nil
	state.uncertain = true
	state.mu.Unlock()
	request, _ := json.Marshal(managementRPCRequest{ManagementRequest: pluginapi.ManagementRequest{Method: http.MethodGet, Path: managementUsagePath}})
	out, err := handleMethod(pluginabi.MethodManagementHandle, request)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatal(err)
	}
	var managementResp pluginapi.ManagementResponse
	if err := json.Unmarshal(env.Result, &managementResp); err != nil {
		t.Fatal(err)
	}
	var snapshot concurrencySnapshot
	if err := json.Unmarshal(managementResp.Body, &snapshot); err != nil {
		t.Fatal(err)
	}
	if !snapshot.Stale || snapshot.AuthorityState != "unavailable" || snapshot.Error == "" {
		t.Fatalf("unavailable snapshot = %#v", snapshot)
	}
}

func TestManagementSnapshotRaceSafe(t *testing.T) {
	resetTestState()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_ = readConcurrencySnapshot(context.Background())
			}
		}()
	}
	wg.Wait()
}

func TestHotReloadFailsClosedUntilInflightLeaseCompletes(t *testing.T) {
	resetTestState()
	first, _ := json.Marshal(testRequestInterceptRequest{RequestID: "reload", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "reload"}))
	if _, err := interceptAfter(first); err != nil {
		t.Fatal(err)
	}
	cliproxyPluginShutdown()
	config, _ := json.Marshal(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte("authority: local\naccount_limits: {acct: 1}\nwait_timeout: 1ms\n")})
	if err := configure(config); err != nil {
		t.Fatal(err)
	}
	second, _ := json.Marshal(testRequestInterceptRequest{RequestID: "new", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "new"}))
	out, err := interceptAfter(second)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var rejected pluginapi.RequestInterceptResponse
	if env.OK {
		_ = json.Unmarshal(env.Result, &rejected)
	}
	if !rejected.Terminate {
		t.Fatal("reload admitted overlapping lease")
	}
	if _, err := complete([]byte(`{"RequestID":"reload"}`)); err != nil {
		t.Fatal(err)
	}
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "new"}))
	if _, err := interceptAfter(second); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	admitted := state.leases["new"].Token != ""
	state.mu.Unlock()
	if !admitted {
		t.Fatal("late completion did not clear the shutdown fence")
	}
}

func TestPluginQuiesceDrainsInflightLeaseAndFencesAdmission(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "drain", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "drain"}))
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(500 * time.Millisecond).UnixNano()
		payload, _ := json.Marshal(quiesceRequest{DeadlineUnixNano: deadline})
		_, err := handleMethod(pluginabi.MethodPluginQuiesce, payload)
		result <- err
	}()
	// Quiescing must stop new work while allowing the old request to complete.
	time.Sleep(10 * time.Millisecond)
	newRaw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "new", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "new"}))
	out, err := interceptAfter(newRaw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var rejected pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &rejected)
	if !rejected.Terminate {
		t.Fatal("admission succeeded while plugin was quiescing")
	}
	completion, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: "drain"})
	if _, err := complete(completion); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	remaining := len(state.leases)
	state.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("leases after completion = %d", remaining)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("quiesce error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("quiesce did not complete after lease drain")
	}
}

func TestPluginQuiesceTimeoutLeavesAuthorityFenced(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "stuck", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "stuck"}))
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(quiesceRequest{DeadlineUnixNano: time.Now().Add(10 * time.Millisecond).UnixNano()})
	if _, err := handleMethod(pluginabi.MethodPluginQuiesce, payload); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("quiesce error = %v, want deadline exceeded", err)
	}
	newRaw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "after-timeout", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "after-timeout"}))
	out, err := interceptAfter(newRaw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var rejected pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &rejected)
	if !rejected.Terminate {
		t.Fatal("admission succeeded after quiesce timeout")
	}
}

func TestRedisAuthorityIsRejectedByLocalOnlyFork(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte("authority: redis\nredis_addr: 127.0.0.1:6379\n")})
	if err := configure(raw); err == nil || !strings.Contains(err.Error(), "only authority: local") {
		t.Fatalf("configure error = %v, want local-only rejection", err)
	}
	state.mu.Lock()
	_, ok := state.authority.(*localAuthority)
	state.mu.Unlock()
	if !ok {
		t.Fatalf("authority type = %T", state.authority)
	}
}

type countingAuthority struct {
	*localAuthority
	mu       sync.Mutex
	acquires int
	releases int
}

func (a *countingAuthority) Acquire(ctx context.Context, key string, limit, reserved int, class requestClass) (Lease, error) {
	a.mu.Lock()
	a.acquires++
	a.mu.Unlock()
	return a.localAuthority.Acquire(ctx, key, limit, reserved, class)
}
func (a *countingAuthority) Release(ctx context.Context, l Lease) error {
	a.mu.Lock()
	a.releases++
	a.mu.Unlock()
	return a.localAuthority.Release(ctx, l)
}
func TestLocalAuthorityHardCapAndExactlyOnceRelease(t *testing.T) {
	a := newLocalAuthority()
	first, err := a.Acquire(context.Background(), "a", 2, 1, classWarm)
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Acquire(context.Background(), "a", 2, 1, classWarm)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if _, err = a.Acquire(ctx, "a", 2, 1, classWarm); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("third lease error = %v", err)
	}
	if err = a.Release(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if err = a.Release(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if err = a.Release(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	u, err := a.Snapshot(context.Background(), "a", 2, 1)
	if err != nil || u.InFlight != 0 {
		t.Fatalf("usage = %#v, err=%v", u, err)
	}
}

func TestWarmReservationAndColdFairSelection(t *testing.T) {
	a := newLocalAuthority()
	warm, err := a.Acquire(context.Background(), accountKey("cpa", "a"), 4, 1, classWarm)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err = a.Acquire(context.Background(), accountKey("cpa", "a"), 4, 1, classCold); err != nil {
			t.Fatal(err)
		}
	}
	chosen, selectedLease, err := chooseAndReserve(context.Background(), a, []string{"a", "b"}, pluginConfig{AccountLimits: map[string]int{"a": 4, "b": 4}, WarmReservedSlots: 1}, classCold)
	if err != nil {
		t.Fatal(err)
	}
	if chosen != "b" {
		t.Fatalf("cold selection = %q, want b", chosen)
	}
	if err = a.Release(context.Background(), warm); err != nil {
		t.Fatal(err)
	}
	if err = a.Release(context.Background(), selectedLease); err != nil {
		t.Fatal(err)
	}
}

func TestSchedulerRejectsFullCapacityAndPreservesStrictAffinity(t *testing.T) {
	resetTestState()
	a := state.authority
	for i := 0; i < 2; i++ {
		if _, err := a.Acquire(context.Background(), accountKey("cpa", "strict"), 2, 1, classWarm); err != nil {
			t.Fatal(err)
		}
	}
	raw := schedulerTestPayload(t, "strict-full", pluginapi.SchedulerPickRequest{Options: pluginapi.SchedulerOptions{Metadata: map[string]any{"pinned_auth_id": "strict"}}, Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "strict"}, {ID: "other"}}})
	if _, err := schedulerPick(raw); err == nil {
		t.Fatal("strict full scheduler unexpectedly succeeded")
	}
	resetTestState()
	raw = schedulerTestPayload(t, "strict-free", pluginapi.SchedulerPickRequest{Options: pluginapi.SchedulerOptions{Metadata: map[string]any{"pinned_auth_id": "strict"}}, Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "strict"}, {ID: "other"}}})
	out, err := schedulerPick(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var picked pluginapi.SchedulerPickResponse
	_ = json.Unmarshal(env.Result, &picked)
	if picked.AuthID != "strict" {
		t.Fatalf("picked auth = %q", picked.AuthID)
	}
}

func TestSelectedAccountBindingTransferAndCompletionRelease(t *testing.T) {
	resetTestState()
	before, _ := json.Marshal(testRequestInterceptRequest{RequestID: "r1", AuthID: "a"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "r1"}))
	if _, err := interceptAfter(before); err != nil {
		t.Fatal(err)
	}
	same, _ := json.Marshal(testRequestInterceptRequest{RequestID: "r1", AuthID: "a"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "r1"}))
	if _, err := interceptAfter(same); err != nil {
		t.Fatal(err)
	}
	transfer, _ := json.Marshal(testRequestInterceptRequest{RequestID: "r1", AuthID: "b"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "r1"}))
	if _, err := interceptAfter(transfer); err != nil {
		t.Fatal(err)
	}
	completion, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: "r1", Outcome: pluginapi.RequestCompletionSucceeded})
	if _, err := complete(completion); err != nil {
		t.Fatal(err)
	}
	if _, err := complete(completion); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.leases) != 0 || len(state.bound) != 0 {
		t.Fatalf("leases after duplicate completion = %#v/%#v", state.leases, state.bound)
	}
}

func TestFailedFailoverDoesNotLeaveStaleLeaseBinding(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "r2", AuthID: "a"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "r2"}))
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	// Fill account b so the failover attempt is rejected.
	state.mu.Lock()
	authority := state.authority
	state.mu.Unlock()
	for i := 0; i < 2; i++ {
		if _, err := authority.Acquire(context.Background(), accountKey("cpa", "b"), 2, 1, classWarm); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ = json.Marshal(testRequestInterceptRequest{RequestID: "r2", AuthID: "b"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "r2"}))
	out, err := interceptAfter(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var rejected pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &rejected)
	if !rejected.Terminate {
		t.Fatal("full failover account was not rejected")
	}
	raw, _ = json.Marshal(testRequestInterceptRequest{RequestID: "r2", AuthID: "a"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "r2"}))
	out, err = interceptAfter(raw)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(out, &env)
	var resumed pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &resumed)
	if resumed.Terminate {
		t.Fatal("retry on original account retained stale released binding")
	}
}

func TestAdmissionResponseIsMachineReadable503(t *testing.T) {
	raw, err := admissionResponse(&AdmissionError{Code: "account_concurrency_limit", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: 1, Message: "account concurrency limit reached"})
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(raw, &env)
	var resp pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &resp)
	if !resp.Terminate || resp.StatusCode != http.StatusServiceUnavailable || resp.ResponseHeaders.Get("Retry-After") != "1" {
		t.Fatalf("response = %#v", resp)
	}
	var body map[string]map[string]any
	if err = json.Unmarshal(resp.ResponseBody, &body); err != nil {
		t.Fatal(err)
	}
	if body["error"]["code"] != "account_concurrency_limit" {
		t.Fatalf("body = %s", resp.ResponseBody)
	}
}

func TestAuthorityFailureFailsClosed(t *testing.T) {
	resetTestState()
	state.mu.Lock()
	state.authority = nil
	state.mu.Unlock()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "r", AuthID: "a"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "r"}))
	out, err := interceptAfter(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var resp pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &resp)
	if !resp.Terminate || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("resp = %#v", resp)
	}
}

func TestSelectedAuthMetadataIsColdUnlessVerifiedBinding(t *testing.T) {
	resetTestState()
	selected, _ := json.Marshal(testRequestInterceptRequest{RequestID: "cold", AuthID: "acct", Metadata: map[string]any{"selected_auth_id": "acct"}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "cold"}))
	if _, err := interceptAfter(selected); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	if got := state.requests["cold"].lease.Class; got != classCold {
		state.mu.Unlock()
		t.Fatalf("selected-auth lease class = %v, want cold", got)
	}
	state.mu.Unlock()
	verified, _ := json.Marshal(testRequestInterceptRequest{RequestID: "warm", AuthID: "acct", Metadata: map[string]any{"cache_auth_id": "acct", "cache_verified": true}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "warm"}))
	if _, err := interceptAfter(verified); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if got := state.requests["warm"].lease.Class; got != classWarm {
		t.Fatalf("verified cache lease class = %v, want warm", got)
	}
}

func TestPinnedAuthIsWarm(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "pinned", AuthID: "acct", Metadata: map[string]any{"pinned_auth_id": "acct"}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "pinned"}))
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if got := state.requests["pinned"].lease.Class; got != classWarm {
		t.Fatalf("pinned lease class = %v, want warm", got)
	}
}

func TestVerifiedBindingDoesNotMakeColdFailoverWarm(t *testing.T) {
	resetTestState()
	first, _ := json.Marshal(testRequestInterceptRequest{RequestID: "retry", AuthID: "a", Metadata: map[string]any{"cache_auth_id": "a", "cache_verified": true}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "retry"}))
	if _, err := interceptAfter(first); err != nil {
		t.Fatal(err)
	}
	retry, _ := json.Marshal(testRequestInterceptRequest{RequestID: "retry", AuthID: "b", Metadata: map[string]any{"cache_auth_id": "a", "cache_verified": true, "selected_auth_id": "b"}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "retry"}))
	if _, err := interceptAfter(retry); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if got := state.requests["retry"].lease.Class; got != classCold {
		t.Fatalf("failover lease class = %v, want cold", got)
	}
}

type typedCapacityAuthority struct {
	*localAuthority
	mu   sync.Mutex
	full bool
}

func (a *typedCapacityAuthority) Acquire(ctx context.Context, key string, limit, reserved int, class requestClass) (Lease, error) {
	a.mu.Lock()
	full := a.full
	a.mu.Unlock()
	if full {
		return Lease{}, &AdmissionError{Code: "account_concurrency_limit", HTTPStatus: http.StatusServiceUnavailable, RetryAfter: 1, Message: "account concurrency limit reached"}
	}
	return a.localAuthority.Acquire(ctx, key, limit, reserved, class)
}

func TestCapacityRejectionDoesNotPoisonAuthorityAndRecoversAfterRelease(t *testing.T) {
	resetTestState()
	base := newLocalAuthority()
	hold, err := base.Acquire(context.Background(), accountKey("cpa", "acct"), 2, 1, classWarm)
	if err != nil {
		t.Fatal(err)
	}
	a := &typedCapacityAuthority{localAuthority: base, full: true}
	state.mu.Lock()
	state.authority = a
	state.mu.Unlock()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "capacity-1", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "capacity-1"}))
	for i := 0; i < 2; i++ {
		out, err := interceptAfter(raw)
		if err != nil {
			t.Fatal(err)
		}
		var env envelope
		_ = json.Unmarshal(out, &env)
		var resp pluginapi.RequestInterceptResponse
		_ = json.Unmarshal(env.Result, &resp)
		if !resp.Terminate || resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("capacity response = %#v", resp)
		}
		state.mu.Lock()
		uncertain := state.uncertain
		state.mu.Unlock()
		if uncertain {
			t.Fatal("typed capacity rejection poisoned authority")
		}
	}
	a.mu.Lock()
	a.full = false
	a.mu.Unlock()
	if err := base.Release(context.Background(), hold); err != nil {
		t.Fatal(err)
	}
	out, err := interceptAfter(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var resp pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &resp)
	if resp.Terminate {
		t.Fatalf("admission did not recover after capacity release: %#v", resp)
	}
}

func TestEmptyRequestIDIsRejectedWithoutLease(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(testRequestInterceptRequest{AuthID: "acct"})
	out, err := interceptAfter(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var resp pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &resp)
	if !resp.Terminate || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty request id response = %#v", resp)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.leases) != 0 || len(state.requests) != 0 {
		t.Fatalf("empty request id created state: leases=%d requests=%d", len(state.leases), len(state.requests))
	}
}

func TestAuthIDWhitespaceAliasIsStable(t *testing.T) {
	resetTestState()
	first, _ := json.Marshal(testRequestInterceptRequest{RequestID: "alias", AuthID: " acct "})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "alias"}))
	if _, err := interceptAfter(first); err != nil {
		t.Fatal(err)
	}
	second, _ := json.Marshal(testRequestInterceptRequest{RequestID: "alias", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "alias"}))
	if _, err := interceptAfter(second); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if got := state.bound["alias"]; got != "acct" {
		t.Fatalf("canonical bound auth = %q", got)
	}
}

func TestStockSelectedAuthMetadataDrivesSharedAccountAdmissionAndRelease(t *testing.T) {
	resetTestState()
	base := newLocalAuthority()
	a := &countingAuthority{localAuthority: base}
	state.mu.Lock()
	state.authority = a
	state.cfg.AccountLimits = testAccountLimits(1)
	state.cfg.WarmReservedSlots = 0
	state.cfg.WaitTimeout = 2 * time.Millisecond
	state.mu.Unlock()

	// This is the stock CPA post-auth shape: no AuthID field, with the selected
	// account carried in request metadata.
	first, _ := json.Marshal(testRequestInterceptRequest{RequestID: "stock-1", Model: "model-a", Metadata: map[string]any{"selected_auth_id": "acct-stock"}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "stock-1"}))
	if _, err := interceptAfter(first); err != nil {
		t.Fatal(err)
	}
	second, _ := json.Marshal(testRequestInterceptRequest{RequestID: "stock-2", Model: "model-b", Metadata: map[string]any{"selected_auth_id": "acct-stock"}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "stock-2"}))
	out, err := interceptAfter(second)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatal(err)
	}
	var rejected pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(env.Result, &rejected); err != nil {
		t.Fatal(err)
	}
	if !rejected.Terminate || rejected.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second model bypassed shared account cap: %#v", rejected)
	}
	if strings.Contains(string(rejected.ResponseBody), "acct-stock") {
		t.Fatalf("admission response leaked selected account: %s", rejected.ResponseBody)
	}

	completion, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: "stock-1", Outcome: pluginapi.RequestCompletionSucceeded})
	if _, err := complete(completion); err != nil {
		t.Fatal(err)
	}
	if _, err := complete(completion); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	acquires, releases := a.acquires, a.releases
	a.mu.Unlock()
	if acquires != 2 || releases != 1 {
		t.Fatalf("metadata lease lifecycle acquire/release = %d/%d, want 2/1", acquires, releases)
	}
}

func TestExplicitAuthIDCompatibilityAndIdentityFailuresFailClosed(t *testing.T) {
	resetTestState()
	legacy, _ := json.Marshal(testRequestInterceptRequest{RequestID: "legacy", AuthID: "legacy-acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "legacy"}))
	if _, err := interceptAfter(legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := complete([]byte(`{"request_id":"legacy"}`)); err != nil {
		t.Fatal(err)
	}

	requestIDs := map[string]string{"missing": "missing", "empty_selected": "empty-selected", "contradictory": "contradictory", "malformed": "malformed"}
	for name, payload := range map[string][]byte{
		"missing":        []byte(`{"RequestID":"missing","Model":"m"}`),
		"empty_selected": []byte(`{"RequestID":"empty-selected","Metadata":{"selected_auth_id":"   "}}`),
		"contradictory":  []byte(`{"RequestID":"contradictory","AuthID":"secret-explicit","Metadata":{"selected_auth_id":"secret-selected"}}`),
		"malformed":      []byte(`{"RequestID":"malformed","Metadata":{"selected_auth_id":42}}`),
	} {
		t.Run(name, func(t *testing.T) {
			out, err := interceptAfter(payload)
			if err != nil {
				t.Fatal(err)
			}
			var env envelope
			if err := json.Unmarshal(out, &env); err != nil {
				t.Fatal(err)
			}
			var rejected pluginapi.RequestInterceptResponse
			if err := json.Unmarshal(env.Result, &rejected); err != nil {
				t.Fatal(err)
			}
			if !rejected.Terminate || rejected.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("identity failure passed through: %#v", rejected)
			}
			body := string(rejected.ResponseBody)
			for _, secret := range []string{"secret-explicit", "secret-selected"} {
				if strings.Contains(body, secret) {
					t.Fatalf("identity failure leaked %q: %s", secret, body)
				}
			}
			state.mu.Lock()
			_, tracked := state.requests[requestIDs[name]]
			state.mu.Unlock()
			if tracked {
				t.Fatal("identity failure left a request lifecycle record")
			}
		})
	}
}

type deadlineAuthority struct {
	deadlineSeen bool
}

func (a *deadlineAuthority) Snapshot(ctx context.Context, _ string, _, _ int) (Usage, error) {
	_, a.deadlineSeen = ctx.Deadline()
	return Usage{}, ErrAuthorityUnavailable
}
func (a *deadlineAuthority) Acquire(context.Context, string, int, int, requestClass) (Lease, error) {
	return Lease{}, ErrAuthorityUnavailable
}
func (a *deadlineAuthority) TryAcquire(context.Context, string, int, int, requestClass) (Lease, error) {
	return Lease{}, ErrAuthorityUnavailable
}
func (a *deadlineAuthority) Release(ctx context.Context, _ Lease) error {
	_, a.deadlineSeen = ctx.Deadline()
	return ErrAuthorityUnavailable
}
func TestSchedulerAuthorityCallHasDeadline(t *testing.T) {
	resetTestState()
	a := &deadlineAuthority{}
	state.mu.Lock()
	state.authority = a
	state.mu.Unlock()
	raw := schedulerTestPayload(t, "deadline", pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "acct"}}})
	if _, err := schedulerPick(raw); err == nil {
		t.Fatal("scheduler unexpectedly admitted with unavailable authority")
	}
	if !a.deadlineSeen {
		t.Fatal("scheduler authority call had no deadline")
	}
}

func TestReconfigureDoesNotClearUncertaintyWithTrackedLease(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "uncertain", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "uncertain"}))
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	markAuthorityUncertain()
	config, _ := json.Marshal(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte("account_limits: {acct: 2, plus: 2}\nwait_timeout: 1ms\nauthority: local\n")})
	if err := configure(config); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.uncertain {
		t.Fatal("reconfigure cleared uncertainty while lease remained tracked")
	}
}

func TestReconfigureShutdownAndLateCallbacksRaceSafely(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "race", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "race"}))
	config, _ := json.Marshal(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte("account_limits: {acct: 2, plus: 2}\nwait_timeout: 1ms\nauthority: local\n")})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, _ = interceptAfter(raw)
		}()
		go func() {
			defer wg.Done()
			_, _ = complete([]byte(`{"RequestID":"race"}`))
		}()
		go func() {
			defer wg.Done()
			_ = configure(config)
		}()
	}
	shutdownDone := make(chan struct{})
	go func() {
		cliproxyPluginShutdown()
		close(shutdownDone)
	}()
	wg.Wait()
	<-shutdownDone
}

func TestWarmReservationDefaultsToDisabled(t *testing.T) {
	for _, limit := range []int{1, 2, 5, 6, 10} {
		resetTestState()
		raw, _ := json.Marshal(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte("max_concurrency: " + fmt.Sprint(limit) + "\nwait_timeout: 10ms\n")})
		if err := configure(raw); err != nil {
			t.Fatalf("limit %d configure: %v", limit, err)
		}
		state.mu.Lock()
		got := state.cfg.WarmReservedSlots
		state.mu.Unlock()
		if got != 0 {
			t.Fatalf("limit %d reservation = %d, want 0", limit, got)
		}
	}
}

func TestLocalOnlyDefaultAllowsTwoColdRequests(t *testing.T) {
	resetTestState()
	raw, _ := json.Marshal(lifecycleRequest{SchemaVersion: 4, ConfigYAML: []byte("account_limits: {acct: 2, plus: 2}\nwarm_reserved_slots: 0\nwait_timeout: 1ms\nauthority: local\n")})
	if err := configure(raw); err != nil {
		t.Fatal(err)
	}
	for _, requestID := range []string{"cold-1", "cold-2"} {
		req, _ := json.Marshal(testRequestInterceptRequest{RequestID: requestID, AuthID: "plus"})
		_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: requestID}))
		if _, err := interceptAfter(req); err != nil {
			t.Fatalf("request %s rejected: %v", requestID, err)
		}
	}
	third, _ := json.Marshal(testRequestInterceptRequest{RequestID: "cold-3", AuthID: "plus"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "cold-3"}))
	out, err := interceptAfter(third)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var rejected pluginapi.RequestInterceptResponse
	_ = json.Unmarshal(env.Result, &rejected)
	if !rejected.Terminate {
		t.Fatal("third cold request unexpectedly succeeded")
	}
	completion, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: "cold-1", Outcome: pluginapi.RequestCompletionSucceeded})
	if _, err := complete(completion); err != nil {
		t.Fatal(err)
	}
	retry, _ := json.Marshal(testRequestInterceptRequest{RequestID: "cold-3", AuthID: "plus"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "cold-3"}))
	if _, err := interceptAfter(retry); err != nil {
		t.Fatalf("request after release rejected: %v", err)
	}
}

type snapshotBarrierAuthority struct {
	*localAuthority
	mu         sync.Mutex
	count      int
	barrierKey string
	ready      chan struct{}
	readyOnce  sync.Once
}

func (a *snapshotBarrierAuthority) Snapshot(ctx context.Context, key string, limit, reserved int) (Usage, error) {
	u, err := a.localAuthority.Snapshot(ctx, key, limit, reserved)
	if key != a.barrierKey {
		return u, err
	}
	a.mu.Lock()
	a.count++
	if a.count >= 2 {
		a.readyOnce.Do(func() { close(a.ready) })
	}
	ready := a.ready
	a.mu.Unlock()
	select {
	case <-ready:
		return u, err
	case <-ctx.Done():
		return Usage{}, ctx.Err()
	}
}

func TestConcurrentSchedulerPicksReserveAnotherAccountAfterRace(t *testing.T) {
	resetTestState()
	base := newLocalAuthority()
	a := &snapshotBarrierAuthority{localAuthority: base, barrierKey: accountKey("cpa", "b"), ready: make(chan struct{})}
	state.mu.Lock()
	state.authority = a
	state.cfg.AccountLimits = testAccountLimits(1)
	state.cfg.WarmReservedSlots = 0
	state.mu.Unlock()

	payloads := [][]byte{
		schedulerTestPayload(t, "race-1", pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "a"}, {ID: "b"}}}),
		schedulerTestPayload(t, "race-2", pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "a"}, {ID: "b"}}}),
	}
	type pickResult struct {
		id  string
		err error
	}
	results := make(chan pickResult, 2)
	for i := 0; i < 2; i++ {
		payload := payloads[i]
		go func() {
			out, err := schedulerPick(payload)
			if err != nil {
				results <- pickResult{err: err}
				return
			}
			var env envelope
			var picked pluginapi.SchedulerPickResponse
			if err := json.Unmarshal(out, &env); err != nil {
				results <- pickResult{err: err}
				return
			}
			if err := json.Unmarshal(env.Result, &picked); err != nil {
				results <- pickResult{err: err}
				return
			}
			results <- pickResult{id: picked.AuthID}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("scheduler picks failed: %v; %v", first.err, second.err)
	}
	if first.id == second.id || (first.id != "a" && first.id != "b") || (second.id != "a" && second.id != "b") {
		t.Fatalf("concurrent picks = %q, %q; want one reservation per account", first.id, second.id)
	}
	for _, id := range []string{"a", "b"} {
		u, err := base.Snapshot(context.Background(), accountKey("cpa", id), 1, 0)
		if err != nil || u.InFlight != 1 {
			t.Fatalf("account %s usage = %#v, err=%v; want one reserved slot", id, u, err)
		}
	}
	if err := releasePendingReservations(a); err != nil {
		t.Fatal(err)
	}
}

func TestSchedulerReservationTransfersToRequestAndReleasesOnCompletion(t *testing.T) {
	resetTestState()
	a := state.authority
	payload := schedulerTestPayload(t, "reserved-request", pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "acct"}}})
	out, err := schedulerPick(payload)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	var picked pluginapi.SchedulerPickResponse
	_ = json.Unmarshal(out, &env)
	_ = json.Unmarshal(env.Result, &picked)
	if picked.AuthID != "acct" {
		t.Fatalf("picked auth = %q", picked.AuthID)
	}
	state.mu.Lock()
	reserved := state.pending["reserved-request"].lease
	state.mu.Unlock()
	request, _ := json.Marshal(testRequestInterceptRequest{RequestID: "reserved-request", Metadata: map[string]any{"selected_auth_id": "acct"}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "reserved-request"}))
	if _, err := interceptAfter(request); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	tracked := state.requests["reserved-request"].lease
	pendingCount := pendingReservationCountLocked()
	state.mu.Unlock()
	if tracked.Token != reserved.Token || pendingCount != 0 {
		t.Fatalf("reservation transfer = %q, pending=%d; want %q, 0", tracked.Token, pendingCount, reserved.Token)
	}
	usage, err := a.Snapshot(context.Background(), accountKey("cpa", "acct"), 2, 0)
	if err != nil || usage.InFlight != 1 {
		t.Fatalf("usage after transfer = %#v, err=%v", usage, err)
	}
	completion, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: "reserved-request"})
	if _, err := complete(completion); err != nil {
		t.Fatal(err)
	}
	usage, err = a.Snapshot(context.Background(), accountKey("cpa", "acct"), 2, 0)
	if err != nil || usage.InFlight != 0 {
		t.Fatalf("usage after completion = %#v, err=%v", usage, err)
	}
}

func TestSchedulerFallbackReservationKeepsColdClass(t *testing.T) {
	resetTestState()
	state.mu.Lock()
	state.cfg.AccountLimits = testAccountLimits(2)
	state.cfg.WarmReservedSlots = 1
	state.mu.Unlock()
	payload := schedulerTestPayload(t, "cold-fallback", pluginapi.SchedulerPickRequest{
		Options:    pluginapi.SchedulerOptions{Metadata: map[string]any{"pinned_auth_id": "unavailable"}},
		Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "acct"}},
	})
	if _, err := schedulerPick(payload); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	reserved := state.pending["cold-fallback"].lease
	state.mu.Unlock()
	if reserved.Class != classCold {
		t.Fatalf("fallback reservation class = %v, want cold", reserved.Class)
	}
	request, _ := json.Marshal(testRequestInterceptRequest{RequestID: "cold-fallback", AuthID: "acct", Metadata: map[string]any{"pinned_auth_id": "unavailable", "selected_auth_id": "acct"}})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "cold-fallback"}))
	if _, err := interceptAfter(request); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	tracked := state.requests["cold-fallback"].lease
	state.mu.Unlock()
	if tracked.Token != reserved.Token || tracked.Class != classCold {
		t.Fatalf("post-auth lease = %#v, want cold reservation %#v", tracked, reserved)
	}
	usage, err := state.authority.Snapshot(context.Background(), accountKey("cpa", "acct"), 2, 1)
	if err != nil || usage.InFlight != 1 || usage.WarmFlight != 0 {
		t.Fatalf("fallback usage = %#v, err=%v", usage, err)
	}
}

func TestQuiesceReleasesUnclaimedSchedulerReservations(t *testing.T) {
	resetTestState()
	a := state.authority
	payload := schedulerTestPayload(t, "quiesce-reserved", pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "acct"}}})
	if _, err := schedulerPick(payload); err != nil {
		t.Fatal(err)
	}
	if err := quiesce(nil); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	remaining := pendingReservationCountLocked()
	state.mu.Unlock()
	usage, err := a.Snapshot(context.Background(), accountKey("cpa", "acct"), 2, 0)
	if remaining != 0 || err != nil || usage.InFlight != 0 {
		t.Fatalf("quiesce left reservation: pending=%d usage=%#v err=%v", remaining, usage, err)
	}
}

func TestConcurrentCallbacksSerializePerRequest(t *testing.T) {
	resetTestState()
	a := &countingAuthority{localAuthority: newLocalAuthority()}
	state.mu.Lock()
	state.authority = a
	state.mu.Unlock()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "concurrent", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "concurrent"}))
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = interceptAfter(raw) }()
	}
	wg.Wait()
	a.mu.Lock()
	gotAcquire, gotRelease := a.acquires, a.releases
	a.mu.Unlock()
	if gotAcquire != 1 || gotRelease != 0 {
		t.Fatalf("duplicate callbacks acquire/release = %d/%d, want 1/0", gotAcquire, gotRelease)
	}
	completion, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: "concurrent"})
	_, _ = complete(completion)
	a.mu.Lock()
	gotRelease = a.releases
	a.mu.Unlock()
	if gotRelease != 1 {
		t.Fatalf("completion releases = %d, want 1", gotRelease)
	}
}

func TestCompletionTombstonePreventsLateAcquire(t *testing.T) {
	resetTestState()
	a := &countingAuthority{localAuthority: newLocalAuthority()}
	state.mu.Lock()
	state.authority = a
	state.mu.Unlock()
	completion, _ := json.Marshal(pluginapi.RequestCompletion{RequestID: "late"})
	if _, err := complete(completion); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "late", AuthID: "acct"})
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	got := a.acquires
	a.mu.Unlock()
	if got != 0 {
		t.Fatalf("late callback acquired %d leases", got)
	}
}

func TestCompletedRequestsAreReclaimedImmediately(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "finished"}))
	finishForTest(t, "finished")
	state.mu.Lock()
	count := len(state.requests)
	state.mu.Unlock()
	if count != 0 {
		t.Fatalf("completed records retained: %d", count)
	}
	if response := afterForTest(t, "finished", "acct"); !response.Terminate {
		t.Fatal("late post-auth recreated a completed lifecycle")
	}
}

func TestShutdownMarksRequestsTerminalAndRejectsAdmission(t *testing.T) {
	resetTestState()
	a := &countingAuthority{localAuthority: newLocalAuthority()}
	state.mu.Lock()
	state.authority = a
	state.mu.Unlock()
	raw, _ := json.Marshal(testRequestInterceptRequest{RequestID: "shutdown", AuthID: "acct"})
	_, _ = interceptBefore(mustJSON(pluginapi.RequestInterceptRequest{RequestID: "shutdown"}))
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	cliproxyPluginShutdown()
	if _, err := interceptAfter(raw); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	acquires, releases := a.acquires, a.releases
	a.mu.Unlock()
	if acquires != 1 || releases != 1 {
		t.Fatalf("shutdown acquire/release = %d/%d, want 1/1", acquires, releases)
	}
}
