package security

import (
	"fmt"
	"strings"
	"testing"
)

func TestRedactCredentialFields(t *testing.T) {
	input := `password: hunter2 api_token=abc123 client_id: user-987 client_secret="very-secret"`
	got := Redact(input)
	for _, secret := range []string{"hunter2", "abc123", "user-987", "very-secret"} {
		if strings.Contains(got, secret) {
			t.Errorf("Redact() left credential %q in %q", secret, got)
		}
	}
	if strings.Count(got, "[REDACTED]") < 4 {
		t.Fatalf("Redact() did not mark all credentials: %q", got)
	}
	for _, field := range []string{"password: [REDACTED]", "api_token=[REDACTED]", "client_id: [REDACTED]", `client_secret="[REDACTED]"`} {
		if !strings.Contains(got, field) {
			t.Errorf("Redact() did not preserve field %q in %q", field, got)
		}
	}
}

func TestRedactCredentialFieldsWithEscapedQuotes(t *testing.T) {
	input := "{\"password\":\"prefix\\\"suffix-secret\",\"status\":\"ok\"}"
	got := Redact(input)
	for _, secret := range []string{"prefix", "suffix-secret"} {
		if strings.Contains(got, secret) {
			t.Errorf("Redact() left escaped quoted secret %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, "\"status\":\"ok\"") {
		t.Fatalf("Redact() changed adjacent non-secret field: %q", got)
	}
}

func TestRedactBasicAuthorizationHeader(t *testing.T) {
	credential := "dXNlcjpwYXNzd29yZA=="
	for _, input := range []string{
		"Authorization: Basic " + credential,
		"-H Authorization: Basic " + credential,
		"--header=Authorization: Basic " + credential,
	} {
		got := Redact(input)
		if strings.Contains(got, credential) {
			t.Errorf("Redact(%q) leaked encoded Basic credential: %q", input, got)
		}
	}
}

func TestRedactPrivateKeyBlock(t *testing.T) {
	input := "before\n-----BEGIN RSA PRIVATE KEY-----\nprivate-material\n-----END RSA PRIVATE KEY-----\nafter"
	got := Redact(input)
	if strings.Contains(got, "private-material") || !strings.Contains(got, "[REDACTED PRIVATE KEY]") {
		t.Fatalf("Redact() = %q, want private key removed", got)
	}
}

func TestRedactProxyIdentifiers(t *testing.T) {
	input := "client UUID 550e8400-e29b-41d4-a716-446655440000 configured"
	got := Redact(input)
	if strings.Contains(got, "550e8400-e29b-41d4-a716-446655440000") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("Redact() = %q, want UUID removed", got)
	}
	link := "vless://550e8400-e29b-41d4-a716-446655440000@example.org:443?security=tls"
	if got := Redact(link); strings.Contains(got, "550e8400-e29b-41d4-a716-446655440000") {
		t.Fatalf("Redact() leaked proxy client identifier: %q", got)
	}
}

func TestRedactSensitiveURLQuery(t *testing.T) {
	input := "https://example.org/api?token=secret-value&lang=ru"
	got := Redact(input)
	if strings.Contains(got, "secret-value") || !strings.Contains(got, "lang=ru") {
		t.Fatalf("Redact() = %q, want only sensitive query value removed", got)
	}
	if got := Redact("https://example.org/sub/abc?x=1"); strings.Contains(got, "/sub/abc") {
		t.Fatalf("Redact() leaked subscription URL: %q", got)
	}
}

func TestRedactPreservesBenignText(t *testing.T) {
	input := "The password policy requires 12 characters; node id: edge-1 is healthy."
	if got := Redact(input); got != input {
		t.Fatalf("Redact() changed benign text: got %q, want %q", got, input)
	}
}

func TestRedactMap(t *testing.T) {
	input := map[string]any{
		"password": "hunter2",
		"nested":   map[string]any{"client_id": "uuid-value", "message": "API token is required by policy"},
		"labels":   []any{map[string]any{"private_key": "key-material"}},
	}
	got := RedactMap(input)
	if got["password"] != "[REDACTED]" {
		t.Fatalf("password field = %#v", got["password"])
	}
	nested := got["nested"].(map[string]any)
	if nested["client_id"] != "[REDACTED]" || nested["message"] != "API token is required by policy" {
		t.Fatalf("nested map = %#v", nested)
	}
	if strings.Contains(gotText(t, got), "hunter2") || strings.Contains(gotText(t, got), "key-material") {
		t.Fatal("RedactMap() left secret values in the result")
	}
	if input["password"] != "hunter2" {
		t.Fatal("RedactMap() mutated its input")
	}
}

func gotText(t *testing.T, value any) string {
	t.Helper()
	return strings.TrimSpace(fmt.Sprint(value))
}
