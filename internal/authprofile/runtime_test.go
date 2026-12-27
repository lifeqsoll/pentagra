package authprofile

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApplyReadOnlyCredentialsUsesBearerReferenceWithoutMutatingProfile(t *testing.T) {
	profile, err := Parse(strings.NewReader(`
version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
`))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "https://app.example.test/api/orders/42", nil)
	request.Header.Set("Cookie", "stale=previous-actor")
	secret := "fixture-bearer-secret"
	if err := profile.ApplyReadOnlyCredentials("user_a", request, func(name string) (string, bool) {
		return secret, name == "PENTA_USER_A_TOKEN"
	}); err != nil {
		t.Fatalf("ApplyReadOnlyCredentials(): %v", err)
	}
	if got := request.Header.Get("Authorization"); got != "Bearer "+secret {
		t.Fatalf("Authorization = %q, want the resolved bearer for this request", got)
	}
	if got := request.Header.Get("Cookie"); got != "" {
		t.Fatalf("stale Cookie header survived actor credential application: %q", got)
	}
	if strings.Contains(profile.Actors[0].Auth.TokenEnv, secret) {
		t.Fatal("auth-profile retained the resolved credential value")
	}
}

func TestApplyReadOnlyCredentialsInitializesNilHeader(t *testing.T) {
	profile, err := Parse(strings.NewReader(`
version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
`))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "https://app.example.test/api/orders", nil)
	request.Header = nil
	if err := profile.ApplyReadOnlyCredentials("user_a", request, func(string) (string, bool) { return "fixture-token", true }); err != nil {
		t.Fatalf("ApplyReadOnlyCredentials() with nil Header: %v", err)
	}
	if got := request.Header.Get("Authorization"); got != "Bearer fixture-token" {
		t.Fatalf("Authorization = %q, want fixture bearer header", got)
	}
}

func TestApplyReadOnlyCredentialsSupportsCookieAndOnlySameOrigin(t *testing.T) {
	profile, err := Parse(strings.NewReader(`
version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: cookie-env
      cookie_env: PENTA_USER_A_COOKIE
`))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("HEAD", "https://app.example.test/api/orders", nil)
	if err := profile.ApplyReadOnlyCredentials("user_a", request, func(name string) (string, bool) {
		return "session=fixture-session", name == "PENTA_USER_A_COOKIE"
	}); err != nil {
		t.Fatalf("ApplyReadOnlyCredentials(): %v", err)
	}
	if got := request.Header.Get("Cookie"); got != "session=fixture-session" || request.Header.Get("Authorization") != "" {
		t.Fatalf("cookie actor headers = %#v", request.Header)
	}

	for _, rawURL := range []string{"https://other.example.test/api/orders", "https://app.example.test:8443/api/orders"} {
		t.Run(rawURL, func(t *testing.T) {
			outside := httptest.NewRequest("GET", rawURL, nil)
			err := profile.ApplyReadOnlyCredentials("user_a", outside, func(string) (string, bool) {
				t.Fatal("secret lookup occurred for an out-of-origin request")
				return "", false
			})
			if err == nil || outside.Header.Get("Cookie") != "" {
				t.Fatalf("out-of-origin request was given credentials: request=%#v err=%v", outside, err)
			}
		})
	}
}

func TestApplyReadOnlyCredentialsRejectsWritesMissingSecretsAndUnsupportedLogin(t *testing.T) {
	profile, err := Parse(strings.NewReader(`
version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
  - id: form_user
    role: user
    auth:
      type: form-env
      login_url: https://app.example.test/login
      username_field: username
      password_field: password
      username_env: PENTA_FORM_USERNAME
      password_env: PENTA_FORM_PASSWORD
`))
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name    string
		actorID string
		method  string
		lookup  func(string) (string, bool)
		wantErr string
	}{
		{name: "POST is not an authenticated read", actorID: "user_a", method: "POST", lookup: func(string) (string, bool) { return "secret", true }, wantErr: "read-only"},
		{name: "missing secret", actorID: "user_a", method: "GET", lookup: func(string) (string, bool) { return "", false }, wantErr: "missing or invalid"},
		{name: "unsupported form flow", actorID: "form_user", method: "GET", lookup: func(string) (string, bool) { return "", false }, wantErr: "form login"},
		{name: "unknown actor", actorID: "missing", method: "GET", lookup: func(string) (string, bool) { return "secret", true }, wantErr: "actor"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, "https://app.example.test/api/orders", nil)
			err := profile.ApplyReadOnlyCredentials(test.actorID, request, test.lookup)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("ApplyReadOnlyCredentials() error = %v, want text %q", err, test.wantErr)
			}
			if strings.Contains(err.Error(), "secret") || request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
				t.Fatalf("error or request exposed credentials: error=%q headers=%#v", err, request.Header)
			}
		})
	}
}

func TestApplyReadOnlyCredentialsRejectsHostOverrideAndUnsafeSecrets(t *testing.T) {
	profile, err := Parse(strings.NewReader(`
version: 1
id: fixture-accounts
origin: https://app.example.test
actors:
  - id: user_a
    role: user
    auth:
      type: bearer-env
      token_env: PENTA_USER_A_TOKEN
`))
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest("GET", "https://app.example.test/api/orders", nil)
	request.Host = "other.example.test"
	if err := profile.ApplyReadOnlyCredentials("user_a", request, func(string) (string, bool) {
		t.Fatal("secret lookup occurred for a Host override outside the profile origin")
		return "", false
	}); err == nil || request.Header.Get("Authorization") != "" {
		t.Fatalf("Host override was accepted or received credentials: err=%v headers=%#v", err, request.Header)
	}

	for _, secret := range []string{"", " \t ", "value\r\nInjected: yes", strings.Repeat("a", 16*1024+1)} {
		t.Run("unsafe-secret", func(t *testing.T) {
			request := httptest.NewRequest("GET", "https://app.example.test/api/orders", nil)
			err := profile.ApplyReadOnlyCredentials("user_a", request, func(string) (string, bool) { return secret, true })
			if err == nil || request.Header.Get("Authorization") != "" || (secret != "" && strings.Contains(err.Error(), secret)) {
				t.Fatalf("unsafe secret was accepted or echoed: err=%v headers=%#v", err, request.Header)
			}
		})
	}
}

func TestNoRedirectClientDoesNotForwardCredentialsToRedirectTarget(t *testing.T) {
	requests := 0
	var redirectedRequest *http.Request
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://tenant.app.example.test/private"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    request,
			}, nil
		}
		redirectedRequest = request
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: request}, nil
	})
	client := NoRedirectClient(&http.Client{Transport: transport})
	request, err := http.NewRequest(http.MethodGet, "https://app.example.test/private", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer fixture-token")
	request.Header.Set("Cookie", "session=fixture-cookie")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("Get() = %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound || requests != 1 || redirectedRequest != nil {
		t.Fatalf("redirect was followed: status=%d requests=%d redirected=%#v", response.StatusCode, requests, redirectedRequest)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}
