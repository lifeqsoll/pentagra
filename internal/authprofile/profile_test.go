package authprofile

import (
	"strings"
	"testing"
)

func TestParseNormalizesFormAuthenticationFields(t *testing.T) {
	input := `version: 1
id: fixture-profile
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: " FORM-ENV "
      login_url: "  https://app.example.test/login  "
      username_field: " email "
      password_field: " password "
      username_env: " PENTA_USER "
      password_env: " PENTA_PASSWORD "
`
	profile, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Parse(): %v", err)
	}
	auth := profile.Actors[0].Auth
	if auth.Type != "form-env" || auth.LoginURL != "https://app.example.test/login" || auth.UsernameField != "email" || auth.PasswordField != "password" || auth.UsernameEnv != "PENTA_USER" || auth.PasswordEnv != "PENTA_PASSWORD" {
		t.Fatalf("auth fields were not normalized: %#v", auth)
	}
}

func TestFingerprintIsStableAndTracksOriginAndCredentialReferences(t *testing.T) {
	profile, err := Parse(strings.NewReader(`
version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_b
    role: user
    auth:
      type: cookie-env
      cookie_env: PENTA_USER_B_COOKIE
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
discovery:
  routes: auto
  owned_objects: auto
optional_seeds: []
`))
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := profile.Fingerprint()
	if err != nil {
		t.Fatalf("Fingerprint(): %v", err)
	}
	if strings.Contains(fingerprint, "PENTA_USER") || len(fingerprint) != 64 {
		t.Fatalf("fingerprint exposes a reference or has the wrong size: %q", fingerprint)
	}

	reordered := profile
	reordered.Actors = []Actor{profile.Actors[1], profile.Actors[0]}
	reorderedFingerprint, err := reordered.Fingerprint()
	if err != nil || reorderedFingerprint != fingerprint {
		t.Fatalf("actor order changed fingerprint: got %q, err %v", reorderedFingerprint, err)
	}

	changedOrigin := profile
	changedOrigin.Origin = "https://other.example.test"
	originFingerprint, err := changedOrigin.Fingerprint()
	if err != nil || originFingerprint == fingerprint {
		t.Fatalf("origin change did not change fingerprint: got %q, err %v", originFingerprint, err)
	}
	changedReference := profile
	changedReference.Actors = append([]Actor(nil), profile.Actors...)
	changedReference.Actors[1].Auth.TokenEnv = "PENTA_USER_A_REPLACEMENT_TOKEN"
	referenceFingerprint, err := changedReference.Fingerprint()
	if err != nil || referenceFingerprint == fingerprint {
		t.Fatalf("credential reference change did not change fingerprint: got %q, err %v", referenceFingerprint, err)
	}
}

func TestParseNormalizesFunctionAccessExpectations(t *testing.T) {
	profile, err := Parse(strings.NewReader(functionAccessProfileYAML(`
function_access:
  - path: " /api/reports "
    method: " get "
    allow_roles: [admin, user]
    deny_roles: [guest]
  - path: /api/audit
    method: GET
    allow_roles: [admin]
    deny_roles: [user, guest]
`)))
	if err != nil {
		t.Fatalf("Parse(): %v", err)
	}
	want := []FunctionAccessExpectation{
		{Path: "/api/audit", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"guest", "user"}},
		{Path: "/api/reports", Method: "GET", AllowRoles: []string{"admin", "user"}, DenyRoles: []string{"guest"}},
	}
	if len(profile.FunctionAccess) != len(want) {
		t.Fatalf("function_access = %#v; want %#v", profile.FunctionAccess, want)
	}
	for index := range want {
		got := profile.FunctionAccess[index]
		if got.Path != want[index].Path || got.Method != want[index].Method || strings.Join(got.AllowRoles, ",") != strings.Join(want[index].AllowRoles, ",") || strings.Join(got.DenyRoles, ",") != strings.Join(want[index].DenyRoles, ",") {
			t.Fatalf("function_access[%d] = %#v; want %#v", index, got, want[index])
		}
	}
}

func TestParseAcceptsLegacyProfileWithoutFunctionAccess(t *testing.T) {
	profile, err := Parse(strings.NewReader(functionAccessProfileYAML("")))
	if err != nil {
		t.Fatalf("Parse() legacy profile: %v", err)
	}
	if len(profile.FunctionAccess) != 0 {
		t.Fatalf("legacy function_access = %#v; want empty", profile.FunctionAccess)
	}
	legacyFingerprint, err := profile.Fingerprint()
	if err != nil {
		t.Fatalf("legacy Fingerprint(): %v", err)
	}
	explicitEmpty, err := Parse(strings.NewReader(functionAccessProfileYAML("function_access: []\n")))
	if err != nil {
		t.Fatalf("Parse() explicit empty function_access: %v", err)
	}
	emptyFingerprint, err := explicitEmpty.Fingerprint()
	if err != nil || emptyFingerprint != legacyFingerprint {
		t.Fatalf("empty expectation field changed legacy fingerprint: got %q, err %v", emptyFingerprint, err)
	}
}

func TestParseRejectsInvalidFunctionAccessExpectations(t *testing.T) {
	fixtures := []struct {
		name  string
		rules string
	}{
		{name: "non-GET method", rules: "- path: /api/reports\n  method: POST\n  allow_roles: [admin]\n  deny_roles: [user]\n"},
		{name: "relative path", rules: "- path: api/reports\n  method: GET\n  allow_roles: [admin]\n  deny_roles: [user]\n"},
		{name: "query", rules: "- path: /api/reports?view=all\n  method: GET\n  allow_roles: [admin]\n  deny_roles: [user]\n"},
		{name: "fragment", rules: "- path: /api/reports#all\n  method: GET\n  allow_roles: [admin]\n  deny_roles: [user]\n"},
		{name: "encoded path", rules: "- path: /api/%72eports\n  method: GET\n  allow_roles: [admin]\n  deny_roles: [user]\n"},
		{name: "path parameter", rules: "- path: /api/reports/{id}\n  method: GET\n  allow_roles: [admin]\n  deny_roles: [user]\n"},
		{name: "dot segment", rules: "- path: /api/../reports\n  method: GET\n  allow_roles: [admin]\n  deny_roles: [user]\n"},
		{name: "empty allow roles", rules: "- path: /api/reports\n  method: GET\n  allow_roles: []\n  deny_roles: [user]\n"},
		{name: "empty deny roles", rules: "- path: /api/reports\n  method: GET\n  allow_roles: [admin]\n  deny_roles: []\n"},
		{name: "unknown role", rules: "- path: /api/reports\n  method: GET\n  allow_roles: [root]\n  deny_roles: [user]\n"},
		{name: "overlapping roles", rules: "- path: /api/reports\n  method: GET\n  allow_roles: [admin, user]\n  deny_roles: [user]\n"},
		{name: "duplicate role", rules: "- path: /api/reports\n  method: GET\n  allow_roles: [admin, admin]\n  deny_roles: [user]\n"},
		{name: "duplicate mapping", rules: "- path: /api/reports\n  method: GET\n  allow_roles: [admin]\n  deny_roles: [user]\n- path: /api/reports\n  method: GET\n  allow_roles: [user]\n  deny_roles: [admin]\n"},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			if profile, err := Parse(strings.NewReader(functionAccessProfileYAML("function_access:\n" + indentFunctionAccessYAML(fixture.rules)))); err == nil {
				t.Fatalf("Parse() accepted invalid function_access: %#v", profile.FunctionAccess)
			}
		})
	}

	tooMany := "function_access:\n"
	for index := 0; index < maxFunctionAccessRules+1; index++ {
		tooMany += "  - path: /api/reports-" + strings.Repeat("x", index%3) + string(rune('a'+index/26)) + string(rune('a'+index%26)) + "\n    method: GET\n    allow_roles: [admin]\n    deny_roles: [user]\n"
	}
	if profile, err := Parse(strings.NewReader(functionAccessProfileYAML(tooMany))); err == nil {
		t.Fatalf("Parse() accepted more than %d function access rules: %d", maxFunctionAccessRules, len(profile.FunctionAccess))
	}
}

func TestFunctionAccessExpectationsAreIncludedCanonicallyInFingerprint(t *testing.T) {
	profile, err := Parse(strings.NewReader(functionAccessProfileYAML(`
function_access:
  - path: /api/reports
    method: GET
    allow_roles: [admin, user]
    deny_roles: [guest]
  - path: /api/audit
    method: GET
    allow_roles: [admin]
    deny_roles: [user]
`)))
	if err != nil {
		t.Fatalf("Parse(): %v", err)
	}
	fingerprint, err := profile.Fingerprint()
	if err != nil {
		t.Fatalf("Fingerprint(): %v", err)
	}
	reordered := profile
	reordered.FunctionAccess = []FunctionAccessExpectation{profile.FunctionAccess[1], profile.FunctionAccess[0]}
	reordered.FunctionAccess[0].AllowRoles = []string{"user", "admin"}
	reorderedFingerprint, err := reordered.Fingerprint()
	if err != nil || reorderedFingerprint != fingerprint {
		t.Fatalf("equivalent function-access order changed fingerprint: got %q, err %v", reorderedFingerprint, err)
	}
	changed := profile
	changed.FunctionAccess = append([]FunctionAccessExpectation(nil), profile.FunctionAccess...)
	for index := range changed.FunctionAccess {
		changed.FunctionAccess[index].AllowRoles = append([]string(nil), profile.FunctionAccess[index].AllowRoles...)
		changed.FunctionAccess[index].DenyRoles = append([]string(nil), profile.FunctionAccess[index].DenyRoles...)
	}
	changed.FunctionAccess[0].DenyRoles = []string{"guest"}
	changedFingerprint, err := changed.Fingerprint()
	if err != nil || changedFingerprint == fingerprint {
		t.Fatalf("function-access expectation change did not change fingerprint: got %q, err %v", changedFingerprint, err)
	}
}

func functionAccessProfileYAML(extra string) string {
	return `version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
  - id: admin_a
    role: admin
    auth:
      type: bearer-env
      token_env: PENTA_ADMIN_TOKEN
  - id: guest_a
    role: guest
    auth:
      type: cookie-env
      cookie_env: PENTA_GUEST_COOKIE
` + extra
}

func indentFunctionAccessYAML(value string) string {
	lines := strings.Split(strings.TrimSpace(value), "\n")
	for index, line := range lines {
		lines[index] = "  " + line
	}
	return strings.Join(lines, "\n") + "\n"
}
