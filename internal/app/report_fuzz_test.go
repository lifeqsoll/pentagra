package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func FuzzReportCommandImportIsBounded(f *testing.F) {
	f.Add([]byte(`{"generated_at":"2026-11-30T10:00:00Z","evidence":[{"id":"fixture-evidence","kind":"http","summary":"synthetic"}]}`))
	f.Add([]byte(`{"generated_at":"not-a-time","relations":[{}]}`))
	f.Add([]byte(`{"generated_at":"2026-11-30T10:00:00Z"} {}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		input := filepath.Join(t.TempDir(), "imported-report.json")
		if err := os.WriteFile(input, data, 0o600); err != nil {
			t.Fatalf("write bounded report fixture: %v", err)
		}
		output, err := runCommand(t, "report", "--input", input, "--format", "json")
		if err != nil {
			return
		}
		if len(output) > 8<<20 {
			t.Fatalf("bounded report input produced excessive output: %d bytes", len(output))
		}
		if !json.Valid([]byte(output)) {
			t.Fatalf("report command accepted input but produced invalid JSON: %q", output)
		}
	})
}
