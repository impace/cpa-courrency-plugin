package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const runtimeAccountsPath = "/plugins/" + pluginID + "/runtime-accounts"

// CPA v8 exposes this read-only callback even for config-backed credentials
// omitted by host.auth.list. Keep the v7 SDK dependency for older hosts; an
// unsupported callback produces an explicit unavailable response, never a guess.
var hostRuntimeAuthInvoker = func() hostAuthListCallResult {
	return invokeHostAuthMetadata("host.auth.models")
}

type runtimeAccount struct {
	ID        string `json:"id"`
	AuthIndex string `json:"auth_index"`
	Provider  string `json:"provider"`
}

func hostRuntimeAccounts() ([]runtimeAccount, error) {
	raw, err := callHostAuthMetadata(hostRuntimeAuthInvoker)
	if err != nil {
		return nil, err
	}
	var listed struct {
		Credentials []runtimeAccount `json:"credentials"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil || listed.Credentials == nil {
		return nil, errors.New("host runtime account index unavailable")
	}
	accounts := make([]runtimeAccount, 0, len(listed.Credentials))
	seen := make(map[string]string, len(listed.Credentials))
	for _, account := range listed.Credentials {
		account.ID = strings.TrimSpace(account.ID)
		account.AuthIndex = strings.TrimSpace(account.AuthIndex)
		account.Provider = strings.TrimSpace(account.Provider)
		if account.ID == "" || account.AuthIndex == "" {
			return nil, errors.New("host runtime account index contains an invalid identity")
		}
		if index, exists := seen[account.ID]; exists {
			if index != account.AuthIndex {
				return nil, errors.New("host runtime account index contains conflicting identities")
			}
			continue
		}
		seen[account.ID] = account.AuthIndex
		accounts = append(accounts, account)
	}
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].ID < accounts[j].ID })
	return accounts, nil
}

func runtimeAccountsManagementResponse() (pluginapi.ManagementResponse, error) {
	accounts, err := hostRuntimeAccounts()
	status := http.StatusOK
	var payload any = struct {
		Accounts []runtimeAccount `json:"accounts"`
	}{Accounts: accounts}
	if err != nil {
		status = http.StatusServiceUnavailable
		payload = map[string]string{"error": "runtime_account_index_unavailable"}
	}
	body, marshalErr := json.Marshal(payload)
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}},
		Body:       body,
	}, marshalErr
}
