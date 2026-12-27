package authprofile

import (
	"fmt"
	"net/http"
	"strings"
)

const maxRuntimeCredentialSize = 16 * 1024

// ApplyReadOnlyCredentials applies one actor's bearer or cookie reference to a
// same-origin GET or HEAD request. The resolved value stays in the request
// header in memory and is never copied into the profile or an error message.
// Form login is intentionally unsupported here because it requires a separate
// stateful login flow and a verified request gate. Callers must use
// NoRedirectClient or perform redirects manually with fresh origin and scope
// authorization before applying credentials to each request.
func (profile Profile) ApplyReadOnlyCredentials(actorID string, request *http.Request, lookup func(string) (string, bool)) error {
	if request != nil {
		if request.Header == nil {
			request.Header = make(http.Header)
		}
		request.Header.Del("Authorization")
		request.Header.Del("Cookie")
	}
	if request == nil || request.URL == nil || request.URL.Opaque != "" {
		return fmt.Errorf("authenticated request is invalid")
	}
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		return fmt.Errorf("authenticated runtime permits read-only GET and HEAD requests")
	}
	if request.URL.User != nil {
		return fmt.Errorf("authenticated request origin is invalid")
	}
	profileOrigin, err := normalizeOrigin(profile.Origin)
	if err != nil {
		return fmt.Errorf("auth-profile origin is invalid")
	}
	requestOrigin, err := normalizeOrigin(request.URL.Scheme + "://" + request.URL.Host)
	if err != nil || requestOrigin != profileOrigin {
		return fmt.Errorf("authenticated request is outside the auth-profile origin")
	}
	if request.Host != "" {
		hostOverrideOrigin, err := normalizeOrigin(request.URL.Scheme + "://" + request.Host)
		if err != nil || hostOverrideOrigin != profileOrigin {
			return fmt.Errorf("authenticated request is outside the auth-profile origin")
		}
	}
	if lookup == nil {
		return fmt.Errorf("credential environment lookup is unavailable")
	}

	var actor *Actor
	for index := range profile.Actors {
		if profile.Actors[index].ID == actorID {
			actor = &profile.Actors[index]
			break
		}
	}
	if actor == nil {
		return fmt.Errorf("auth-profile actor is unavailable")
	}

	var reference string
	switch actor.Auth.Type {
	case "bearer-env":
		reference = actor.Auth.TokenEnv
	case "cookie-env":
		reference = actor.Auth.CookieEnv
	case "form-env":
		return fmt.Errorf("form login is not supported by the read-only credential runtime")
	default:
		return fmt.Errorf("auth-profile actor authentication type is unsupported")
	}
	if !validEnvironmentName(reference) {
		return fmt.Errorf("auth-profile actor credential reference is invalid")
	}
	value, found := lookup(reference)
	value = strings.TrimSpace(value)
	if !found || !validRuntimeHeaderValue(value) {
		return fmt.Errorf("auth-profile actor credential is missing or invalid")
	}
	if actor.Auth.Type == "bearer-env" && !validBearerToken(value) {
		return fmt.Errorf("auth-profile actor credential is missing or invalid")
	}
	if actor.Auth.Type == "bearer-env" {
		request.Header.Set("Authorization", "Bearer "+value)
	} else {
		request.Header.Set("Cookie", value)
	}
	return nil
}

// NoRedirectClient returns a shallow copy of base that returns redirect
// responses to its caller without sending a second request. This prevents
// net/http from forwarding an applied credential header to a redirect target.
// Redirects may be followed manually only after the caller rechecks origin and
// current authorization scope. A nil base uses http.DefaultClient.
func NoRedirectClient(base *http.Client) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client
}

func validRuntimeHeaderValue(value string) bool {
	if value == "" || len(value) > maxRuntimeCredentialSize {
		return false
	}
	for _, char := range value {
		if char < 0x20 || char == 0x7f {
			return false
		}
	}
	return true
}

func validBearerToken(value string) bool {
	if value == "" {
		return false
	}
	paddingStarted := false
	for _, char := range value {
		if char == '=' {
			paddingStarted = true
			continue
		}
		if paddingStarted || !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || strings.ContainsRune("-._~+/", char)) {
			return false
		}
	}
	return true
}
