package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestRuntimeAccountsReportsRealIDsWithoutCredentialOrModelPayloads(t *testing.T) {
	resetTestState()
	old := hostRuntimeAuthInvoker
	t.Cleanup(func() { hostRuntimeAuthInvoker = old; resetTestState() })
	hostRuntimeAuthInvoker = func() hostAuthListCallResult {
		return hostAuthListCallResult{raw: []byte(`{"ok":true,"result":{"credentials":[
			{"id":" runtime-B ","auth_index":" idx-B ","provider":" codex ","models":["model-to-omit"],"api_key":"secret-to-omit"},
			{"id":"runtime-A","auth_index":"idx-A","provider":"claude"},
			{"id":"runtime-B","auth_index":"idx-B","provider":"codex"}]}}`)}
	}
	registered := false
	for _, route := range managementRegistrationResponse().Routes {
		if route.Method == http.MethodGet && route.Path == runtimeAccountsPath {
			registered = true
		}
	}
	if !registered {
		t.Fatal("runtime account lookup is not registered")
	}
	for _, prefix := range []string{"", "/v0/management", "/v8/management"} {
		response, err := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{Method: http.MethodGet, Path: prefix + runtimeAccountsPath})
		if err != nil || response.StatusCode != http.StatusOK || response.Headers.Get("Cache-Control") != "no-store" {
			t.Fatalf("response=%#v err=%v", response, err)
		}
		want := `{"accounts":[{"id":"runtime-A","auth_index":"idx-A","provider":"claude"},{"id":"runtime-B","auth_index":"idx-B","provider":"codex"}]}`
		if string(response.Body) != want {
			t.Fatalf("unexpected runtime metadata: %s", response.Body)
		}
	}
	response, _ := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{Method: http.MethodPost, Path: runtimeAccountsPath})
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatal("runtime account index accepted a write")
	}
}

func TestRuntimeAccountsFailuresAreExplicitAndDoNotExposeHostErrors(t *testing.T) {
	resetTestState()
	old := hostRuntimeAuthInvoker
	t.Cleanup(func() { hostRuntimeAuthInvoker = old; resetTestState() })
	for _, result := range []hostAuthListCallResult{
		{code: 7}, {raw: []byte(`not-json`)},
		{raw: []byte(`{"ok":false,"error":{"message":"secret-to-omit"}}`)},
		{raw: []byte(`{"ok":true,"result":{}}`)},
		{raw: []byte(`{"ok":true,"result":{"credentials":[{"id":"missing-index"}]}}`)},
		{raw: []byte(`{"ok":true,"result":{"credentials":[{"id":"a","auth_index":"1"},{"id":"a","auth_index":"2"}]}}`)},
	} {
		hostRuntimeAuthInvoker = func() hostAuthListCallResult { return result }
		response, err := runtimeAccountsManagementResponse()
		if err != nil || response.StatusCode != http.StatusServiceUnavailable || string(response.Body) != `{"error":"runtime_account_index_unavailable"}` {
			t.Fatalf("failure response=%#v err=%v", response, err)
		}
	}
	hostRuntimeAuthInvoker = func() hostAuthListCallResult {
		return hostAuthListCallResult{raw: []byte(`{"ok":true,"result":{"credentials":[]}}`)}
	}
	response, _ := runtimeAccountsManagementResponse()
	if string(response.Body) != `{"accounts":[]}` {
		t.Fatalf("empty index=%s", response.Body)
	}
}

func TestRuntimeAccountsPreservesAmbiguousIndexesForTheEditorToReject(t *testing.T) {
	resetTestState()
	old := hostRuntimeAuthInvoker
	t.Cleanup(func() { hostRuntimeAuthInvoker = old; resetTestState() })
	hostRuntimeAuthInvoker = func() hostAuthListCallResult {
		return hostAuthListCallResult{raw: []byte(`{"ok":true,"result":{"credentials":[{"id":"a","auth_index":"same"},{"id":"b","auth_index":"same"}]}}`)}
	}
	accounts, err := hostRuntimeAccounts()
	if err != nil || len(accounts) != 2 || accounts[0].ID == accounts[1].ID {
		t.Fatalf("ambiguous identities were collapsed: %#v %v", accounts, err)
	}
}

func TestRuntimeAccountsSharesTheBoundedCallbackAndShutdownFence(t *testing.T) {
	resetTestState()
	old, timeout := hostRuntimeAuthInvoker, hostAuthTimeout
	release, started := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { hostRuntimeAuthInvoker, hostAuthTimeout = old, timeout; resetTestState() })
	hostAuthTimeout = 5 * time.Millisecond
	hostRuntimeAuthInvoker = func() hostAuthListCallResult {
		close(started)
		<-release
		return hostAuthListCallResult{raw: []byte(`{"ok":true,"result":{"credentials":[]}}`)}
	}
	defer func() { close(release); retireHostAuthWorker() }()
	_, err := hostRuntimeAccounts()
	<-started
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("unbounded callback: %v", err)
	}
	if _, err := hostAuthMetadata(); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("auth listing started a second worker: %v", err)
	}
	hostAuthCallState.mu.Lock()
	workers := hostAuthCallState.activeWorkers
	hostAuthCallState.mu.Unlock()
	if workers != 1 {
		t.Fatalf("workers=%d", workers)
	}
}
