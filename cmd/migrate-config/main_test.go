package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestOfflineMigrationBacksUpBeforeReplacingAndCheckNeverWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := []byte("port: 8317\nplugins:\n  configs:\n    cpa-account-concurrency:\n      account_limits: {a: 6}\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(path, true); err != nil {
		t.Fatal(err)
	}
	unchanged, _ := os.ReadFile(path)
	if !bytes.Equal(raw, unchanged) {
		t.Fatal("check modified config")
	}
	if err := run(path, false); err != nil {
		t.Fatal(err)
	}
	backups, _ := filepath.Glob(path + ".before-*.bak")
	if len(backups) != 1 {
		t.Fatalf("backups=%v", backups)
	}
	backup, _ := os.ReadFile(backups[0])
	if !bytes.Equal(raw, backup) {
		t.Fatal("backup differs from original")
	}
	updated, _ := os.ReadFile(path)
	if !bytes.Contains(updated, []byte("cpa-account-concurrency-impace:")) {
		t.Fatal("ID not migrated")
	}
	if err := run(path, false); err != nil {
		t.Fatal(err)
	}
	backups, _ = filepath.Glob(path + ".before-*.bak")
	if len(backups) != 1 {
		t.Fatal("second run created another backup")
	}
}

func TestOfflineMigrationRejectsAdditionalDocumentsBeforeWriting(t *testing.T) {
	for _, check := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		raw := []byte("plugins:\n  configs:\n    cpa-account-concurrency: {account_limits: {a: 2}}\n---\nother_document: DO_NOT_DROP\n")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := run(path, check); err == nil {
			t.Fatalf("multi-document YAML accepted with check=%v", check)
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("rejected migration modified original file: %v", err)
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil || len(entries) != 1 {
			t.Fatalf("rejected migration created backup or temporary files: %v, %v", entries, err)
		}
	}
}

func TestOfflineMigrationRejectsInheritedConfigurationBeforeWriting(t *testing.T) {
	for name, raw := range map[string]string{
		"conflict":          "defaults: &defaults\n  cpa-account-concurrency-impace: {account_limits: {keep: 7}}\nplugins:\n  configs:\n    <<: *defaults\n    cpa-account-concurrency: {account_limits: {old: 1}}\n",
		"inherited old ID":  "defaults: &defaults\n  cpa-account-concurrency: {account_limits: {old: 1}}\nplugins:\n  configs:\n    <<: *defaults\n",
		"inherited plugins": "defaults: &defaults\n  plugins:\n    configs:\n      cpa-account-concurrency: {account_limits: {old: 1}}\n<<: *defaults\n",
	} {
		t.Run(name, func(t *testing.T) {
			for _, check := range []bool{true, false} {
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
				if err := run(path, check); err == nil {
					t.Fatalf("inherited configuration accepted with check=%v", check)
				}
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, []byte(raw)) {
					t.Fatalf("refused migration changed original config: %v", err)
				}
				entries, err := os.ReadDir(filepath.Dir(path))
				if err != nil || len(entries) != 1 {
					t.Fatalf("refused migration created backup or temporary files: %v, %v", entries, err)
				}
			}
		})
	}
}
