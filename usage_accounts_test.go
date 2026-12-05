package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func usageHostFixture(t *testing.T, files []pluginapi.HostAuthFileEntry, runtime []runtimeAccount) {
	t.Helper()
	oldFiles, oldRuntime := hostAuthInvoker, hostRuntimeAuthInvoker
	t.Cleanup(func() { hostAuthInvoker, hostRuntimeAuthInvoker = oldFiles, oldRuntime; resetTestState() })
	if files == nil {
		files = []pluginapi.HostAuthFileEntry{}
	}
	if runtime == nil {
		runtime = []runtimeAccount{}
	}
	hostAuthInvoker = func() hostAuthListCallResult {
		return hostAuthListCallResult{raw: mustJSON(envelope{OK: true, Result: mustJSON(hostAuthListResponse{Files: files})})}
	}
	hostRuntimeAuthInvoker = func() hostAuthListCallResult {
		return hostAuthListCallResult{raw: mustJSON(envelope{OK: true, Result: mustJSON(map[string]any{"credentials": runtime})})}
	}
}

func usageByAuthKey(snapshot concurrencySnapshot, id string) (AccountUsage, bool) {
	for _, account := range snapshot.Accounts {
		if account.Key == accountKey("cpa", id) {
			return account, true
		}
	}
	return AccountUsage{}, false
}

func TestProviderUsageShowsConfiguredIdleAndActiveKeysWithoutAuthFiles(t *testing.T) {
	resetTestState()
	usageHostFixture(t, []pluginapi.HostAuthFileEntry{{ID: "file", Name: "oauth.json"}}, []runtimeAccount{
		{ID: "provider-A", AuthIndex: "idx-a", Provider: "codex"},
		{ID: "provider-B", AuthIndex: "idx-b", Provider: "codex"},
		{ID: "not-configured", AuthIndex: "idx-other", Provider: "codex"},
	})
	state.cfg.AccountLimits, state.cfg.WarmReservedSlots = accountLimits{"file": 4, "provider-A": 2, "provider-B": 3}, 1
	authority := state.authority
	lease, err := authority.TryAcquire(context.Background(), accountKey("cpa", "provider-A"), 2, 1, classWarm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authority.Release(context.Background(), lease) })
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || snapshot.MetadataWarning != "" || len(snapshot.Accounts) != 3 || snapshot.Summary.Total.InFlight != 1 || snapshot.Summary.Total.Limit != 9 || snapshot.Summary.WarmReserved.InFlight != 1 || snapshot.Summary.WarmReserved.Reserved != 3 {
		t.Fatalf("provider keys omitted or miscounted: %#v", snapshot)
	}
	a, okA := usageByAuthKey(snapshot, "provider-A")
	b, okB := usageByAuthKey(snapshot, "provider-B")
	if !okA || !okB || a.InFlight != 1 || a.AuthID != "provider-A" || a.AuthIndex != "idx-a" || a.Availability != "unknown" || b.InFlight != 0 || b.Limit != 3 || b.Availability != "unknown" {
		t.Fatalf("active/idle provider usage=%#v %#v", a, b)
	}
	if _, exists := usageByAuthKey(snapshot, "not-configured"); exists {
		t.Fatal("unconfigured runtime account entered the summary")
	}
	if err := authority.Release(context.Background(), lease); err != nil {
		t.Fatal(err)
	}
	idle := readConcurrencySnapshot(context.Background())
	if len(idle.Accounts) != 3 || idle.Summary.Total.InFlight != 0 || idle.Summary.Total.Limit != 9 {
		t.Fatalf("idle provider rows disappeared: %#v", idle)
	}
}

func TestConfiguredUsageAlwaysExposesDiagnosticIdentity(t *testing.T) {
	resetTestState()
	usageHostFixture(t, []pluginapi.HostAuthFileEntry{
		{ID: "file", Name: "oauth.json", Status: "active"},
		{ID: "disabled", Name: "disabled.json", Disabled: true},
	}, []runtimeAccount{{ID: "runtime", AuthIndex: "idx-runtime", Provider: "codex"}})
	configureAccountLimits(t, "account_limits: {file: 2, disabled: 2, runtime: 2, missing: 2}\n")
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || len(snapshot.Accounts) != 4 {
		t.Fatalf("configured rows missing: %#v", snapshot)
	}
	for id, availability := range map[string]string{"file": "available", "disabled": "disabled", "runtime": "unknown", "missing": "unmatched"} {
		row, found := usageByAuthKey(snapshot, id)
		if !found || row.AuthID != id || row.Availability != availability {
			t.Errorf("diagnostic identity or status incorrect for %s: %#v", id, row)
		}
		if id != "runtime" && row.AuthIndex != "" {
			t.Errorf("unverified runtime index supplied for %s: %#v", id, row)
		}
	}
}

func TestUsageMetadataFailuresNeverEraseConfiguredOccupancyOrClaimAvailability(t *testing.T) {
	resetTestState()
	usageHostFixture(t, nil, nil)
	state.cfg.AccountLimits = accountLimits{"provider": 2}
	hostAuthInvoker = func() hostAuthListCallResult { return hostAuthListCallResult{code: 1} }
	hostRuntimeAuthInvoker = func() hostAuthListCallResult {
		return hostAuthListCallResult{raw: []byte(`{"ok":false,"error":{"message":"sensitive-host-error"}}`)}
	}
	authority := state.authority
	lease, err := authority.TryAcquire(context.Background(), accountKey("cpa", "provider"), 2, 1, classWarm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authority.Release(context.Background(), lease) })
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || snapshot.AuthorityState != "available" || snapshot.MetadataWarning == "" || len(snapshot.Accounts) != 1 || snapshot.Summary.Total.InFlight != 1 || snapshot.Accounts[0].Availability != "unknown" {
		t.Fatalf("metadata failure corrupted counter data: %#v", snapshot)
	}
	raw, _ := json.Marshal(snapshot)
	if strings.Contains(string(raw), "sensitive-host-error") {
		t.Fatalf("host error was disclosed: %s", raw)
	}
}

func TestUsageSkipsRuntimeLookupWhenAllConfiguredAccountsHaveFileStatus(t *testing.T) {
	resetTestState()
	usageHostFixture(t, []pluginapi.HostAuthFileEntry{{ID: "file", Name: "oauth.json", Disabled: true}}, nil)
	state.cfg.AccountLimits = accountLimits{"file": 2}
	hostRuntimeAuthInvoker = func() hostAuthListCallResult {
		t.Error("unnecessary runtime metadata lookup")
		return hostAuthListCallResult{code: 1}
	}
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || len(snapshot.Accounts) != 1 || snapshot.Accounts[0].Availability != "disabled" || snapshot.Summary.Total.Limit != 2 {
		t.Fatalf("disabled configured row hidden: %#v", snapshot)
	}
}

func TestUsageAuthFileMetadataExposesOnlyUnambiguousIndexes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   []pluginapi.HostAuthFileEntry
		runtime []runtimeAccount
		limits  accountLimits
		want    map[string]string
	}{
		{"file index", []pluginapi.HostAuthFileEntry{{ID: "file", AuthIndex: " idx-file ", Name: "provider"}}, nil,
			accountLimits{"file": 2}, map[string]string{"file": "idx-file"}},
		{"duplicate file index", []pluginapi.HostAuthFileEntry{{ID: "file", AuthIndex: "same"}, {ID: "other", AuthIndex: "same"}}, nil,
			accountLimits{"file": 2}, map[string]string{"file": ""}},
		{"same identity in both sources", []pluginapi.HostAuthFileEntry{{ID: "file", AuthIndex: "idx-file"}},
			[]runtimeAccount{{ID: "file", AuthIndex: "idx-file"}, {ID: "runtime", AuthIndex: "idx-runtime"}},
			accountLimits{"file": 2, "runtime": 2}, map[string]string{"file": "idx-file", "runtime": "idx-runtime"}},
		{"conflict across sources", []pluginapi.HostAuthFileEntry{{ID: "file", AuthIndex: "same"}},
			[]runtimeAccount{{ID: "runtime", AuthIndex: "same"}},
			accountLimits{"file": 2, "runtime": 2}, map[string]string{"file": "", "runtime": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetTestState()
			usageHostFixture(t, tc.files, tc.runtime)
			state.cfg.AccountLimits = tc.limits
			snapshot := readConcurrencySnapshot(context.Background())
			if snapshot.Stale || len(snapshot.Accounts) != len(tc.want) {
				t.Fatalf("configured rows lost: %#v", snapshot)
			}
			for id, index := range tc.want {
				row, found := usageByAuthKey(snapshot, id)
				if !found || row.AuthID != id || row.AuthIndex != index || row.Limit != 2 {
					t.Errorf("%s: identity/index incorrect: %#v, want index %q", id, row, index)
				}
			}
		})
	}
}

func TestUsageRetainsUnmatchedConfiguredIDsWithoutPretendingTheyAreAvailable(t *testing.T) {
	resetTestState()
	usageHostFixture(t, nil, nil)
	state.cfg.AccountLimits = accountLimits{"removed": 2}
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || snapshot.MetadataWarning != "" || len(snapshot.Accounts) != 1 || snapshot.Accounts[0].Availability != "unmatched" || snapshot.Accounts[0].InFlight != 0 || snapshot.Accounts[0].Limit != 2 {
		t.Fatalf("unmatched configured account=%#v", snapshot)
	}
}

func TestUsageWithholdsAmbiguousNameIndexesWithoutDroppingRuntimeCounters(t *testing.T) {
	resetTestState()
	usageHostFixture(t, nil, []runtimeAccount{{ID: "provider-A", AuthIndex: "same"}, {ID: "provider-B", AuthIndex: "same"}})
	state.cfg.AccountLimits = accountLimits{"provider-A": 2}
	snapshot := readConcurrencySnapshot(context.Background())
	if len(snapshot.Accounts) != 1 || snapshot.Accounts[0].AuthID != "provider-A" || snapshot.Accounts[0].AuthIndex != "" || snapshot.Accounts[0].Limit != 2 {
		t.Fatalf("ambiguous index permitted a guessed connection label: %#v", snapshot)
	}
}

func TestEmptyUsagePolicyDoesNotQueryHostMetadata(t *testing.T) {
	resetTestState()
	usageHostFixture(t, nil, nil)
	state.cfg.AccountLimits = accountLimits{}
	hostAuthInvoker = func() hostAuthListCallResult {
		t.Error("empty policy queried file metadata")
		return hostAuthListCallResult{}
	}
	hostRuntimeAuthInvoker = func() hostAuthListCallResult {
		t.Error("empty policy queried runtime metadata")
		return hostAuthListCallResult{}
	}
	snapshot := readConcurrencySnapshot(context.Background())
	if snapshot.Stale || len(snapshot.Accounts) != 0 || snapshot.Summary.Total.Limit != 0 || snapshot.Summary.Total.InFlight != 0 {
		t.Fatalf("empty policy=%#v", snapshot)
	}
}

func TestProviderUsageFollowsLimitChangesWithoutResettingActiveCounters(t *testing.T) {
	resetTestState()
	usageHostFixture(t, nil, []runtimeAccount{{ID: "provider-A", AuthIndex: "idx-a"}, {ID: "provider-B", AuthIndex: "idx-b"}})
	configureAccountLimits(t, "account_limits: {provider-A: 3, provider-B: 2}\nwarm_reserved_slots: 0\n")
	for _, request := range []struct{ id, account string }{{"a1", "provider-A"}, {"a2", "provider-A"}, {"b1", "provider-B"}} {
		if response := accountLimitAdmission(t, request.id, request.account); response.Terminate {
			t.Fatalf("fixture request rejected: %#v", response)
		}
	}
	configureAccountLimits(t, "account_limits: {provider-A: 1, provider-B: 4}\nwarm_reserved_slots: 0\n")
	snapshot := readConcurrencySnapshot(context.Background())
	a, _ := usageByAuthKey(snapshot, "provider-A")
	b, _ := usageByAuthKey(snapshot, "provider-B")
	if a.InFlight != 2 || a.Limit != 1 || b.InFlight != 1 || b.Limit != 4 || snapshot.Summary.Total.InFlight != 3 || snapshot.Summary.Total.Limit != 5 {
		t.Fatalf("limit update reset or mixed occupancy: %#v", snapshot)
	}
	configureAccountLimits(t, "account_limits: {provider-B: 4}\nwarm_reserved_slots: 0\n")
	snapshot = readConcurrencySnapshot(context.Background())
	if len(snapshot.Accounts) != 1 || snapshot.Summary.Total.InFlight != 1 || snapshot.Summary.Total.Limit != 4 {
		t.Fatalf("removed limit still in configured summary: %#v", snapshot)
	}
	for _, id := range []string{"a1", "a2", "b1"} {
		if _, err := complete(mustJSON(pluginapi.RequestCompletion{RequestID: id})); err != nil {
			t.Fatal(err)
		}
	}
	snapshot = readConcurrencySnapshot(context.Background())
	if len(snapshot.Accounts) != 1 || snapshot.Accounts[0].InFlight != 0 {
		t.Fatalf("completed idle account disappeared: %#v", snapshot)
	}
}

type failedUsageSnapshot struct{ Authority }

func (failedUsageSnapshot) Snapshot(context.Context, string, int, int) (Usage, error) {
	return Usage{}, ErrAuthorityUnavailable
}

func TestUsageCounterFailureCannotBecomeAValidZeroSummary(t *testing.T) {
	resetTestState()
	usageHostFixture(t, nil, nil)
	state.cfg.AccountLimits = accountLimits{"provider": 2}
	state.authority = failedUsageSnapshot{state.authority}
	snapshot := readConcurrencySnapshot(context.Background())
	if !snapshot.Stale || snapshot.AuthorityState != "unavailable" || snapshot.Error == "" || len(snapshot.Accounts) != 0 {
		t.Fatalf("counter failure reported as valid idle data: %#v", snapshot)
	}
}
