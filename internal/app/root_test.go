package app

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"penta/internal/report"
)

func TestRootCommandShowsHelp(t *testing.T) {
	cmd := NewRootCommand("test-version")
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--help"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !strings.Contains(output.String(), "PENTAGRA") || !strings.Contains(output.String(), "Pentest Audit & Graph") {
		t.Fatalf("help output does not identify PENTAGRA: %q", output.String())
	}
	if !strings.Contains(output.String(), "version") {
		t.Fatalf("help output does not list version: %q", output.String())
	}
}

func TestResumeSavedAuditRequiresReadableCurrentScopeBeforeOpeningDatabase(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	_, err := resumeSavedAudit(context.Background(), "fixture-scan", filepath.Join(root, "missing-scope.yaml"), report.MarkdownOptions{}, "test-version")
	if err == nil {
		t.Fatal("resume should reject a missing current scope")
	}
	database := filepath.Join(root, ".local", "share", "penta", "penta.db")
	if _, statErr := os.Stat(database); !os.IsNotExist(statErr) {
		t.Fatalf("invalid scope should be rejected before opening or creating the scan database: stat error %v", statErr)
	}
}

func TestUICommandOpensLocalDashboard(t *testing.T) {
	command := NewRootCommand("test-version")
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"ui", "--help"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "PENTAGRA") || !strings.Contains(output.String(), "dashboard") {
		t.Fatalf("ui command help is missing: %q", output.String())
	}
}

func TestGraphAndNotesCommandsOpenDashboardViews(t *testing.T) {
	for _, name := range []string{"graph", "notes"} {
		command := NewRootCommand("test-version")
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs([]string{name, "--help"})
		if err := command.Execute(); err != nil {
			t.Fatalf("%s --help: %v", name, err)
		}
		if !strings.Contains(output.String(), "dashboard") || strings.Contains(output.String(), "not available yet") {
			t.Errorf("%s is not wired to the dashboard: %q", name, output.String())
		}
	}
}

func TestVersionCommandPrintsVersion(t *testing.T) {
	cmd := NewRootCommand("1.2.3-test")
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"version"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := strings.TrimSpace(output.String()); got != "1.2.3-test" {
		t.Fatalf("version output = %q, want %q", got, "1.2.3-test")
	}
}

func TestRootWithoutArgsLaunchesHomeScreen(t *testing.T) {
	cmd := NewRootCommand("test-version")
	var output bytes.Buffer
	cmd.SetIn(strings.NewReader("q"))
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(nil)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if strings.Contains(output.String(), "Usage:") {
		t.Fatalf("default command showed help instead of starting the home screen: %q", output.String())
	}
}
