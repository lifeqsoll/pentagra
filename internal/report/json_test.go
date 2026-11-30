package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestJSONRoundTripsStructuredReport(t *testing.T) {
	input := sampleReport()
	input.Evidence[0].Content = "password: hunter2"
	var output bytes.Buffer
	if err := WriteJSON(&output, input); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	if strings.Contains(output.String(), "hunter2") || !strings.Contains(output.String(), "[REDACTED]") {
		t.Fatalf("JSON report leaked evidence secret: %s", output.String())
	}
	var got Report
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal(JSON report): %v", err)
	}
	if got.ID != input.ID || got.Scope.Engagement != input.Scope.Engagement || len(got.Assets) != 1 || len(got.Findings) != 1 {
		t.Fatalf("round-tripped report = %#v", got)
	}
	if got.Evidence[0].Content != "password: [REDACTED]" {
		t.Fatalf("round-tripped evidence content = %q", got.Evidence[0].Content)
	}
	if input.Evidence[0].Content != "password: hunter2" {
		t.Fatal("WriteJSON() mutated its input report")
	}
}
