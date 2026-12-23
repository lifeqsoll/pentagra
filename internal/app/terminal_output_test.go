package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"penta/internal/autodetect"
	"penta/internal/target"
	toolmanager "penta/internal/tools"
	"penta/internal/wizard"
)

func TestDetectionTextEscapesTerminalControls(t *testing.T) {
	var output bytes.Buffer
	err := writeDetectionText(&output, detectOutput{DetectionResult: autodetect.DetectionResult{
		Targets: []autodetect.TargetDetection{{
			Target: target.Target{Host: "localhost"}, Status: "complete",
		}},
		Evidence: []autodetect.Evidence{{ID: "evidence-1", Target: "localhost", Summary: "banner\x1b[2J"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(output.String(), '\x1b') {
		t.Fatalf("detection text contains a raw ESC byte: %q", output.String())
	}
	if !strings.Contains(output.String(), `banner\u001B[2J`) {
		t.Fatalf("detection text does not preserve visible escaped controls: %q", output.String())
	}
}

func TestToolStatusTextEscapesTerminalControls(t *testing.T) {
	var output bytes.Buffer
	err := writeToolStatuses(&output, []toolmanager.ToolStatus{{
		ToolID: "nmap", Status: toolmanager.StatusMissing, Path: "/tmp/tool\x1b[2J", Message: "lookup failed\x1b[31m",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(output.String(), '\x1b') {
		t.Fatalf("tool status text contains a raw ESC byte: %q", output.String())
	}
	if !strings.Contains(output.String(), `\u001B[2J`) || !strings.Contains(output.String(), `\u001B[31m`) {
		t.Fatalf("tool status text does not preserve visible escaped controls: %q", output.String())
	}
}

func TestInstallResultTextEscapesTerminalControls(t *testing.T) {
	var output bytes.Buffer
	err := writeInstallResults(&output, []toolmanager.InstallResult{{
		ToolID: "nmap", Status: toolmanager.StatusFailed, Path: "/tmp/tool\x1b[2J", Message: "install failed\x1b[31m",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(output.String(), '\x1b') {
		t.Fatalf("install result text contains a raw ESC byte: %q", output.String())
	}
	if !strings.Contains(output.String(), `\u001B[31m`) {
		t.Fatalf("install result text does not preserve visible escaped controls: %q", output.String())
	}
}

func TestToolStatusTextRedactsCredentialShapedPath(t *testing.T) {
	const secret = "fixture-status-text-secret"
	var output bytes.Buffer
	err := writeToolStatuses(&output, []toolmanager.ToolStatus{{
		ToolID: "sample-tool", Status: toolmanager.StatusMissing, Path: "/tmp/token=" + secret,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), secret) || !strings.Contains(output.String(), "[REDACTED]") {
		t.Fatalf("text tool status did not redact credential-shaped path: %s", output.String())
	}
}

func TestQuestionnaireErrorTextRedactsCredentialShapedAnswer(t *testing.T) {
	const secret = "fixture-q-secret"
	questionnaire, err := wizard.New(nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	input := strings.NewReader("token=" + secret + "\nunknown\nunknown\nunknown\nunknown\n")
	var output bytes.Buffer
	if err := runQuestionnaire(input, &output, &questionnaire); err != nil {
		t.Fatalf("runQuestionnaire(): %v; output=%s", err, output.String())
	}
	if strings.Contains(output.String(), secret) || !strings.Contains(output.String(), "[REDACTED]") {
		t.Fatalf("questionnaire validation output did not redact credential-shaped answer: %s", output.String())
	}
}

func TestToolStatusJSONRedactsCredentialShapedPath(t *testing.T) {
	const secret = "fixture-status-path-secret"
	manager := appToolManager(t, appToolRunner{output: []byte("Sample Tool v1.2.3")})
	managedDir := filepath.Join(manager.Root, "token="+secret, "tools")
	if err := os.MkdirAll(managedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedDir, "sample"), []byte("placeholder"), 0o700); err != nil {
		t.Fatal(err)
	}
	manager.ManagedDir = managedDir
	command := newToolsCommandWithFactory(func(string) (*toolmanager.Manager, error) { return manager, nil })
	output, err := runToolSubcommand(t, command, "status", "--json")
	if err != nil {
		t.Fatalf("tools status --json: %v; output=%s", err, output)
	}
	if strings.Contains(output, secret) {
		t.Fatalf("JSON tool status leaked a credential-shaped executable path: %s", output)
	}
	var statuses []toolmanager.ToolStatus
	if err := json.Unmarshal([]byte(output), &statuses); err != nil {
		t.Fatalf("status JSON is invalid: %v; output=%s", err, output)
	}
	if len(statuses) != 1 || !strings.Contains(statuses[0].Path, "[REDACTED]") {
		t.Fatalf("JSON tool status path was not redacted: %#v", statuses)
	}
}

func TestInstallReportJSONRedactsCredentialShapedPathAndError(t *testing.T) {
	const secret = "fixture-install-path-secret"
	installReport := toolmanager.InstallReport{
		Root: "/tmp/token=" + secret,
		Results: []toolmanager.InstallResult{{
			ToolID: "sample-tool", Status: toolmanager.StatusAlreadyPresent,
			Path: "/tmp/token=" + secret + "/sample", Message: "install failed for token=" + secret,
		}},
	}
	command := &cobra.Command{}
	var output bytes.Buffer
	command.SetOut(&output)
	if err := writeSetupResult(command, nil, installReport, "", true); err != nil {
		t.Fatalf("writeSetupResult(): %v", err)
	}
	if strings.Contains(output.String(), secret) {
		t.Fatalf("JSON install report leaked a credential-shaped path or error: %s", output.String())
	}
	var decoded toolmanager.InstallReport
	if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
		t.Fatalf("install report JSON is invalid: %v; output=%s", err, output.String())
	}
	if len(decoded.Results) != 1 || !strings.Contains(decoded.Results[0].Message, "[REDACTED]") {
		t.Fatalf("JSON install result message was not redacted: %#v", decoded.Results)
	}
}

func TestDoctorOutputEscapesTerminalControlsInManagedPath(t *testing.T) {
	manager := appToolManager(t, appToolRunner{})
	manager.ManagedDir = filepath.Join(manager.Root, "tools\x1b[2J")
	output, err := runToolSubcommand(t, newDoctorCommandWithFactory(func(string) (*toolmanager.Manager, error) { return manager, nil }))
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(output, '\x1b') {
		t.Fatalf("doctor output contains a raw ESC byte: %q", output)
	}
	if !strings.Contains(output, `tools\u001B[2J`) {
		t.Fatalf("doctor output does not preserve the visible escaped path: %q", output)
	}
}

func TestQuestionnaireErrorOutputEscapesTerminalControls(t *testing.T) {
	questionnaire, err := wizard.New(nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	input := "\x1b[2J\nunknown\nunknown\nunknown\nunknown\n"
	var output bytes.Buffer
	if err := runQuestionnaire(strings.NewReader(input), &output, &questionnaire); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(output.String(), '\x1b') {
		t.Fatalf("questionnaire output contains a raw ESC byte: %q", output.String())
	}
}
