//go:build linux

package storage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const scanLockHelperPathEnv = "PENTAGRA_TEST_SCAN_LOCK_DB"
const scanLockHelperModeEnv = "PENTAGRA_TEST_SCAN_LOCK_MODE"
const scanLockHelperScanIDEnv = "PENTAGRA_TEST_SCAN_LOCK_ID"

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
	if os.Getenv(scanLockHelperModeEnv) == "contender" {
		scanID := os.Getenv(scanLockHelperScanIDEnv)
		fmt.Fprintln(os.Stdout, "scan-lock-contender-ready")
		var start [1]byte
		if _, err := os.Stdin.Read(start[:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		attempt, err := store.BeginScanAttempt(context.Background(), scanID, "scope-fixture", "config-fixture", "2")
		if errors.Is(err, ErrScanAlreadyRunning) {
			fmt.Fprintln(os.Stdout, "scan-lock-busy")
			_ = store.Close()
			os.Exit(0)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(4)
		}
		fmt.Fprintf(os.Stdout, "scan-lock-winner:%d\n", attempt)
		var release [1]byte
		_, _ = os.Stdin.Read(release[:])
		os.Exit(0)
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

func TestConcurrentResumeAttemptsHaveSingleProcessOwner(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "penta.db")
	store, err := Open(databasePath)
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer store.Close()
	scanID := "scan-concurrent-resume"
	startedAt := time.Date(2026, 12, 3, 13, 0, 0, 0, time.UTC)
	if err := store.CreateScan(context.Background(), ScanRecord{
		ID: scanID, EngagementID: "eng-concurrent-resume", EngagementName: "synthetic local lab",
		ProfileID: "network-service-audit", Status: "completed", ScopeYAML: "engagement: {authorized: true}",
		Targets: []string{"127.0.0.1"}, StartedAt: startedAt,
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}

	type helperProcess struct {
		command *exec.Cmd
		stdin   io.WriteCloser
		stdout  *bufio.Reader
		waited  bool
	}
	const contenderCount = 3
	contenders := make([]*helperProcess, 0, contenderCount)
	defer func() {
		for _, contender := range contenders {
			if contender.waited || contender.command.Process == nil {
				continue
			}
			_ = contender.command.Process.Kill()
			_ = contender.command.Wait()
		}
	}()
	for index := 0; index < contenderCount; index++ {
		commandContext, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		t.Cleanup(cancel)
		command := exec.CommandContext(commandContext, os.Args[0], "-test.run=^TestScanExecutionLockHelperProcess$")
		command.Env = append(os.Environ(), scanLockHelperPathEnv+"="+databasePath, scanLockHelperModeEnv+"=contender", scanLockHelperScanIDEnv+"="+scanID)
		stdin, err := command.StdinPipe()
		if err != nil {
			t.Fatalf("contender %d StdinPipe(): %v", index, err)
		}
		stdout, err := command.StdoutPipe()
		if err != nil {
			t.Fatalf("contender %d StdoutPipe(): %v", index, err)
		}
		if err := command.Start(); err != nil {
			t.Fatalf("start contender %d: %v", index, err)
		}
		contenders = append(contenders, &helperProcess{command: command, stdin: stdin, stdout: bufio.NewReader(stdout)})
	}
	type lineResult struct {
		index int
		line  string
		err   error
	}
	ready := make(chan lineResult, contenderCount)
	for index, contender := range contenders {
		go func(index int, process *helperProcess) {
			line, err := process.stdout.ReadString('\n')
			ready <- lineResult{index: index, line: strings.TrimSpace(line), err: err}
		}(index, contender)
	}
	seenReady := make(map[int]struct{}, contenderCount)
	for range contenderCount {
		select {
		case result := <-ready:
			if result.err != nil || result.line != "scan-lock-contender-ready" {
				t.Fatalf("contender %d did not become ready: line=%q err=%v", result.index, result.line, result.err)
			}
			seenReady[result.index] = struct{}{}
		case <-time.After(15 * time.Second):
			t.Fatal("contenders did not reach the shared start barrier")
		}
	}
	if len(seenReady) != contenderCount {
		t.Fatalf("ready contenders=%d, want %d", len(seenReady), contenderCount)
	}

	outcomes := make(chan lineResult, contenderCount)
	for index, contender := range contenders {
		go func(index int, process *helperProcess) {
			line, err := process.stdout.ReadString('\n')
			outcomes <- lineResult{index: index, line: strings.TrimSpace(line), err: err}
		}(index, contender)
	}
	for _, contender := range contenders {
		if _, err := contender.stdin.Write([]byte{'g'}); err != nil {
			t.Fatalf("release contender barrier: %v", err)
		}
	}
	winnerIndex, winners, busy := -1, 0, 0
	for range contenderCount {
		select {
		case result := <-outcomes:
			if result.err != nil {
				t.Fatalf("contender %d result read failed: line=%q err=%v", result.index, result.line, result.err)
			}
			switch {
			case strings.HasPrefix(result.line, "scan-lock-winner:"):
				winners++
				winnerIndex = result.index
			case result.line == "scan-lock-busy":
				busy++
			default:
				t.Fatalf("contender %d returned unexpected result %q", result.index, result.line)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("contending resume attempts did not finish within the local test bound")
		}
	}
	if winners != 1 || busy != contenderCount-1 {
		t.Fatalf("simultaneous resume outcomes: winners=%d busy=%d, want 1 winner and %d rejected", winners, busy, contenderCount-1)
	}
	if _, err := contenders[winnerIndex].stdin.Write([]byte{'x'}); err != nil {
		t.Fatalf("release winning process lock: %v", err)
	}
	for index, contender := range contenders {
		if err := contender.command.Wait(); err != nil {
			t.Fatalf("contender %d exit: %v", index, err)
		}
		contender.waited = true
	}
	if err := store.UpdateScanStatus(context.Background(), scanID, "completed", time.Now().UTC().Add(time.Second), []byte(`{"status":"completed"}`)); err != nil {
		t.Fatalf("finalize winning attempt: %v", err)
	}
	attempts, err := store.ListScanAttempts(context.Background(), scanID)
	if err != nil || len(attempts) != 2 || attempts[0].Status != "completed" || attempts[1].Status != "completed" {
		t.Fatalf("attempt history after simultaneous resume = %#v, %v", attempts, err)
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
