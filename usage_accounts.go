package main

import (
	"context"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// configuredAccountSnapshots reads real local counters for every configured ID,
// including idle, unavailable and no-longer-listed credentials. Host metadata
// supplies labels and status only; its absence must never hide local occupancy.
func configuredAccountSnapshots(ctx context.Context, authority Authority, cfg pluginConfig) ([]AccountUsage, Usage, string, error) {
	ids := make([]string, 0, len(cfg.AccountLimits))
	for id := range cfg.AccountLimits {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	accounts := make([]AccountUsage, 0, len(ids))
	var total Usage
	total.Limit, total.Reserved = cfg.MaxConcurrency, cfg.WarmReservedSlots
	if len(ids) == 0 {
		return accounts, total, "", nil
	}
	readCtx, cancel := ensureAuthorityContext(ctx)
	defer cancel()
	for _, id := range ids {
		limit, key := cfg.limitFor(id), accountKey("cpa", id)
		u, err := authority.Snapshot(readCtx, key, limit, cfg.WarmReservedSlots)
		if err != nil {
			return nil, Usage{}, "", err
		}
		accounts = append(accounts, AccountUsage{Key: key, AuthID: id, Label: id, Limit: limit, Reserved: cfg.WarmReservedSlots,
			InFlight: u.InFlight, WarmFlight: u.WarmFlight, Availability: "unmatched"})
		total.InFlight += u.InFlight
		total.WarmFlight += u.WarmFlight
	}
	files, fileErr := hostAuthFiles()
	byID := make(map[string]pluginapi.HostAuthFileEntry, len(files))
	// An index may appear in both host sources for the same runtime identity.
	// Only a different identity makes it ambiguous, even if it is not limited.
	indexOwners := make(map[string]string)
	recordIndex := func(index, id string) {
		index = strings.TrimSpace(index)
		if index == "" {
			return
		}
		if owner, exists := indexOwners[index]; exists && owner != id {
			indexOwners[index] = ""
		} else if !exists {
			indexOwners[index] = id
		}
	}
	for _, entry := range files {
		id := hostAuthEntryID(entry)
		if id == "" {
			fileErr = ErrAuthorityUnavailable
			continue
		}
		byID[id] = entry
		recordIndex(entry.AuthIndex, id)
	}
	needsRuntime := false
	for _, id := range ids {
		if _, exists := byID[id]; !exists {
			needsRuntime = true
			break
		}
	}
	runtimeByID := make(map[string]runtimeAccount)
	var runtimeErr error
	if needsRuntime {
		var runtime []runtimeAccount
		runtime, runtimeErr = hostRuntimeAccounts()
		for _, entry := range runtime {
			runtimeByID[entry.ID] = entry
			recordIndex(entry.AuthIndex, entry.ID)
		}
	}
	for i, id := range ids {
		row := &accounts[i]
		if entry, exists := byID[id]; exists {
			if index := strings.TrimSpace(entry.AuthIndex); index != "" && indexOwners[index] == id {
				row.AuthIndex = index
			}
			row.Label = strings.TrimSpace(entry.Email)
			if row.Label == "" {
				row.Label = strings.TrimSpace(entry.Name)
			}
			if row.Label == "" {
				row.Label = "Account"
			}
			switch {
			case entry.Disabled || strings.EqualFold(strings.TrimSpace(entry.Status), "disabled"):
				row.Availability = "disabled"
			case authEntryUnavailable(entry):
				row.Availability = "unavailable"
			default:
				row.Availability = "available"
			}
		} else if entry, exists := runtimeByID[id]; exists {
			if index := strings.TrimSpace(entry.AuthIndex); index != "" && indexOwners[index] == id {
				row.AuthIndex = index
			}
			row.Availability = "unknown"
			if entry.Provider != "" {
				row.Label = entry.Provider + " · " + id
			}
		} else if fileErr != nil || runtimeErr != nil {
			row.Availability = "unknown"
		}
	}
	warning := ""
	if fileErr != nil || runtimeErr != nil {
		warning = "账号名称或可用状态未能完整核实；本地占用与配置上限仍正常读取。"
	}
	return accounts, total, warning, nil
}
