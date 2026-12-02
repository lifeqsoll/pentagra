//go:build linux

package storage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const scanLockHelperPathEnv = "PENTAGRA_TEST_SCAN_LOCK_DB"

func TestScanExecutionLockHelperProcess(t *testing.T) {
	path := os.Getenv(scanLockHelperPathEnv)
	if path == "" {
		return
	}
	store, err := Open(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := store.CreateScan(context.Background(), ScanRecord{
		ID: "scan-hard-crash", EngagementID: "eng-hard-crash", EngagementName: "local helper fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement: {authorized: true}",
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	fmt.Fprintln(os.Stdout, "scan-lock-ready")
	var signal [1]byte
	_, _ = os.Stdin.Read(signal[:])
	os.Exit(0)
}

func TestBeginScanAttemptRejectsLiveOwnerAndRecoversAfterUncleanExit(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "penta.db")
	command := exec.Command(os.Args[0], "-test.run=^TestScanExecutionLockHelperProcess$")
	command.Env = append(os.Environ(), scanLockHelperPathEnv+"="+databasePath)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	reader := bufio.NewReader(stdout)
	ready := false
	for {
		line, readErr := reader.ReadString('\n')
		if strings.TrimSpace(line) == "scan-lock-ready" {
			ready = true
			break
		}
		if readErr != nil {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatalf("helper did not acquire its scan lock: line=%q err=%v stderr=%s", line, readErr, stderr.String())
		}
	}
	if !ready {
		t.Fatal("helper process did not signal readiness")
	}
	store, err := Open(databasePath)
	if err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		t.Fatalf("Open() while helper owns scan: %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.BeginScanAttempt(ctx, "scan-hard-crash", "sha256:scope", "config-v2", "2"); !errors.Is(err, ErrScanAlreadyRunning) {
		t.Fatalf("concurrent resume error=%v; want ErrScanAlreadyRunning", err)
	}
	if _, err := stdin.Write([]byte{'x'}); err != nil {
		t.Fatalf("signal helper to exit without cleanup: %v", err)
	}
	_ = stdin.Close()
	if err := command.Wait(); err != nil {
		t.Fatalf("helper process exit: %v; stderr=%s", err, stderr.String())
	}
	attempt, err := store.BeginScanAttempt(ctx, "scan-hard-crash", "sha256:scope", "config-v2", "2")
	if err != nil || attempt != 2 {
		t.Fatalf("BeginScanAttempt() after unclean exit = %d, %v; want attempt 2", attempt, err)
	}
	attempts, err := store.ListScanAttempts(ctx, "scan-hard-crash")
	if err != nil || len(attempts) != 2 || attempts[0].Status != "failed" || attempts[0].CompletedAt == nil || attempts[1].Status != "running" {
		t.Fatalf("recovered attempt history = %#v, %v", attempts, err)
	}
	var scanStatus string
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM scans WHERE id=?`, "scan-hard-crash").Scan(&scanStatus); err != nil || scanStatus != "running" {
		t.Fatalf("recovered scan status=%q err=%v; want running new attempt", scanStatus, err)
	}
	if err := store.UpdateScanStatus(ctx, "scan-hard-crash", "failed", time.Now().UTC(), []byte(`{"status":"failed"}`)); err != nil {
		t.Fatalf("finalize recovered attempt: %v", err)
	}
}

func TestScanExecutionLockRejectsSymlinkAndUsesPrivateFileMode(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "penta.db")
	lockDirectory := filepath.Join(filepath.Dir(databasePath), ".scan-locks")
	if err := os.Mkdir(lockDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := scanLockPath(databasePath, "scan-lock-mode")
	store, err := Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateScan(context.Background(), ScanRecord{
		ID: "scan-lock-mode", EngagementID: "eng-lock-mode", EngagementName: "local fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement: {authorized: true}",
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	info, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("stat scan lock: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("scan lock mode=%v; want 0600", info.Mode().Perm())
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	targetPath := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(targetPath, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, lockPath); err != nil {
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM) {
			t.Skipf("symlink protection check unavailable on this filesystem: %v", err)
		}
		t.Fatal(err)
	}
	store, err = Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	err = store.CreateScan(context.Background(), ScanRecord{
		ID: "scan-lock-mode", EngagementID: "eng-lock-mode", EngagementName: "local fixture",
		ProfileID: "dns-server", Status: "running", ScopeYAML: "engagement: {authorized: true}",
	})
	if err == nil {
		t.Fatal("CreateScan() followed a symlink in the scan-lock path")
	}
	contents, readErr := os.ReadFile(targetPath)
	if readErr != nil || string(contents) != "preserve" {
		t.Fatalf("symlink target changed: contents=%q err=%v", contents, readErr)
	}
}
