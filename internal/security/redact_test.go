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

func TestRedactCookieHeaders(t *testing.T) {
	for _, input := range []string{
		"Cookie: session=opaque-session-value; preference=dark",
		"Set-Cookie: auth_ticket=opaque-cookie-value; Path=/; HttpOnly",
		"response headers: {\"set-cookie\":\"sid=opaque-json-cookie; Secure\"}",
	} {
		got := Redact(input)
		for _, secret := range []string{"opaque-session-value", "opaque-cookie-value", "opaque-json-cookie"} {
			if strings.Contains(got, secret) {
				t.Errorf("Redact(%q) leaked cookie/session value %q in %q", input, secret, got)
			}
		}
	}
}

func TestRedactSessionIdentifierFields(t *testing.T) {
	input := map[string]any{
		"session_id": "opaque-session-id",
		"sid":        "opaque-sid",
		"nested": map[string]any{
			"sessionToken": "opaque-session-token",
			"cookie":       "opaque-cookie",
		},
	}
	got := RedactMap(input)
	for _, secret := range []string{"opaque-session-id", "opaque-sid", "opaque-session-token", "opaque-cookie"} {
		if strings.Contains(gotText(t, got), secret) {
			t.Errorf("RedactMap() leaked session/cookie value %q in %#v", secret, got)
		}
	}
	if input["session_id"] != "opaque-session-id" {
		t.Fatal("RedactMap() mutated its input")
	}
}

func TestRedactSessionIdentifierText(t *testing.T) {
	for _, input := range []string{
		`session_id=opaque-text-session`,
		`{"sessionToken":"opaque-text-token"}`,
		`https://example.org/api?sid=opaque-query-session&lang=ru`,
	} {
		got := Redact(input)
		for _, secret := range []string{"opaque-text-session", "opaque-text-token", "opaque-query-session"} {
			if strings.Contains(got, secret) {
				t.Errorf("Redact(%q) leaked session identifier %q in %q", input, secret, got)
			}
		}
	}
}

func TestRedactCredentialFieldsKeepsSensitiveKeyFamiliesProtected(t *testing.T) {
	for _, fixture := range []struct {
		name  string
		input string
		value string
	}{
		{name: "mixed-case password", input: `{"PaSsWoRd":"fixture-password"}`, value: "fixture-password"},
		{name: "private key", input: `private_key=fixture-private-key`, value: "fixture-private-key"},
		{name: "subscription URL", input: `subscription_url="https://fixture.invalid/subscribe/fixture"`, value: "fixture.invalid"},
		{name: "authorization", input: `authorization: fixture-authorization`, value: "fixture-authorization"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if got := Redact(fixture.input); strings.Contains(got, fixture.value) {
				t.Fatalf("Redact() = %q; leaked %q", got, fixture.value)
			}
		})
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

func TestRedactURLKeepsMalformedAndRelativeValuesAndRedactsUserInfo(t *testing.T) {
	for _, input := range []string{"not a URL", "https:///path", "https://[invalid"} {
		if got := redactURL(input); got != input {
			t.Errorf("redactURL(%q)=%q, want unchanged invalid/relative input", input, got)
		}
	}
	got := redactURL("https://user:private-password@example.invalid/path")
	if strings.Contains(got, "user") || strings.Contains(got, "private-password") || !strings.Contains(got, "example.invalid") {
		t.Fatalf("redactURL() leaked URL credentials or damaged its host: %q", got)
	}
}

func TestIsSensitiveKeyNormalizesAliasesAndSuffixes(t *testing.T) {
	for _, key := range []string{"API-Key", "session.id", "custom_privateKey", "cookie", "subscription_url", "uuid"} {
		if !isSensitiveKey(key) {
			t.Errorf("isSensitiveKey(%q)=false, want true", key)
		}
	}
	for _, key := range []string{"name", "endpoint", "collector"} {
		if isSensitiveKey(key) {
			t.Errorf("isSensitiveKey(%q)=true, want false", key)
		}
	}
	if RedactMap(nil) != nil {
		t.Fatal("RedactMap(nil) should remain nil")
	}
}

func TestEscapeTerminalControlsMakesControlRunesVisible(t *testing.T) {
	if EscapeTerminalControls("") != "" {
		t.Fatal("EscapeTerminalControls(empty) should be empty")
	}
	input := "status:\x1b[31mred\x1b[0m\r\n\tλ"
	want := "status:\\u001B[31mred\\u001B[0m\\u000D\\u000A\\u0009λ"
	if got := EscapeTerminalControls(input); got != want {
		t.Fatalf("EscapeTerminalControls()=%q, want %q", got, want)
	}
}

func TestRedactBearerAndJWTValues(t *testing.T) {
	for _, secret := range []string{
		"Bearer fixture-bearer-token",
		"eyJhbGciOiJ9.eyJzdWIiOiJ9.fixtureSignature",
	} {
		needle := strings.TrimPrefix(secret, "Bearer ")
		if got := Redact(secret); strings.Contains(got, needle) {
			t.Errorf("Redact() leaked token %q in %q", needle, got)
		}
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

func TestRedactMapCopiesAndSanitizesTypedValues(t *testing.T) {
	input := map[string]any{
		"text":   []string{"token=fixture-array-token", "safe"},
		"bytes":  []byte("password=fixture-byte-password"),
		"labels": map[string]string{"client_secret": "fixture-map-secret", "note": "ordinary"},
		"count":  3,
	}
	got := RedactMap(input)
	texts := got["text"].([]string)
	if strings.Contains(strings.Join(texts, " "), "fixture-array-token") || texts[1] != "safe" {
		t.Fatalf("redacted string slice=%#v", texts)
	}
	if strings.Contains(string(got["bytes"].([]byte)), "fixture-byte-password") {
		t.Fatalf("redacted byte slice leaked a secret: %q", got["bytes"])
	}
	labels := got["labels"].(map[string]string)
	if labels["client_secret"] != "[REDACTED]" || labels["note"] != "ordinary" || got["count"] != 3 {
		t.Fatalf("redacted typed map/value=%#v / %#v", labels, got["count"])
	}
	if input["text"].([]string)[0] != "token=fixture-array-token" || string(input["bytes"].([]byte)) != "password=fixture-byte-password" {
		t.Fatal("RedactMap() mutated a typed slice in its input")
	}
}

func gotText(t *testing.T, value any) string {
	t.Helper()
	return strings.TrimSpace(fmt.Sprint(value))
}
