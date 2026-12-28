package webvalidation

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
	"penta/internal/report"
	"penta/internal/requestgate"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestAdapterConfirmsReadOnlyBooleanSQLDifferentialWithoutPersistingBodies(t *testing.T) {
	server, db, requests := startReadOnlySQLFixture(t)
	defer server.Close()
	defer db.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/api/item", Method: http.MethodGet, Parameter: "id", ValueType: "integer", CheckSQLi: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Run status=%s reason=%q", result.Status, result.Reason)
	}
	if got := strings.Join(*requests, ","); got != "1,1 AND 1=1,1 AND 1=2,1'" {
		t.Fatalf("requests=%q, want baseline, two read-only boolean probes, and one parser-error corroboration probe", got)
	}
	if len(result.Findings) != 1 || result.Findings[0].Classification != report.FindingConfirmed || result.Findings[0].Category != "sqli" {
		t.Fatalf("findings=%#v, want one confirmed SQLi differential", result.Findings)
	}
	if result.Findings[0].VerificationStatus != report.VerificationVerified || result.Findings[0].ConfidenceClass != report.ConfidenceVerified {
		t.Fatalf("finding verification = %q/%q, want verified/verified", result.Findings[0].VerificationStatus, result.Findings[0].ConfidenceClass)
	}
	_, _, policyFindings, _ := report.ApplyConfidencePolicy(result.Evidence, result.Assets, result.Findings, result.Relations)
	if len(policyFindings) != 1 || policyFindings[0].Classification != report.FindingConfirmed || policyFindings[0].VerificationStatus != report.VerificationVerified {
		t.Fatalf("canonical confidence policy downgraded a verified SQL differential: %#v", policyFindings)
	}
	encoded := fmt.Sprintf("%#v%#v", result.Findings, result.Evidence)
	for _, secret := range []string{"synthetic-one", "record\\\":null", "1 AND 1=1", "1 AND 1=2"} {
		if strings.Contains(encoded, secret) {
			t.Errorf("response body or raw probe value leaked into result: %q", secret)
		}
	}
	if len(result.Evidence) == 0 || !strings.Contains(result.Evidence[0].Content, "true_differs_from_false") {
		t.Fatalf("safe differential evidence missing: %#v", result.Evidence)
	}
}

func TestAdapterDoesNotConfirmBooleanDifferentialWithoutDatabaseErrorCorroboration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("id") {
		case "1", "1 AND 1=1":
			_, _ = fmt.Fprint(w, `{"record":"synthetic-one"}`)
		case "1 AND 1=2":
			_, _ = fmt.Fprint(w, `{"record":null}`)
		default:
			_, _ = fmt.Fprint(w, `{"record":null}`)
		}
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/api/item", Method: http.MethodGet, Parameter: "id", ValueType: "integer", CheckSQLi: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if len(result.Findings) != 1 || result.Findings[0].Classification != report.FindingPotentialIssue || result.Findings[0].VerificationStatus != report.VerificationUnverified {
		t.Fatalf("un-correlated boolean differential = %#v, want an unverified candidate", result.Findings)
	}
	if strings.Contains(strings.ToLower(result.Findings[0].Title), "verified") {
		t.Fatalf("response branching alone was overstated as verified SQLi: %#v", result.Findings[0])
	}
	_, _, findings, _ := report.ApplyConfidencePolicy(result.Evidence, result.Assets, result.Findings, nil)
	if len(findings) != 1 || findings[0].Classification != report.FindingPotentialIssue || findings[0].VerificationStatus != report.VerificationUnverified {
		t.Fatalf("canonical policy changed the uncorrelated signal into a confirmed or insufficient-evidence claim: %#v", findings)
	}
}

func TestAdapterReportsOnlyCandidateForInertUnescapedHTMLMarker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<html><body>search result %s</body></html>`, r.URL.Query().Get("q"))
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/search", Method: http.MethodGet, Parameter: "q", CheckXSS: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted {
		t.Fatalf("Run status=%s reason=%q", result.Status, result.Reason)
	}
	if len(result.Findings) != 1 || result.Findings[0].Classification != report.FindingPotentialIssue || result.Findings[0].VerificationStatus != report.VerificationUnverified {
		t.Fatalf("findings=%#v, want one unverified XSS candidate", result.Findings)
	}
	if strings.Contains(strings.ToLower(result.Findings[0].Description), "confirmed") {
		t.Fatalf("inert marker was overstated as confirmed XSS: %#v", result.Findings[0])
	}
	_, _, policyFindings, _ := report.ApplyConfidencePolicy(result.Evidence, result.Assets, result.Findings, result.Relations)
	if len(policyFindings) != 1 || policyFindings[0].Classification != report.FindingPotentialIssue {
		t.Fatalf("canonical confidence policy did not preserve the XSS candidate: %#v", policyFindings)
	}
	encoded := fmt.Sprintf("%#v%#v", result.Findings, result.Evidence)
	if strings.Contains(encoded, "<penta-probe") {
		t.Fatalf("raw marker payload leaked into report metadata: %s", encoded)
	}
}

func TestAdapterKeepsSQLParserErrorAtCandidateConfidence(t *testing.T) {
	var values []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		value := r.URL.Query().Get("search")
		values = append(values, value)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(value, "'") {
			_, _ = fmt.Fprint(w, `{"error":"You have an error in your SQL syntax"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"items":[]}`)
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/search", Method: http.MethodGet, Parameter: "search", ValueType: "string", CheckSQLi: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if len(values) != 2 || values[0] != "PENTA-CONTROL" || values[1] != "PENTA-CONTROL'" {
		t.Fatalf("SQL error probes = %q; want only baseline and one quote probe", values)
	}
	if len(result.Findings) != 1 || result.Findings[0].Classification != report.FindingPotentialIssue {
		t.Fatalf("findings=%#v, want an SQL parser error candidate", result.Findings)
	}
	if len(result.Evidence) != 1 || !strings.Contains(strings.ToLower(result.Evidence[0].Interpretation), "appeared after") {
		t.Fatalf("positive parser-error evidence is not supported by its observation: %#v", result.Evidence)
	}
	_, _, findings, _ := report.ApplyConfidencePolicy(result.Evidence, result.Assets, result.Findings, nil)
	if len(findings) != 1 || findings[0].Classification != report.FindingPotentialIssue {
		t.Fatalf("canonical report policy changed SQL parser candidate classification: %#v", findings)
	}
	encoded := fmt.Sprintf("%#v%#v", result.Findings, result.Evidence)
	if strings.Contains(encoded, "You have an error in your SQL syntax") || strings.Contains(encoded, "PENTA-CONTROL'") {
		t.Fatalf("response body or raw probe value leaked: %s", encoded)
	}
}

func TestAdapterReportsNegativeSQLParserErrorEvidenceAccurately(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"items":[]}`)
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/search", Method: http.MethodGet, Parameter: "query", CheckSQLi: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if len(result.Findings) != 0 || len(result.Evidence) != 1 || strings.Contains(strings.ToLower(result.Evidence[0].Interpretation), "appeared after") {
		t.Fatalf("no-error result was described as a database parser error: findings=%#v evidence=%#v", result.Findings, result.Evidence)
	}
}

func TestAdapterEmitsFailedCheckWhenBoundedResponseCannotBeRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(strings.Repeat("x", maxBodyBytes+1)))
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/search", Method: http.MethodGet, Parameter: "q", CheckXSS: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || len(result.Checks) != 1 || result.Checks[0].Status != report.CheckFailed || result.Checks[0].ErrorMessage == "" {
		t.Fatalf("oversized-response result = status %s checks %#v reason %q; route-level failure must be visible", result.Status, result.Checks, result.Reason)
	}
}

func TestAdapterDoesNotReportHTMLMarkerEscapedByTheApplication(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<p>%s</p>`, html.EscapeString(r.URL.Query().Get("q")))
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/search", Method: http.MethodGet, Parameter: "q", CheckXSS: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if len(result.Findings) != 0 || len(result.Checks) != 1 || result.Checks[0].Status != report.CheckCompleted {
		t.Fatalf("escaped marker response = findings %#v checks %#v; want completed check with no finding", result.Findings, result.Checks)
	}
	if len(result.Evidence) != 1 || !strings.Contains(strings.ToLower(result.Evidence[0].Interpretation), "not reflected") {
		t.Fatalf("negative reflection result is not stated accurately in evidence: %#v", result.Evidence)
	}
}

func TestAdapterDeniesPOSTMarkerWithoutAllIndependentGates(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if requests != 0 || result.Status != report.ExecutionDeniedScope {
		t.Fatalf("Run status=%s requests=%d reason=%q; marker POST must require scope grant and current-run consent", result.Status, requests, result.Reason)
	}
}

func TestAdapterDeniesPOSTMarkerWithoutScopeGrantEvenWhenRunConsentExists(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if requests != 0 || result.Status != report.ExecutionDeniedScope {
		t.Fatalf("Run status=%s requests=%d reason=%q; per-run consent must not replace the scope POST grant", result.Status, requests, result.Reason)
	}
}

func TestAdapterDeniesMarkerPOSTWhenScopeDoesNotAllowMethod(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	// The policy flag and run consent cannot override the explicit method list.
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if requests != 0 || result.Status != report.ExecutionDeniedScope {
		t.Fatalf("Run status=%s requests=%d reason=%q; POST must also be in allowed_methods", result.Status, requests, result.Reason)
	}
}

func TestTaskSerializationDoesNotPersistRunTimePOSTConsent(t *testing.T) {
	task := scanner.Task{PostConsent: true}
	encoded, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "post_consent") {
		t.Fatalf("run-time POST consent was serialized into a checkpoint: %s", encoded)
	}
}

func TestAdapterPostsOnlyPlainMarkerAfterScopedConsent(t *testing.T) {
	var requestMethod, requestBody, requestType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestMethod = r.Method
		requestType = r.Header.Get("Content-Type")
		body := make([]byte, 4096)
		n, _ := r.Body.Read(body)
		requestBody = string(body[:n])
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true,
	}}
	result := (Adapter{}).Run(withPOSTMarkerTestRecorder(context.Background()), task)
	if result.Status != report.ExecutionCompleted || requestMethod != http.MethodPost || !strings.HasPrefix(requestType, "application/x-www-form-urlencoded") {
		t.Fatalf("Run status=%s request=%s type=%q reason=%q", result.Status, requestMethod, requestType, result.Reason)
	}
	values, err := url.ParseQuery(requestBody)
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 1 || len(values["message"]) != 1 || !strings.HasPrefix(values.Get("message"), "Hello from PENTAGRA ") {
		t.Fatalf("POST body = %q; want only the harmless PENTAGRA marker field", requestBody)
	}
	if len(result.Findings) != 0 || len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, "persistence_unverified") {
		t.Fatalf("POST marker result overstated persistence/XSS or omitted evidence: findings=%#v evidence=%#v", result.Findings, result.Evidence)
	}
}

func TestAdapterRecordsPOSTAttemptWithoutReadingOrPersistingResponseBody(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(strings.Repeat("synthetic response body ", maxBodyBytes/4)))
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true,
	}}
	result := (Adapter{}).Run(withPOSTMarkerTestRecorder(context.Background()), task)
	if requests != 1 || result.Status != report.ExecutionCompleted || len(result.Evidence) != 1 {
		t.Fatalf("Run status=%s requests=%d evidence=%#v reason=%q; successful POST metadata must be recorded even with a large body", result.Status, requests, result.Evidence, result.Reason)
	}
	encoded := fmt.Sprintf("%#v%#v", result.Evidence, result.Findings)
	if strings.Contains(encoded, "synthetic response body") || !strings.Contains(encoded, "persistence_unverified") {
		t.Fatalf("POST response body must not be retained and persistence must remain explicit: %s", encoded)
	}
}

func TestAdapterReadOnlyVerifiesPlainPOSTMarkerAtSameOriginLocation(t *testing.T) {
	var marker string
	var postRequests, readRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			postRequests++
			body := make([]byte, 4096)
			n, _ := r.Body.Read(body)
			values, _ := url.ParseQuery(string(body[:n]))
			marker = values.Get("message")
			w.Header().Set("Location", "/records/penta-test-1")
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			readRequests++
			if r.URL.Path == "/records/penta-test-1" {
				_, _ = fmt.Fprint(w, marker)
				return
			}
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true,
	}}
	result := (Adapter{}).Run(withPOSTMarkerTestRecorder(context.Background()), task)
	if result.Status != report.ExecutionCompleted || postRequests != 1 || readRequests != 1 {
		t.Fatalf("Run status=%s POST=%d readback=%d reason=%q; want one authorized POST and one scoped GET readback", result.Status, postRequests, readRequests, result.Reason)
	}
	if !strings.HasPrefix(marker, "Hello from PENTAGRA ") || len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, "persistence_observed") {
		t.Fatalf("marker persistence result = marker %q evidence %#v", marker, result.Evidence)
	}
	if strings.Contains(result.Evidence[0].Content, marker) || !strings.Contains(result.Evidence[0].Content, "/records/penta-test-1") {
		t.Fatalf("evidence must include the safe route but omit marker text: %s", result.Evidence[0].Content)
	}
	if len(result.Findings) != 0 {
		t.Fatalf("plain marker persistence was incorrectly reported as XSS: %#v", result.Findings)
	}
}

func TestAdapterDoesNotReadBackExternalLocationAfterPOST(t *testing.T) {
	var postRequests, externalRequests int
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { externalRequests++ }))
	defer external.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected origin method %s", r.Method)
			return
		}
		postRequests++
		w.Header().Set("Location", external.URL+"/record")
		w.WriteHeader(http.StatusCreated)
	}))
	defer origin.Close()

	task := validationTask(t, origin.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: origin.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true,
	}}
	result := (Adapter{}).Run(withPOSTMarkerTestRecorder(context.Background()), task)
	if result.Status != report.ExecutionCompleted || postRequests != 1 || externalRequests != 0 {
		t.Fatalf("Run status=%s POST=%d external readback=%d reason=%q; external Location must never be requested", result.Status, postRequests, externalRequests, result.Reason)
	}
	if len(result.Evidence) != 1 || !strings.Contains(result.Evidence[0].Content, "persistence_unverified") {
		t.Fatalf("external Location must leave persistence unverified: %#v", result.Evidence)
	}
}

func TestAdapterDoesNotSendPOSTWithoutDurableAttemptRecorder(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true}}

	result := (Adapter{}).Run(context.Background(), task)
	if requests != 0 || result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "durable") {
		t.Fatalf("POST without durable attempt recorder: requests=%d status=%s reason=%q", requests, result.Status, result.Reason)
	}
}

func TestAdapterPersistsPOSTIntentBeforeNetworkIO(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true}}
	var journalCalls int
	ctx := requestgate.WithPOSTMarkerAttemptRecorder(context.Background(), func(_ context.Context, attempt requestgate.POSTMarkerAttempt) error {
		journalCalls++
		if requests != 0 {
			t.Fatalf("POST reached the fixture before the durable intent callback")
		}
		if attempt.TaskID != task.ID || attempt.Method != http.MethodPost || attempt.Parameter != "message" || attempt.MarkerID == "" {
			t.Fatalf("durable attempt omitted candidate identity: %#v", attempt)
		}
		return nil
	})
	result := (Adapter{}).Run(ctx, task)
	if journalCalls != 1 || requests != 1 || result.Status != report.ExecutionCompleted {
		t.Fatalf("POST intent/dispatch counts or result = callback:%d requests:%d status:%s reason:%q", journalCalls, requests, result.Status, result.Reason)
	}
}

func TestAdapterRecordsUnknownPOSTOutcomeAfterServerReceivesMarker(t *testing.T) {
	received := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received <- string(body)
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{URL: server.URL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true}}

	result := (Adapter{ResponseHeaderWait: 50 * time.Millisecond}).Run(withPOSTMarkerTestRecorder(context.Background()), task)
	select {
	case body := <-received:
		if !strings.Contains(body, "Hello+from+PENTAGRA+") {
			t.Fatalf("fixture received unexpected marker body %q", body)
		}
	case <-time.After(time.Second):
		t.Fatal("fixture did not receive the marker before its response timed out")
	}
	if result.Status != report.ExecutionPartial || len(result.Evidence) != 1 {
		t.Fatalf("ambiguous POST outcome was not retained: status=%s evidence=%#v reason=%q", result.Status, result.Evidence, result.Reason)
	}
	var content map[string]any
	if err := json.Unmarshal([]byte(result.Evidence[0].Content), &content); err != nil {
		t.Fatalf("decode uncertain POST evidence: %v", err)
	}
	if content["persistence"] != "submission_outcome_unknown" || content["marker_may_remain"] != true || content["marker_id"] == "" {
		t.Fatalf("uncertain POST evidence lost retry risk or marker identity: %#v", content)
	}
	if strings.Contains(result.Evidence[0].Content, "Hello from PENTAGRA") {
		t.Fatalf("marker value was retained in evidence: %s", result.Evidence[0].Content)
	}
}

func TestPOSTMarkerIDsAreUniqueAcrossAttempts(t *testing.T) {
	first, err := randomPOSTMarkerID()
	if err != nil {
		t.Fatalf("first marker ID: %v", err)
	}
	second, err := randomPOSTMarkerID()
	if err != nil {
		t.Fatalf("second marker ID: %v", err)
	}
	if first == second || !strings.HasPrefix(first, "penta-") || !strings.HasPrefix(second, "penta-") {
		t.Fatalf("marker IDs are not unique PENTAGRA IDs: first=%q second=%q", first, second)
	}
}

func TestAdapterDoesNotClassifyPreWriteConnectionRefusalAsUnknownSubmission(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	serverURL := server.URL
	server.Close()
	task := validationTask(t, serverURL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{URL: serverURL + "/test-comments", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true}}
	result := (Adapter{}).Run(withPOSTMarkerTestRecorder(context.Background()), task)
	if len(result.Evidence) != 1 {
		t.Fatalf("pre-write failure evidence=%#v reason=%q", result.Evidence, result.Reason)
	}
	var content map[string]any
	if err := json.Unmarshal([]byte(result.Evidence[0].Content), &content); err != nil {
		t.Fatalf("decode pre-write evidence: %v", err)
	}
	if content["persistence"] != "not_sent" || content["marker_may_remain"] != false {
		t.Fatalf("pre-write refusal was misclassified as ambiguous POST: %#v", content)
	}
}

func withPOSTMarkerTestRecorder(ctx context.Context) context.Context {
	return requestgate.WithPOSTMarkerAttemptRecorder(ctx, func(context.Context, requestgate.POSTMarkerAttempt) error { return nil })
}

func TestAdapterDeniesMarkerPOSTToBusinessActionPathEvenWithConsent(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.PostConsent = true
	task.AuthorizedScope.Policy.AllowPost = true
	task.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/checkout", Method: http.MethodPost, Parameter: "message", CheckXSS: true, MarkerAllowed: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if requests != 0 || result.Status != report.ExecutionDeniedScope || len(result.Checks) != 1 || result.Checks[0].Status != report.CheckSkipped {
		t.Fatalf("Run status=%s requests=%d checks=%#v; business action route must be denied before POST", result.Status, requests, result.Checks)
	}
}

func TestSensitiveParameterDoesNotRejectAuthorButRejectsAuthToken(t *testing.T) {
	if sensitiveParameter("author_id") {
		t.Fatal("ordinary author field should remain eligible")
	}
	if !sensitiveParameter("auth_token") || !sensitiveParameter("Authorization") {
		t.Fatal("authentication credential fields should be rejected")
	}
}

func TestAdapterSkipsResetActionLikeGETRoute(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/account/reset/fixture-reset-token", Method: http.MethodGet, Parameter: "q", CheckXSS: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if requests != 0 || result.Status != report.ExecutionCompleted || len(result.Checks) != 1 || result.Checks[0].Status != report.CheckSkipped {
		t.Fatalf("Run status=%s requests=%d checks=%#v; reset-link route must be inventoried but not requested", result.Status, requests, result.Checks)
	}
}

func TestAdapterRedactsOpaquePathTokensFromEvidenceAndAssets(t *testing.T) {
	const secretPathToken = "supersecretopaquevalue0123456789"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<p>%s</p>`, r.URL.Query().Get("q"))
	}))
	defer server.Close()

	task := validationTask(t, server.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: server.URL + "/public/" + secretPathToken + "/search", Method: http.MethodGet, Parameter: "q", CheckXSS: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	encoded := fmt.Sprintf("%#v%#v%#v", result.Assets, result.Evidence, result.Findings)
	if strings.Contains(encoded, secretPathToken) || !strings.Contains(encoded, "{redacted}") {
		t.Fatalf("opaque path token should be redacted from persisted route evidence: %s", encoded)
	}
}

func TestSafePathRedactsSensitiveKeysAndDoesNotExposeTruncatedTokenPrefixes(t *testing.T) {
	got := safePath("/api/auth-token/fixture-secret-value/view")
	if got != "/api/auth-token/{redacted}/view" {
		t.Fatalf("safePath(auth token) = %q, want redacted token segment", got)
	}
	const secretPrefix = "supersecretopaquevalue0123456789"
	long := "/public/" + strings.Repeat("x", 490) + secretPrefix
	got = safePath(long)
	if strings.Contains(got, "supersecret") {
		t.Fatalf("safePath leaked token prefix when truncating a long route: %q", got)
	}
}

func TestAdapterRejectsUnapprovedResolvedIPBeforeDial(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := 0
	if _, err := fmt.Sscan(parsed.Port(), &port); err != nil {
		t.Fatal(err)
	}
	parsedTarget, err := target.Parse("http://app.example.test:" + strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	task := validationTask(t, server.URL)
	task.Target = parsedTarget[0]
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: "http://app.example.test:" + strconv.Itoa(port) + "/search", Method: http.MethodGet, Parameter: "q", CheckXSS: true,
	}}
	task.AuthorizedScope.Targets = scope.Targets{Domains: []string{"app.example.test"}}
	result := (Adapter{Resolver: fixedResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.25")}}}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || requests != 0 {
		t.Fatalf("Run status=%s requests=%d reason=%q; unapproved DNS answer must be blocked before dial", result.Status, requests, result.Reason)
	}
}

func TestAdapterDoesNotFollowGETRedirects(t *testing.T) {
	var originRequests, externalRequests int
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { externalRequests++ }))
	defer external.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originRequests++
		http.Redirect(w, r, external.URL+"/escaped", http.StatusFound)
	}))
	defer origin.Close()

	task := validationTask(t, origin.URL)
	task.WebProbeTargets = []scanner.WebProbeTarget{{
		URL: origin.URL + "/search", Method: http.MethodGet, Parameter: "q", CheckXSS: true,
	}}
	result := (Adapter{}).Run(context.Background(), task)
	if result.Status != report.ExecutionCompleted || originRequests != 1 || externalRequests != 0 {
		t.Fatalf("Run status=%s origin=%d external=%d reason=%q; redirect must not be followed", result.Status, originRequests, externalRequests, result.Reason)
	}
}

func startReadOnlySQLFixture(t *testing.T) (*httptest.Server, *sql.DB, *[]string) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE penta_fixture_items (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		_ = db.Close()
		t.Fatalf("create local SQL fixture: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO penta_fixture_items (id, value) VALUES (1, 'synthetic-one')`); err != nil {
		_ = db.Close()
		t.Fatalf("seed local SQL fixture: %v", err)
	}
	var requestedValues []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		value := r.URL.Query().Get("id")
		requestedValues = append(requestedValues, value)
		var record string
		err := db.QueryRow(`SELECT value FROM penta_fixture_items WHERE id = ` + value).Scan(&record)
		w.Header().Set("Content-Type", "application/json")
		if err == sql.ErrNoRows {
			_, _ = fmt.Fprint(w, `{"record":null}`)
			return
		}
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w, `{"error":"SQLite error: %s"}`, err.Error())
			return
		}
		_, _ = fmt.Fprintf(w, `{"record":%q}`, record)
	}))
	return server, db, &requestedValues
}

type fixedResolver struct {
	addresses []netip.Addr
}

func (resolver fixedResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return append([]netip.Addr(nil), resolver.addresses...), nil
}

func validationTask(t *testing.T, rawURL string) scanner.Task {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	port := 80
	if parsed.Port() != "" {
		fmt.Sscan(parsed.Port(), &port)
	}
	parsedTarget, err := target.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return scanner.Task{
		ID: "web-parameter-validation-fixture", ModuleID: moduleID, ProfileID: "web-application",
		Target: parsedTarget[0], Port: port, Action: scope.ActionActive, Category: "http", Method: taskMethod,
		Rate: 1000, Concurrency: 1, HostsRequested: 1, Timeout: 5 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "local fixture", Authorized: true},
			Targets:    scope.Targets{IPs: []string{"127.0.0.1", "::1"}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 1000, MaxConcurrency: 1, MaxHosts: 1,
				AllowedPorts: []int{port}, AllowedMethods: []string{"GET"}, AllowedCategories: []string{"http"},
			},
		},
	}
}
