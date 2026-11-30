package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCommand("test")
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return output.String(), err
}

func TestRootCommandsAreRegistered(t *testing.T) {
	root := NewRootCommand("test")
	got := make(map[string]bool)
	for _, command := range root.Commands() {
		got[command.Name()] = true
	}
	for _, name := range []string{
		"scan", "detect", "profiles", "modules", "tools", "setup", "doctor", "report",
		"resume", "compare", "config", "scope", "graph", "notes", "ui", "update", "version",
	} {
		if !got[name] {
			t.Errorf("root command %q is not registered", name)
		}
	}
}

func TestProfilesCommandListsRegistry(t *testing.T) {
	output, err := runCommand(t, "profiles", "list")
	if err != nil {
		t.Fatalf("profiles list: %v", err)
	}
	if !strings.Contains(output, "https-landing") || !strings.Contains(output, "planned") {
		t.Fatalf("profiles output should show built-in planned metadata: %q", output)
	}
}

func TestDoctorReportsCoreStatus(t *testing.T) {
	output, err := runCommand(t, "doctor")
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	for _, part := range []string{"config: OK", "profiles: OK", "modules: OK", "SQLite: OK"} {
		if !strings.Contains(output, part) {
			t.Errorf("doctor output missing %q: %s", part, output)
		}
	}
}

func TestConfigCommandShowsDefaults(t *testing.T) {
	output, err := runCommand(t, "config", "show")
	if err != nil {
		t.Fatalf("config show: %v", err)
	}
	if !strings.Contains(output, "language: ru") || !strings.Contains(output, "bind: 127.0.0.1") || !strings.Contains(output, "timeout: 10s") {
		t.Fatalf("config output does not show safe defaults: %q", output)
	}
}

func TestScopeCheckDeniesOutOfScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scope.yaml")
	contents := `engagement:
  name: test
  authorized: true
targets:
  domains: [allowed.example]
policy:
  passive: true
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, "scope", "check", "--file", path, "--host", "outside.example", "--action", "passive")
	if err == nil || !strings.Contains(err.Error(), "scope denied") {
		t.Fatalf("out-of-scope request must be denied, output=%q err=%v", output, err)
	}
}

func TestReportCommandRequiresInputAndExportsRealReport(t *testing.T) {
	if output, err := runCommand(t, "report"); err == nil || !strings.Contains(err.Error(), "--input") {
		t.Fatalf("report without input should explain --input, output=%q err=%v", output, err)
	}
	input := filepath.Join(t.TempDir(), "report.json")
	createdAt := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	contents := `{"generated_at":"` + createdAt.Format(time.RFC3339) + `","scope":{"targets":["example.org"]},"findings":[]}`
	if err := os.WriteFile(input, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(t.TempDir(), "export.json")
	output, err := runCommand(t, "report", "--input", input, "--format", "json", "--output", outputPath)
	if err != nil {
		t.Fatalf("report export: %v; output=%q", err, output)
	}
	exported, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(exported, &decoded); err != nil {
		t.Fatalf("export is not JSON: %v: %s", err, exported)
	}
	scopeData, ok := decoded["scope"].(map[string]any)
	if !ok || !strings.Contains(string(exported), "example.org") {
		t.Fatalf("export should preserve the supplied scope: %s", exported)
	}
	targets, ok := scopeData["targets"].([]any)
	if !ok || len(targets) != 1 || targets[0] != "example.org" {
		t.Fatalf("export changed the supplied scope: %#v", scopeData)
	}
	if strings.Contains(strings.ToLower(string(exported)), "fabricated") || strings.Contains(strings.ToLower(string(exported)), "synthetic") {
		t.Fatalf("export contains an invented result: %s", exported)
	}
}

func TestUnavailableScanCommandExplainsPhase(t *testing.T) {
	output, err := runCommand(t, "scan", "-p", "https-landing")
	if err == nil || !strings.Contains(err.Error(), "Phase 6") || !strings.Contains(err.Error(), "not available yet") {
		t.Fatalf("scan should fail with a phase-specific message, output=%q err=%v", output, err)
	}
}
