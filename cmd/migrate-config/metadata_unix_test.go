//go:build unix

package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOfflineMigrationPreservesUnixMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"ordinary", 0640},
		{"setuid", 0640 | os.ModeSetuid},
		{"setgid", 0640 | os.ModeSetgid},
		{"sticky", 0640 | os.ModeSticky},
		{"all special bits", 0640 | os.ModeSetuid | os.ModeSetgid | os.ModeSticky},
	} {
		t.Run(tc.name, func(t *testing.T) { testMigrationUnixMetadata(t, tc.mode) })
	}
}

func testMigrationUnixMetadata(t *testing.T, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := []byte("plugins:\n  configs:\n    cpa-account-concurrency: {account_limits: {a: 2}}\n")
	if err := os.WriteFile(path, raw, 0640); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		// Reproduce a root-run migration of a service account's configuration.
		if err := os.Chown(path, 12345, 12346); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want := before.Sys().(*syscall.Stat_t)
	const permissionBits = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if before.Mode()&permissionBits != mode {
		t.Skipf("fixture filesystem does not support mode %v (got %v)", mode, before.Mode())
	}
	if err := run(path, false); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(path + ".before-*.bak")
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups=%v, err=%v", backups, err)
	}
	for _, name := range append(backups, path) {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		got := info.Sys().(*syscall.Stat_t)
		if got.Uid != want.Uid || got.Gid != want.Gid || info.Mode()&permissionBits != before.Mode()&permissionBits {
			t.Errorf("%s: uid:gid=%d:%d mode=%v, want %d:%d mode=%v", name, got.Uid, got.Gid, info.Mode(), want.Uid, want.Gid, before.Mode())
		}
	}
}

func TestOfflineMigrationRefusesOwnershipChangeWhenUnprivileged(t *testing.T) {
	const helperPathEnv = "CPA_MIGRATION_OWNERSHIP_TEST_PATH"
	if path := os.Getenv(helperPathEnv); path != "" {
		if err := run(path, false); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("expected an ownership permission error, got %v", err)
		}
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("requires root to create another user's fixture and drop privileges")
	}
	dir, err := os.MkdirTemp("", "cpa-migration-ownership-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	raw := []byte("plugins:\n  configs:\n    cpa-account-concurrency: {account_limits: {a: 2}}\n")
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	// Copy the test executable out of Go's private build directory so the child
	// can run as an unprivileged user against only this synthetic configuration.
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	helper := filepath.Join(dir, "migration-test")
	target, err := os.OpenFile(helper, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0755)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(target, source)
	closeErr := target.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("copy helper: %v, close: %v", copyErr, closeErr)
	}
	if err := os.Chmod(helper, 0755); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(helper, "-test.run=^TestOfflineMigrationRefusesOwnershipChangeWhenUnprivileged$")
	child.Env = append(os.Environ(), helperPathEnv+"="+path)
	child.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("unprivileged migration: %v\n%s", err, output)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("failed migration modified original content: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	owner := info.Sys().(*syscall.Stat_t)
	if owner.Uid != 0 || info.Mode().Perm() != 0644 {
		t.Fatalf("failed migration modified original metadata: uid=%d, mode=%v", owner.Uid, info.Mode().Perm())
	}
}
