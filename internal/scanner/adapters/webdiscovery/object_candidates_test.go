package webdiscovery

import (
	"strings"
	"testing"
)

func TestExtractObjectCandidatesFromTopLevelArray(t *testing.T) {
	got, err := extractObjectCandidates([]byte(`[{"id":"b-2","title":"second"},{"id":"a-1","title":"first"}]`), "application/json", "/projects", "project_id", 8)
	if err != nil {
		t.Fatalf("extractObjectCandidates(): %v", err)
	}
	if len(got) != 2 || got[0].ObjectSet != "projects" || got[0].IDField != "id" || got[0].ID != "a-1" || got[1].ID != "b-2" {
		t.Fatalf("candidates = %#v, want sorted project IDs a-1 and b-2", got)
	}
	if got[0].Fingerprint == "" || got[0].Fingerprint == got[1].Fingerprint {
		t.Fatalf("candidate fingerprints = %q and %q; want distinct non-empty values", got[0].Fingerprint, got[1].Fingerprint)
	}
}

func TestExtractObjectCandidatesFromNamedRootCollectionAndPathParameter(t *testing.T) {
	got, err := extractObjectCandidates([]byte(`{"projects":[{"project_id":"p-7"},{"project_id":42}]}`), "application/problem+json; charset=utf-8", "/v1/projects/", "project_id", 8)
	if err != nil {
		t.Fatalf("extractObjectCandidates(): %v", err)
	}
	if len(got) != 2 || got[0].ObjectSet != "projects" || got[0].IDField != "project_id" || got[0].ID != "42" || got[1].ID != "p-7" {
		t.Fatalf("candidates = %#v, want sorted project IDs 42 and p-7", got)
	}
}

func TestExtractObjectCandidatesFromRootDetailObject(t *testing.T) {
	got, err := extractObjectCandidates([]byte(`{"project_id":"p-7","name":"proposal"}`), "application/json", "/v1/projects/{project_id}", "project_id", 8)
	if err != nil {
		t.Fatalf("extractObjectCandidates(): %v", err)
	}
	if len(got) != 1 || got[0].ObjectSet != "projects" || got[0].IDField != "project_id" || got[0].ID != "p-7" || got[0].Fingerprint == "" {
		t.Fatalf("detail candidate = %#v; want one fingerprinted project candidate", got)
	}
}

func TestExtractObjectCandidatesDeduplicatesAndEnforcesCandidateLimit(t *testing.T) {
	got, err := extractObjectCandidates([]byte(`[{"id":"z"},{"id":"a"},{"id":"z"}]`), "application/json", "/things", "id", 2)
	if err != nil {
		t.Fatalf("extractObjectCandidates(): %v", err)
	}
	if len(got) != 2 || got[0].ObjectSet != "things" || got[0].IDField != "id" || got[0].ID != "a" || got[1].ID != "z" || got[0].Fingerprint == "" || got[1].Fingerprint == "" {
		t.Fatalf("candidates = %#v, want sorted unique fingerprinted IDs a and z", got)
	}
	if _, err := extractObjectCandidates([]byte(`[{"id":"a"},{"id":"b"},{"id":"c"}]`), "application/json", "/things", "id", 2); err == nil {
		t.Fatal("candidate overflow was accepted")
	}
}

func TestExtractObjectCandidatesRejectsUnsafeOrAmbiguousInputs(t *testing.T) {
	tests := []struct {
		name, body, mediaType, path, parameter string
	}{
		{name: "unsupported media", body: `[{"id":"a"}]`, mediaType: "text/json", path: "/things", parameter: "id"},
		{name: "invalid JSON", body: `[{"id":"a"}`, mediaType: "application/json", path: "/things", parameter: "id"},
		{name: "multiple JSON values", body: `[{"id":"a"}] []`, mediaType: "application/json", path: "/things", parameter: "id"},
		{name: "unsafe collection path", body: `[{"id":"a"}]`, mediaType: "application/json", path: "/things?x=1", parameter: "id"},
		{name: "sensitive matching field", body: `[{"token":"abc"}]`, mediaType: "application/json", path: "/things", parameter: "token"},
		{name: "sensitive key field", body: `[{"key":"private"}]`, mediaType: "application/json", path: "/things", parameter: "key"},
		{name: "ambiguous IDs", body: `[{"id":"a","thing_id":"b"}]`, mediaType: "application/json", path: "/things", parameter: "thing_id"},
		{name: "invalid candidate ID", body: `[{"id":"../private"}]`, mediaType: "application/json", path: "/things", parameter: "id"},
		{name: "dot path candidate ID", body: `[{"id":"."}]`, mediaType: "application/json", path: "/things", parameter: "id"},
		{name: "dot dot path candidate ID", body: `[{"id":".."}]`, mediaType: "application/json", path: "/things", parameter: "id"},
		{name: "duplicate JSON identifier keys", body: `[{"id":"owner-a","id":"owner-b"}]`, mediaType: "application/json", path: "/things", parameter: "id"},
		{name: "duplicate nested JSON keys", body: `[{"id":"owner-a","metadata":{"role":"user","role":"admin"}}]`, mediaType: "application/json", path: "/things", parameter: "id"},
		{name: "camel case sensitive path parameter", body: `[{"accessToken":"private"}]`, mediaType: "application/json", path: "/things", parameter: "accessToken"},
		{name: "camel case API key path parameter", body: `[{"apiKey":"private"}]`, mediaType: "application/json", path: "/things", parameter: "apiKey"},
		{name: "initialism API key path parameter", body: `[{"APIKey":"private"}]`, mediaType: "application/json", path: "/things", parameter: "APIKey"},
		{name: "camel case session path parameter", body: `[{"sessionId":"private"}]`, mediaType: "application/json", path: "/things", parameter: "sessionId"},
		{name: "camel case refresh token path parameter", body: `[{"refreshToken":"private"}]`, mediaType: "application/json", path: "/things", parameter: "refreshToken"},
		{name: "camel case client secret path parameter", body: `[{"clientSecret":"private"}]`, mediaType: "application/json", path: "/things", parameter: "clientSecret"},
		{name: "camel case session key path parameter", body: `[{"sessionKey":"private"}]`, mediaType: "application/json", path: "/things", parameter: "sessionKey"},
		{name: "camel case private key path parameter", body: `[{"privateKey":"private"}]`, mediaType: "application/json", path: "/things", parameter: "privateKey"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := extractObjectCandidates([]byte(tt.body), tt.mediaType, tt.path, tt.parameter, 8); err == nil || got != nil {
				t.Fatalf("extractObjectCandidates() = %#v, %v; want nil and an error", got, err)
			}
		})
	}
}

func TestExtractObjectCandidatesRejectsOversizedAndOverNestedBodies(t *testing.T) {
	if _, err := extractObjectCandidates([]byte(strings.Repeat(" ", (1<<20)+1)), "application/json", "/things", "id", 8); err == nil {
		t.Fatal("oversized body was accepted")
	}
	body := `[{"id":"a","nested":` + strings.Repeat("[", 40) + `0` + strings.Repeat("]", 40) + `}]`
	if _, err := extractObjectCandidates([]byte(body), "application/json", "/things", "id", 8); err == nil {
		t.Fatal("over-nested body was accepted")
	}
}
