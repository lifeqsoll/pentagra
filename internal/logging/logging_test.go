package logging

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestLoggingIsStructured(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output, FormatJSON)
	logger.Info("audit started", "target", "example.org", "attempt", 2)

	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("log is not JSON: %v; output=%q", err, output.String())
	}
	for _, key := range []string{"time", "level", "msg", "target", "attempt"} {
		if _, ok := record[key]; !ok {
			t.Errorf("structured log is missing %q: %#v", key, record)
		}
	}
}

func TestLoggingRedactsSecretAttributes(t *testing.T) {
	var output bytes.Buffer
	logger := New(&output, FormatJSON)
	logger.Info("connected with token=message-secret", "access_token", "attribute-secret", "endpoint", "https://service.example/api?token=query-secret")
	for _, secret := range []string{"message-secret", "attribute-secret", "query-secret"} {
		if strings.Contains(output.String(), secret) {
			t.Errorf("secret %q leaked in log: %s", secret, output.String())
		}
	}
	if !strings.Contains(output.String(), "[REDACTED]") {
		t.Fatalf("log should indicate redaction: %q", output.String())
	}
}
