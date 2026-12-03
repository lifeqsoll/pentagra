package main

import (
	"errors"
	"strings"
	"testing"
)

func TestFormatCLIErrorEscapesTerminalControls(t *testing.T) {
	got := formatCLIError(errors.New("invalid value: \x1b[2J Cookie: sid=private-cli-session"))
	if strings.ContainsRune(got, '\x1b') {
		t.Fatalf("CLI error contains a raw ESC byte: %q", got)
	}
	if !strings.Contains(got, `\u001B[2J`) {
		t.Fatalf("CLI error does not preserve the visible escaped control: %q", got)
	}
	if strings.Contains(got, "private-cli-session") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("CLI error did not redact the synthetic session secret: %q", got)
	}
}
