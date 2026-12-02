//go:build linux

package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExecRunnerTimeoutStopsDescendantsHoldingOutputPipes(t *testing.T) {
	workspace := t.TempDir()
	marker := filepath.Join(workspace, "descendant-survived")
	script := filepath.Join(workspace, "tool.sh")
	contents := "#!/bin/sh\n(sleep 0.4; touch '" + marker + "') &\nwait\n"
	if err := os.WriteFile(script, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	output, err := (&ExecRunner{Timeout: 50 * time.Millisecond}).Run(context.Background(), script, nil, nil, workspace)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecRunner error = %v, want context deadline exceeded (output %q)", err, output)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("ExecRunner waited %s after timeout while a descendant held output pipes", elapsed)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("timed-out command descendant survived and wrote its marker: stat error=%v", err)
	}
}
