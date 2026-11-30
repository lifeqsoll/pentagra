package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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

func TestDetectRequiresScopeAndAcknowledgment(t *testing.T) {
	if output, err := runCommand(t, "detect", "-t", "127.0.0.1"); err == nil || !strings.Contains(err.Error(), "--scope") {
		t.Fatalf("detect without scope should fail before any probe, output=%q err=%v", output, err)
	}
	scopePath := writeDetectScope(t, 443)
	if output, err := runCommand(t, "detect", "-t", "127.0.0.1", "--scope", scopePath); err == nil || !strings.Contains(err.Error(), "--ack-authorized") {
		t.Fatalf("detect without acknowledgment should fail before any probe, output=%q err=%v", output, err)
	}
}

func TestDetectRunsAgainstLoopbackOnly(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodHead {
			t.Errorf("request method = %q, want HEAD", r.Method)
		}
		w.Header().Set("Server", "loopback-test")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	port := testServerPort(t, server.URL)
	scopePath := writeDetectScope(t, port)
	answersPath := filepath.Join(t.TempDir(), "answers.json")
	output, err := runCommand(t, "detect", "-t", fmt.Sprintf("127.0.0.1:%d", port), "--scope", scopePath, "--ack-authorized", "--non-interactive", "--json", "--answers-file", answersPath)
	if err != nil {
		t.Fatalf("loopback detect: %v; output=%s", err, output)
	}
	if requests.Load() != 1 {
		t.Fatalf("loopback request count = %d, want one HEAD request", requests.Load())
	}
	if !strings.Contains(output, `"evidence"`) || !strings.Contains(output, `"unknown"`) {
		t.Fatalf("JSON output missing evidence or unknown fields: %s", output)
	}
}

func TestDetectJSONHasEvidenceAndUnknowns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	port := testServerPort(t, server.URL)
	scopePath := writeDetectScope(t, port)
	output, err := runCommand(t, "detect", "-t", fmt.Sprintf("127.0.0.1:%d", port), "--scope", scopePath, "--ack-authorized", "--non-interactive", "--json", "--answers-file", filepath.Join(t.TempDir(), "answers.json"))
	if err != nil {
		t.Fatalf("loopback detect: %v; output=%s", err, output)
	}
	var decoded struct {
		Evidence []json.RawMessage `json:"evidence"`
		Unknown  []string          `json:"unknown"`
		Targets  []json.RawMessage `json:"targets"`
	}
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatalf("decode detect JSON: %v: %s", err, output)
	}
	if len(decoded.Evidence) == 0 || len(decoded.Targets) != 1 {
		t.Fatalf("JSON omitted observed evidence/target: %#v", decoded)
	}
	if !containsAppString(decoded.Unknown, "vpn") || !containsAppString(decoded.Unknown, "database") {
		t.Fatalf("JSON should preserve infrastructure unknowns: %#v", decoded.Unknown)
	}
}

func TestRootDetectIsNoLongerPlaceholder(t *testing.T) {
	output, err := runCommand(t, "detect")
	if err == nil || !strings.Contains(err.Error(), "requires --target") || strings.Contains(err.Error(), "not available yet") {
		t.Fatalf("detect should validate real command inputs, output=%q err=%v", output, err)
	}
}

func TestUnavailableCommandsRemainExplicit(t *testing.T) {
	for _, item := range []struct {
		name  string
		phase string
	}{
		{"tools", "Phase 3"}, {"setup", "Phase 3"}, {"scan", "Phase 6"},
		{"resume", "Phase 6"}, {"graph", "Phase 7"}, {"notes", "Phase 7"},
		{"ui", "Phase 7"}, {"compare", "Phase 9"}, {"update", "Phase 9"},
	} {
		output, err := runCommand(t, item.name)
		if err == nil || !strings.Contains(err.Error(), item.phase) || !strings.Contains(err.Error(), "not available yet") {
			t.Errorf("%s should remain an explicit placeholder, output=%q err=%v", item.name, output, err)
		}
	}
}

func writeDetectScope(t *testing.T, port int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope.yaml")
	contents := fmt.Sprintf(`engagement:
  name: loopback integration
  authorized: true
targets:
  ips: [127.0.0.1]
policy:
  active_scanning: true
  max_rate: 1
  max_concurrency: 1
  max_hosts: 1
  allowed_ports: [%d]
  allowed_methods: [HEAD]
  allowed_categories: [http]
`, port)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testServerPort(t *testing.T, serverURL string) int {
	t.Helper()
	_, portText, err := net.SplitHostPort(strings.TrimPrefix(serverURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func containsAppString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
