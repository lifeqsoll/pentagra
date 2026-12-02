package app

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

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
