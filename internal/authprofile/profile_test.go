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
