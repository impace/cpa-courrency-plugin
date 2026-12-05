package main

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

type accountLimits map[string]int

// yaml.v3 otherwise converts floats into ints by truncating them. Validate the
// original YAML type once at load time, including aliases and merged mappings.
func (limits *accountLimits) UnmarshalYAML(node *yaml.Node) error {
	var values map[string]yaml.Node
	if err := node.Decode(&values); err != nil {
		return err
	}
	decoded := make(accountLimits, len(values))
	for authID, value := range values {
		scalar := &value
		if scalar.Kind == yaml.AliasNode {
			scalar = scalar.Alias
		}
		if scalar == nil || scalar.Kind != yaml.ScalarNode || scalar.ShortTag() != "!!int" {
			return fmt.Errorf("account_limits[%q] must be an integer", authID)
		}
		var limit int
		if err := scalar.Decode(&limit); err != nil {
			return fmt.Errorf("account_limits[%q]: %w", authID, err)
		}
		decoded[authID] = limit
	}
	*limits = decoded
	return nil
}

// Configuration is normalized before publication and stays immutable while
// callbacks use it. Resolving an override needs no I/O, scan, or extra lock.
func (cfg pluginConfig) limitFor(authID string) int {
	if limit := cfg.AccountLimits[authID]; limit > 0 {
		return limit
	}
	return 0 // 未明确配置的账号不受本插件限制，也不占用本地租约。
}

func (cfg *pluginConfig) normalizeAccountLimits() error {
	if len(cfg.AccountLimits) == 0 {
		return nil
	}
	limits := make(map[string]int, len(cfg.AccountLimits))
	for rawID, limit := range cfg.AccountLimits {
		id := canonicalAuthID(rawID)
		if id == "" {
			return fmt.Errorf("account_limits keys must be non-empty CPA auth IDs")
		}
		if _, duplicate := limits[id]; duplicate {
			return fmt.Errorf("account_limits contains duplicate auth ID %q after trimming whitespace", id)
		}
		if limit < 1 {
			return fmt.Errorf("account_limits[%q] must be greater than zero", id)
		}
		if cfg.WarmReservedSlots >= limit {
			return fmt.Errorf("warm_reserved_slots must be less than account_limits[%q]", id)
		}
		limits[id] = limit
	}
	cfg.AccountLimits = limits
	return nil
}
