package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestRuntimeConfigReportsTheAppliedPolicy(t *testing.T) {
	resetTestState()
	t.Cleanup(resetTestState)
	configureAccountLimits(t, "account_limits: {runtime-A: 6}\nwarm_reserved_slots: 1\n")
	if err := configure(mustJSON(lifecycleRequest{ConfigYAML: []byte("account_limits: {runtime-A: 0}\n")})); err == nil {
		t.Fatal("invalid policy replaced runtime configuration")
	}
	for _, path := range []string{runtimeConfigPath, "/v0/management" + runtimeConfigPath} {
		t.Run(path, func(t *testing.T) {
			response, err := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{Method: http.MethodGet, Path: path})
			if err != nil {
				t.Fatal(err)
			}
			var runtime struct {
				PluginID string         `json:"plugin_id"`
				Ready    bool           `json:"ready"`
				Enabled  bool           `json:"enabled"`
				Limits   map[string]int `json:"account_limits"`
				Reserved int            `json:"warm_reserved_slots"`
			}
			if err := json.Unmarshal(response.Body, &runtime); err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusOK || response.Headers.Get("Cache-Control") != "no-store" || runtime.PluginID != pluginID || !runtime.Ready || !runtime.Enabled || runtime.Limits["runtime-A"] != 6 || runtime.Reserved != 1 {
				t.Fatalf("runtime config does not report successfully applied policy: %s", response.Body)
			}
		})
	}
}

func TestAccountLimitsEditorRegisteredAndServedAsStaticResource(t *testing.T) {
	found := false
	menuCount := 0
	for _, resource := range managementRegistrationResponse().Resources {
		if resource.Menu != "" {
			menuCount++
			if resource.Path != managementUIPath || resource.Menu != "账号并发控制" {
				t.Fatalf("unexpected plugin menu entry: %#v", resource)
			}
		}
		if resource.Path == accountLimitsUIPath {
			found = true
			if resource.Menu != "" {
				t.Fatal("account limit editor must use in-page navigation instead of a separate menu")
			}
		}
	}
	if menuCount != 1 {
		t.Fatalf("plugin menu count = %d, want one entry", menuCount)
	}
	if !found {
		t.Fatal("account limit editor is missing from registered resources")
	}
	for _, path := range []string{accountLimitsUIPath, "/v0/resource/plugins/" + pluginID + accountLimitsUIPath} {
		response, err := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{Method: http.MethodGet, Path: path})
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK || response.Headers.Get("Content-Type") != "text/html; charset=utf-8" || response.Headers.Get("Cache-Control") != "no-store" {
			t.Fatalf("resource response = %#v", response)
		}
		if string(response.Body) != accountLimitsHTML || !strings.Contains(string(response.Body), "<select") {
			t.Fatal("editor resource is missing or is not the embedded static page")
		}
	}
	response, err := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{Method: http.MethodPatch, Path: accountLimitsUIPath})
	if err != nil || response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("static resource accepted a configuration write: status=%d, err=%v", response.StatusCode, err)
	}
}

func TestManagementPagesServeEmbeddedStylesWithoutExternalAssets(t *testing.T) {
	for _, path := range []string{managementUIPath, accountLimitsUIPath} {
		t.Run(path, func(t *testing.T) {
			response, err := (managementHandler{}).HandleManagement(context.Background(), pluginapi.ManagementRequest{Method: http.MethodGet, Path: path})
			if err != nil {
				t.Fatal(err)
			}
			body := string(response.Body)
			if response.StatusCode != http.StatusOK || managementStyles == "" || !strings.Contains(body, managementStyles) || strings.Contains(body, "/* CPA_MANAGEMENT_STYLES */") {
				t.Fatal("management page did not embed its stylesheet")
			}
			if strings.Contains(body, "<link") || strings.Contains(body, "<script src=") {
				t.Fatal("management page requires an external frontend asset")
			}
			if managementProvidersScript == "" || !strings.Contains(body, managementProvidersScript) || strings.Contains(body, "/* CPA_MANAGEMENT_PROVIDERS */") {
				t.Fatal("management page did not embed the shared provider-name resolver")
			}
			if path == accountLimitsUIPath && (!strings.Contains(body, "同源脚本仍可读取") || !strings.Contains(body, "不撤销 CPA 服务端密钥")) {
				t.Fatal("management page omits the saved-key security warning")
			}
		})
	}
}
