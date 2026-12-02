package dashboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/storage"
)

const dashboardTestHost = "127.0.0.1:43127"

func newTestServer(t *testing.T) (*Server, *storage.Store) {
	t.Helper()
	store, err := storage.Open(filepath.Join(t.TempDir(), "penta.db"))
	if err != nil {
		t.Fatalf("storage.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server, err := NewServer(store, dashboardTestHost)
	if err != nil {
		t.Fatalf("NewServer(): %v", err)
	}
	return server, store
}

func apiRequest(server *Server, method, path, host, origin string, body []byte, cookie *http.Cookie, csrf string, extraHeaders ...map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://"+host+path, bytes.NewReader(body))
	request.Host = host
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if len(body) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		request.Header.Set("Authorization", "Bearer "+cookie.Value)
	}
	if csrf != "" {
		request.Header.Set("X-CSRF-Token", csrf)
	}
	for _, headers := range extraHeaders {
		for name, value := range headers {
			request.Header.Set(name, value)
		}
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	return response
}

func TestDashboardScanAPIIncludesEngagementMetadata(t *testing.T) {
	server, store := newTestServer(t)
	const engagement = "PENTAGRA loopback test lab — аудит"
	if err := store.CreateScan(t.Context(), storage.ScanRecord{
		ID: "scan-engagement-api", EngagementID: "eng-engagement-api", EngagementName: engagement,
		ProfileID: "dns-server", Preset: "passive", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n",
		Targets: []string{"127.0.0.1"},
	}); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	var session struct {
		Session string `json:"session"`
	}
	if bootstrap.Code != http.StatusOK || json.Unmarshal(bootstrap.Body.Bytes(), &session) != nil || session.Session == "" {
		t.Fatalf("session bootstrap failed: status=%d body=%s", bootstrap.Code, bootstrap.Body.String())
	}
	response := apiRequest(server, http.MethodGet, "/api/scans?limit=10", dashboardTestHost, origin, nil, &http.Cookie{Value: session.Session}, "")
	var scans []storage.ScanSummary
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &scans) != nil {
		t.Fatalf("scan API response invalid: status=%d body=%s", response.Code, response.Body.String())
	}
	if len(scans) != 1 || scans[0].Engagement != engagement || scans[0].Profile != "dns-server" {
		t.Fatalf("scan API lost engagement/profile distinction: %#v", scans)
	}
	if scans[0].CompletedAt != nil || strings.Contains(response.Body.String(), "0001-01-01T00:00:00Z") {
		t.Fatalf("scan API represented an unknown completion time as a fabricated timestamp: %s", response.Body.String())
	}
}

func TestDashboardFindingHistoryAPIRequiresSessionAndReturnsSanitizedHistory(t *testing.T) {
	server, store := newTestServer(t)
	ctx := context.Background()
	started := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	scan := storage.ScanRecord{ID: "scan-finding-history-api", EngagementID: "eng-finding-history-api", EngagementName: "fixture lab", ProfileID: "web-application", Status: "completed", ScopeYAML: "engagement:\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: started}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	const privateEvidence = "private-history-evidence-content"
	finding := report.Finding{ID: "source-finding-api", Title: "Synthetic API finding", Description: "Sanitized history snapshot.", Category: "configuration", Severity: "low", Asset: "host-api", EvidenceID: "evidence-api"}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, report.Report{
		ID: scan.ID, Title: "Synthetic history report", GeneratedAt: started,
		Assets:   []report.Asset{{ID: "host-api", Type: "host", Name: "fixture.local"}},
		Evidence: []report.Evidence{{ID: "evidence-api", Kind: "fixture", Summary: "Synthetic history evidence", Content: privateEvidence}},
		Findings: []report.Finding{finding},
	}); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}
	canonicalID := report.StableFindingIdentityID(scan.EngagementID, finding)
	origin := "http://" + dashboardTestHost
	unauthenticated := apiRequest(server, http.MethodGet, "/api/findings/"+canonicalID+"/history", dashboardTestHost, origin, nil, nil, "")
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated finding history status=%d, want 401", unauthenticated.Code)
	}
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	var session struct {
		Session string `json:"session"`
	}
	if bootstrap.Code != http.StatusOK || json.Unmarshal(bootstrap.Body.Bytes(), &session) != nil || session.Session == "" {
		t.Fatalf("session bootstrap failed: status=%d body=%s", bootstrap.Code, bootstrap.Body.String())
	}
	response := apiRequest(server, http.MethodGet, "/api/findings/"+canonicalID+"/history", dashboardTestHost, origin, nil, &http.Cookie{Value: session.Session}, "")
	var history storage.FindingHistory
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &history) != nil {
		t.Fatalf("finding history response invalid: status=%d body=%s", response.Code, response.Body.String())
	}
	if history.FindingID != canonicalID || len(history.Events) != 1 || len(history.Events[0].EvidenceIDs) != 1 || !strings.Contains(response.Body.String(), "Sanitized history snapshot") || strings.Contains(response.Body.String(), privateEvidence) {
		t.Fatalf("finding history was incomplete or exposed evidence content: %#v %s", history, response.Body.String())
	}
	missing := apiRequest(server, http.MethodGet, "/api/findings/finding-missing/history", dashboardTestHost, origin, nil, &http.Cookie{Value: session.Session}, "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unknown finding history status=%d, want 404", missing.Code)
	}
}

func TestDashboardScanExecutionAPIRequiresSessionAndReturnsCoverageOnly(t *testing.T) {
	server, store := newTestServer(t)
	ctx := context.Background()
	started := time.Now().UTC()
	finished := started.Add(time.Second)
	scan := storage.ScanRecord{
		ID: "scan-coverage-api", EngagementID: "eng-coverage-api", EngagementName: "local fixture",
		ProfileID: "web-application", Preset: "standard", Status: "partial",
		ScopeYAML: "engagement:\n  name: local fixture\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: started,
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	const privateEvidence = "private-evidence-content-must-not-be-in-execution-response"
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, report.Report{
		ID: scan.ID, Title: "Synthetic coverage report", GeneratedAt: finished, ExecutionStatus: report.ExecutionPartial,
		Warnings: []string{"Saved task observations were not reused after a configuration change."},
		Scope:    report.AuditScope{Engagement: scan.EngagementName, Targets: scan.Targets},
		ModuleExecutions: []report.ModuleExecution{{
			ID: "execution-http", ModuleID: "http-analysis", Status: report.ExecutionPartial, Reason: "one required check failed",
			Failure: &report.ExecutionFailure{
				Code: report.ErrorDeadlineExceeded, Component: "http-analysis", Message: "task timeout token=private-error-token", Retryable: true,
			},
			Checks: []report.CheckResult{
				{ID: "http-head-root", Name: "HEAD /", ModuleID: "http-analysis", Required: true, Status: report.CheckCompleted, StartedAt: &started, FinishedAt: &finished, EvidenceIDs: []string{"evidence-coverage-api"}},
				{ID: "http-head-health", Name: "HEAD /health", ModuleID: "http-analysis", Required: true, Status: report.CheckFailed, ErrorCode: "fixture_failure", ErrorMessage: "synthetic fixture failure"},
			},
		}},
		Evidence: []report.Evidence{{ID: "evidence-coverage-api", Kind: "fixture", Summary: "synthetic response", Content: privateEvidence}},
	}); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}
	if attempt, err := store.BeginScanAttempt(ctx, scan.ID, "sha256:fixture-scope", "fixture-config", report.ReportSchemaVersion); err != nil || attempt != 2 {
		t.Fatalf("BeginScanAttempt() = %d, %v", attempt, err)
	}
	if err := store.UpdateScanStatus(ctx, scan.ID, "completed", finished, []byte(`{"status":"completed"}`)); err != nil {
		t.Fatalf("UpdateScanStatus(completed): %v", err)
	}

	origin := "http://" + dashboardTestHost
	unauthenticated := apiRequest(server, http.MethodGet, "/api/scans/scan-coverage-api/execution", dashboardTestHost, origin, nil, nil, "")
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("execution details without session returned %d, want 401", unauthenticated.Code)
	}
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	var session struct {
		Session string `json:"session"`
	}
	if bootstrap.Code != http.StatusOK || json.Unmarshal(bootstrap.Body.Bytes(), &session) != nil || session.Session == "" {
		t.Fatalf("session bootstrap failed: status=%d body=%s", bootstrap.Code, bootstrap.Body.String())
	}
	cookie := &http.Cookie{Value: session.Session}
	response := apiRequest(server, http.MethodGet, "/api/scans/scan-coverage-api/execution", dashboardTestHost, origin, nil, cookie, "")
	if response.Code != http.StatusOK {
		t.Fatalf("execution details status=%d body=%s", response.Code, response.Body.String())
	}
	var details struct {
		ExecutionStatus  report.ExecutionStatus   `json:"execution_status"`
		Coverage         report.CoverageSummary   `json:"coverage"`
		Warnings         []string                 `json:"warnings"`
		ModuleExecutions []report.ModuleExecution `json:"module_executions"`
		Attempts         []storage.ScanAttempt    `json:"attempts"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &details); err != nil {
		t.Fatalf("decode execution details: %v", err)
	}
	if details.ExecutionStatus != report.ExecutionPartial || details.Coverage.State != report.CoveragePartial || details.Coverage.RequiredChecks != 2 || details.Coverage.CompletedRequiredChecks != 1 || len(details.ModuleExecutions) != 1 || len(details.ModuleExecutions[0].Checks) != 2 || len(details.Attempts) != 2 || details.Attempts[0].Status != "partial" || details.Attempts[1].Status != "completed" {
		t.Fatalf("execution details lost coverage outcomes: %#v", details)
	}
	if details.ModuleExecutions[0].Failure == nil || details.ModuleExecutions[0].Failure.Code != report.ErrorDeadlineExceeded || !details.ModuleExecutions[0].Failure.Retryable {
		t.Fatalf("execution details lost typed failure: %#v", details.ModuleExecutions)
	}
	if len(details.Warnings) != 1 || !strings.Contains(details.Warnings[0], "were not reused") {
		t.Fatalf("execution details lost checkpoint warning: %#v", details.Warnings)
	}
	if strings.Contains(response.Body.String(), privateEvidence) || strings.Contains(response.Body.String(), "private-error-token") {
		t.Fatalf("execution details endpoint exposed report evidence content: %s", response.Body.String())
	}
	missing := apiRequest(server, http.MethodGet, "/api/scans/scan-unknown/execution", dashboardTestHost, origin, nil, cookie, "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing scan report returned %d, want 404: %s", missing.Code, missing.Body.String())
	}
}

func TestDashboardEvidenceAPIKeepsUnknownCollectionTimeAbsent(t *testing.T) {
	server, store := newTestServer(t)
	ctx := context.Background()
	started := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	scan := storage.ScanRecord{
		ID: "scan-unknown-api-time", EngagementID: "eng-unknown-api-time", EngagementName: "local fixture",
		ProfileID: "web-application", Preset: "standard", Status: "running",
		ScopeYAML: "engagement:\n  name: local fixture\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: started,
	}
	if err := store.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, report.Report{
		ID: scan.ID, Title: "Fixture", GeneratedAt: started, Scope: report.AuditScope{Engagement: scan.EngagementName, Targets: scan.Targets},
		Evidence: []report.Evidence{{
			ID: "evidence-1", Kind: "fixture", Summary: "synthetic observation",
			Content:  "Set-Cookie: sid=private-dashboard-cookie; Secure",
			Metadata: map[string]any{"session_token": "private-dashboard-session"},
		}},
	}); err != nil {
		t.Fatalf("PersistScanReport(): %v", err)
	}
	graph, err := store.GetDashboardGraph(ctx, storage.GraphQuery{Types: []string{"evidence"}, Limit: 10})
	if err != nil || len(graph.Nodes) != 1 {
		t.Fatalf("GetDashboardGraph(): nodes=%#v error=%v", graph.Nodes, err)
	}
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	var session struct {
		Session string `json:"session"`
	}
	if bootstrap.Code != http.StatusOK || json.Unmarshal(bootstrap.Body.Bytes(), &session) != nil || session.Session == "" {
		t.Fatalf("session bootstrap failed: status=%d body=%s", bootstrap.Code, bootstrap.Body.String())
	}
	response := apiRequest(server, http.MethodGet, "/api/evidence/"+graph.Nodes[0].ID, dashboardTestHost, origin, nil, &http.Cookie{Value: session.Session}, "")
	if response.Code != http.StatusOK {
		t.Fatalf("evidence API status=%d body=%s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "0001-01-01T00:00:00Z") || !strings.Contains(response.Body.String(), `"collected_at":null`) {
		t.Fatalf("evidence API fabricated an unknown collection timestamp: %s", response.Body.String())
	}
	for _, secret := range []string{"private-dashboard-cookie", "private-dashboard-session"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Errorf("evidence API leaked cookie/session value %q: %s", secret, response.Body.String())
		}
	}
	var evidence storage.DashboardEvidence
	if err := json.Unmarshal(response.Body.Bytes(), &evidence); err != nil {
		t.Fatalf("decode Dashboard evidence response: %v", err)
	}
	wantDigest := sha256.Sum256([]byte(evidence.Content))
	if evidence.SHA256 != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("Dashboard evidence digest = %q, want SHA-256 of redacted content %q", evidence.SHA256, evidence.Content)
	}
}

func TestDashboardAttachmentAPIUploadsRedactedTextAndDeletesWithConfirmation(t *testing.T) {
	server, _ := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	var session struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" || session.CSRF == "" {
		t.Fatalf("bootstrap returned no session credential or CSRF token: %s (%v)", bootstrap.Body.String(), err)
	}
	cookie := &http.Cookie{Value: session.Session}
	created := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"Attachment API"}`), cookie, session.CSRF)
	if created.Code != http.StatusCreated {
		t.Fatalf("note creation status = %d: %s", created.Code, created.Body.String())
	}
	var note storage.DashboardNote
	if err := json.Unmarshal(created.Body.Bytes(), &note); err != nil || note.ID == "" {
		t.Fatalf("created note is invalid: %s (%v)", created.Body.String(), err)
	}
	filename := "evidence.md"
	content := []byte("token=very-secret-value\nEvidence\n")
	upload := apiRequest(server, http.MethodPost, "/api/notes/"+note.ID+"/attachments", dashboardTestHost, origin, content, cookie, session.CSRF, map[string]string{"Content-Type": "application/octet-stream", "X-File-Name": filename})
	if upload.Code != http.StatusCreated {
		t.Fatalf("attachment upload status = %d: %s", upload.Code, upload.Body.String())
	}
	var attachment storage.DashboardAttachmentInfo
	if err := json.Unmarshal(upload.Body.Bytes(), &attachment); err != nil || attachment.ID == "" {
		t.Fatalf("created attachment is invalid: %s (%v)", upload.Body.String(), err)
	}
	download := apiRequest(server, http.MethodGet, "/api/notes/"+note.ID+"/attachments/"+attachment.ID, dashboardTestHost, origin, nil, cookie, "")
	if download.Code != http.StatusOK || strings.Contains(download.Body.String(), "very-secret-value") || !strings.Contains(download.Body.String(), "[REDACTED]") {
		t.Fatalf("attachment download was not redacted: status=%d body=%q", download.Code, download.Body.String())
	}
	if !strings.Contains(download.Header().Get("Content-Disposition"), filename) {
		t.Fatalf("attachment download did not set a safe filename: %q", download.Header().Get("Content-Disposition"))
	}
	deleteBody := []byte(`{"confirm":true}`)
	deleted := apiRequest(server, http.MethodDelete, "/api/notes/"+note.ID+"/attachments/"+attachment.ID, dashboardTestHost, origin, deleteBody, cookie, session.CSRF)
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("attachment delete status = %d: %s", deleted.Code, deleted.Body.String())
	}
}

func TestDashboardRequiresSessionAndRejectsHostHeaderInjection(t *testing.T) {
	server, _ := newTestServer(t)
	unauthorized := apiRequest(server, http.MethodGet, "/api/overview", dashboardTestHost, "", nil, nil, "")
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated overview status = %d, want 401", unauthorized.Code)
	}
	wrongHost := apiRequest(server, http.MethodGet, "/api/overview", "attacker.example", "", nil, nil, "")
	if wrongHost.Code != http.StatusMisdirectedRequest {
		t.Fatalf("wrong Host status = %d, want 421", wrongHost.Code)
	}
	root := apiRequest(server, http.MethodGet, "/", dashboardTestHost, "", nil, nil, "")
	if root.Code != http.StatusOK || !strings.Contains(root.Body.String(), "PENTAGRA") {
		t.Fatalf("dashboard root did not serve embedded UI: status=%d body=%q", root.Code, root.Body.String())
	}
	for _, header := range []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy", "X-Frame-Options"} {
		if root.Header().Get(header) == "" {
			t.Errorf("security response header %q is missing", header)
		}
	}
	if strings.Contains(root.Body.String(), "https://") || strings.Contains(root.Body.String(), "http://") {
		t.Fatal("dashboard HTML must not load external resources")
	}
}

func TestDashboardCapabilityBootstrapSessionAndCSRF(t *testing.T) {
	server, store := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	if cookies := bootstrap.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("bootstrap must not issue a host-wide cookie: %#v", cookies)
	}
	var session struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" || session.CSRF == "" {
		t.Fatalf("bootstrap returned no session credential or CSRF token: %s (%v)", bootstrap.Body.String(), err)
	}
	credential := &http.Cookie{Value: session.Session}
	cookieOnlyRequest := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	cookieOnlyRequest.Host = dashboardTestHost
	cookieOnlyRequest.Header.Set("Origin", origin)
	cookieOnlyRequest.AddCookie(&http.Cookie{Name: "penta_session", Value: session.Session})
	cookieOnlyResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(cookieOnlyResponse, cookieOnlyRequest)
	if cookieOnlyResponse.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only session status = %d, want 401", cookieOnlyResponse.Code)
	}
	reused := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if reused.Code != http.StatusUnauthorized {
		t.Fatalf("reused bootstrap token status = %d, want 401", reused.Code)
	}
	noCSRF := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"No CSRF"}`), credential, "")
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("note save without CSRF status = %d, want 403", noCSRF.Code)
	}
	badOrigin := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, "http://attacker.example", []byte(`{"title":"Bad origin"}`), credential, session.CSRF)
	if badOrigin.Code != http.StatusForbidden {
		t.Fatalf("note save with bad Origin status = %d, want 403", badOrigin.Code)
	}
	saved := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"Authorized note","content":"Local note","tags":["test"]}`), credential, session.CSRF)
	if saved.Code != http.StatusCreated {
		t.Fatalf("note save status = %d: %s", saved.Code, saved.Body.String())
	}
	var note storage.DashboardNote
	if err := json.Unmarshal(saved.Body.Bytes(), &note); err != nil || note.ID == "" {
		t.Fatalf("note was not persisted: %s (%v)", saved.Body.String(), err)
	}
	stored, err := store.GetDashboardNote(t.Context(), note.ID)
	if err != nil || stored.Title != "Authorized note" {
		t.Fatalf("stored note = %+v, %v", stored, err)
	}
}

func TestDashboardBootstrapDoesNotIssueHostWideSessionCookie(t *testing.T) {
	server, _ := newTestServer(t)
	origin := "http://" + dashboardTestHost
	body, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	response := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, body, nil, "")
	if response.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", response.Code, response.Body.String())
	}
	if cookies := response.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("bootstrap issued ambient cookies shared across loopback ports: %#v", cookies)
	}
	var session map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil || session["session"] == "" || session["csrf"] == "" {
		t.Fatalf("bootstrap did not return an origin-bound session credential and CSRF token: %s (%v)", response.Body.String(), err)
	}
}

func TestDashboardBootstrapRejectsCrossOriginAndWrongHost(t *testing.T) {
	server, _ := newTestServer(t)
	body, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	for _, test := range []struct {
		name   string
		host   string
		origin string
	}{
		{name: "wrong host", host: "localhost:43127", origin: "http://localhost:43127"},
		{name: "wrong origin", host: dashboardTestHost, origin: "http://localhost:43127"},
		{name: "missing origin", host: dashboardTestHost},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := apiRequest(server, http.MethodPost, "/api/session", test.host, test.origin, body, nil, "")
			if response.Code != http.StatusForbidden && response.Code != http.StatusMisdirectedRequest {
				t.Fatalf("bootstrap status = %d, want forbidden host/origin", response.Code)
			}
		})
	}
}

func TestDashboardNoteUpdateRoutePersistsExistingNote(t *testing.T) {
	server, store := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	var session struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" || session.CSRF == "" {
		t.Fatalf("bootstrap returned no session credential or CSRF token: %s (%v)", bootstrap.Body.String(), err)
	}
	cookie := &http.Cookie{Value: session.Session}
	created := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"Original","content":"Before"}`), cookie, session.CSRF)
	if created.Code != http.StatusCreated {
		t.Fatalf("note creation status = %d: %s", created.Code, created.Body.String())
	}
	var note storage.DashboardNote
	if err := json.Unmarshal(created.Body.Bytes(), &note); err != nil || note.ID == "" {
		t.Fatalf("created note is invalid: %s (%v)", created.Body.String(), err)
	}
	updated := apiRequest(server, http.MethodPut, "/api/notes/"+note.ID, dashboardTestHost, origin, []byte(`{"title":"Updated","content":"After"}`), cookie, session.CSRF)
	if updated.Code != http.StatusOK {
		t.Fatalf("note update status = %d: %s", updated.Code, updated.Body.String())
	}
	stored, err := store.GetDashboardNote(t.Context(), note.ID)
	if err != nil || stored.Title != "Updated" || stored.Content != "After" {
		t.Fatalf("updated note = %+v, %v", stored, err)
	}
}

func TestDashboardNoteDeleteRequiresConfirmation(t *testing.T) {
	server, _ := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	var session struct {
		Session string `json:"session"`
		CSRF    string `json:"csrf"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" || session.CSRF == "" {
		t.Fatalf("bootstrap returned no session credential or CSRF token: %s (%v)", bootstrap.Body.String(), err)
	}
	cookie := &http.Cookie{Value: session.Session}
	created := apiRequest(server, http.MethodPost, "/api/notes", dashboardTestHost, origin, []byte(`{"title":"Delete me"}`), cookie, session.CSRF)
	if created.Code != http.StatusCreated {
		t.Fatalf("note creation status = %d: %s", created.Code, created.Body.String())
	}
	var note storage.DashboardNote
	if err := json.Unmarshal(created.Body.Bytes(), &note); err != nil || note.ID == "" {
		t.Fatalf("created note is invalid: %s (%v)", created.Body.String(), err)
	}
	path := "/api/notes/" + note.ID
	withoutConfirmation := apiRequest(server, http.MethodDelete, path, dashboardTestHost, origin, []byte(`{"confirm":false}`), cookie, session.CSRF)
	if withoutConfirmation.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed deletion status = %d, want 400", withoutConfirmation.Code)
	}
	deleted := apiRequest(server, http.MethodDelete, path, dashboardTestHost, origin, []byte(`{"confirm":true}`), cookie, session.CSRF)
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("confirmed deletion status = %d: %s", deleted.Code, deleted.Body.String())
	}
	missing := apiRequest(server, http.MethodGet, path, dashboardTestHost, origin, nil, cookie, "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("deleted note lookup status = %d, want 404", missing.Code)
	}
}

func TestNotesExportReportsDatabaseFailureAsServerError(t *testing.T) {
	server, store := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	if bootstrap.Code != http.StatusOK {
		t.Fatalf("session bootstrap status = %d: %s", bootstrap.Code, bootstrap.Body.String())
	}
	var session map[string]string
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session["session"] == "" {
		t.Fatalf("bootstrap returned no session credential: %s (%v)", bootstrap.Body.String(), err)
	}
	cookie := &http.Cookie{Value: session["session"]}
	if err := store.Close(); err != nil {
		t.Fatalf("close storage: %v", err)
	}
	response := apiRequest(server, http.MethodGet, "/api/notes/export?format=obsidian", dashboardTestHost, origin, nil, cookie, "")
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("notes export database failure status = %d, want 500: %s", response.Code, response.Body.String())
	}
}

func TestGraphExportIsBlockedWhenIntegrityValidationFails(t *testing.T) {
	server, store := newTestServer(t)
	origin := "http://" + dashboardTestHost
	bootstrapBody, _ := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	bootstrap := apiRequest(server, http.MethodPost, "/api/session", dashboardTestHost, origin, bootstrapBody, nil, "")
	var session map[string]string
	if bootstrap.Code != http.StatusOK || json.Unmarshal(bootstrap.Body.Bytes(), &session) != nil || session["session"] == "" {
		t.Fatalf("session bootstrap failed: status=%d body=%s", bootstrap.Code, bootstrap.Body.String())
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close storage to inject integrity-check failure: %v", err)
	}
	response := apiRequest(server, http.MethodGet, "/api/export?format=json", dashboardTestHost, origin, nil, &http.Cookie{Value: session["session"]}, "")
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "integrity validation failed") {
		t.Fatalf("graph export status=%d body=%s; want integrity conflict", response.Code, response.Body.String())
	}
}
