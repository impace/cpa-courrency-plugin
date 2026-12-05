package configmigration

import (
	"bytes"
	"gopkg.in/yaml.v3"
	"strings"
	"testing"
)

func TestMigrationPreservesOtherSettingsAndIsIdempotent(t *testing.T) {
	raw := []byte("# keep comment\nport: 8317\nplugins:\n  configs:\n    other: {enabled: true}\n    cpa-account-concurrency:\n      enabled: true\n      priority: 100\n      account_limits: {runtime-A: 6}\n")
	out, changed, err := Migrate(raw)
	if err != nil || !changed {
		t.Fatalf("migrate: %v, changed=%v", err, changed)
	}
	var cfg map[string]any
	if err := yaml.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	configs := cfg["plugins"].(map[string]any)["configs"].(map[string]any)
	if _, ok := configs[OldID]; ok {
		t.Fatal("old ID remains")
	}
	plugin := configs[NewID].(map[string]any)
	if plugin["priority"] != 100 || plugin["account_limits"].(map[string]any)["runtime-A"] != 6 || configs["other"] == nil || !strings.Contains(string(out), "# keep comment") {
		t.Fatalf("settings lost: %s", out)
	}
	again, changed, err := Migrate(out)
	if err != nil || changed || !bytes.Equal(again, out) {
		t.Fatal("migration is not idempotent")
	}
}

func TestMigrationRefusesConflictingIDs(t *testing.T) {
	_, _, err := Migrate([]byte("plugins:\n  configs:\n    cpa-account-concurrency: {account_limits: {a: 1}}\n    cpa-account-concurrency-impace: {account_limits: {b: 3}}\n"))
	if err == nil {
		t.Fatal("conflicting installations were overwritten")
	}
}

func TestMigrationRejectsInheritedConfiguration(t *testing.T) {
	for name, raw := range map[string]string{
		"inherited new ID conflict": "defaults: &defaults\n  cpa-account-concurrency-impace: {account_limits: {keep: 7}}\nplugins:\n  configs:\n    <<: *defaults\n    cpa-account-concurrency: {account_limits: {old: 1}}\n",
		"configs merge":             "defaults: &defaults\n  cpa-account-concurrency: {account_limits: {old: 1}}\nplugins:\n  configs:\n    <<: *defaults\n",
		"plugins merge":             "defaults: &defaults\n  configs:\n    cpa-account-concurrency: {account_limits: {old: 1}}\nplugins:\n  <<: *defaults\n",
		"root merge":                "defaults: &defaults\n  plugins:\n    configs:\n      cpa-account-concurrency: {account_limits: {old: 1}}\n<<: *defaults\n",
		"merge sequence":            "one: &one\n  cpa-account-concurrency: {account_limits: {old: 1}}\ntwo: &two\n  cpa-account-concurrency-impace: {account_limits: {keep: 7}}\nplugins:\n  configs:\n    <<: [*one, *two]\n",
		"inline merge":              "plugins:\n  configs:\n    <<: {cpa-account-concurrency: {account_limits: {old: 1}}}\n",
		"configs alias":             "defaults: &defaults\n  cpa-account-concurrency: {account_limits: {old: 1}}\nplugins:\n  configs: *defaults\n",
		"plugins alias":             "defaults: &defaults\n  configs:\n    cpa-account-concurrency: {account_limits: {old: 1}}\nplugins: *defaults\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, changed, err := Migrate([]byte(raw))
			if err == nil || changed || out != nil {
				t.Fatalf("inherited configuration was not refused: changed=%v err=%v out=%q", changed, err, out)
			}
		})
	}
}

func TestMigrationPreservesUnrelatedMergesAndQuotedMergeKeys(t *testing.T) {
	raw := []byte("defaults: &defaults {timeout: 10}\nother: {<<: *defaults}\nplugins:\n  configs:\n    '<<': literal\n    cpa-account-concurrency: {account_limits: {a: 2}}\n")
	out, changed, err := Migrate(raw)
	if err != nil || !changed {
		t.Fatalf("unrelated merge rejected: changed=%v err=%v", changed, err)
	}
	var effective map[string]any
	if err := yaml.Unmarshal(out, &effective); err != nil {
		t.Fatal(err)
	}
	configs := effective["plugins"].(map[string]any)["configs"].(map[string]any)
	if effective["other"].(map[string]any)["timeout"] != 10 || configs["<<"] != "literal" || configs[NewID] == nil {
		t.Fatalf("unrelated YAML semantics changed: %s", out)
	}
}

func TestMigrationRejectsAdditionalYAMLDocuments(t *testing.T) {
	first := "plugins:\n  configs:\n    cpa-account-concurrency: {account_limits: {a: 2}}\n"
	for _, suffix := range []string{
		"---\nother_document: DO_NOT_DROP\n",
		"---\n",
		"...\n---\nother_document: DO_NOT_DROP\n",
		"---\ninvalid: [\n",
	} {
		t.Run(suffix, func(t *testing.T) {
			out, changed, err := Migrate([]byte(first + suffix))
			if err == nil || changed || out != nil {
				t.Fatalf("additional YAML document was not rejected: changed=%v, err=%v, out=%q", changed, err, out)
			}
		})
	}
	if _, changed, err := Migrate([]byte(first + "# trailing comment\n")); err != nil || !changed {
		t.Fatalf("single document with trailing comment rejected: changed=%v, err=%v", changed, err)
	}
}
