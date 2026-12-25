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
