package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"penta/internal/dashboard"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/storage"
)

const acceptanceDashboardHost = "127.0.0.1:43127"

func TestProductionReadinessEndToEndAcceptance(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)

	var requests atomic.Int32
	lab := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Method != http.MethodHead || request.URL.Path != "/" {
			t.Errorf("lab request = %s %s, want HEAD /", request.Method, request.URL.Path)
		}
		response.Header().Set("Server", "PHP/7.4.33")
		response.WriteHeader(http.StatusOK)
	}))
	defer lab.Close()
	port := testServerPort(t, lab.URL)

	engagementName := "PENTAGRA loopback test lab — аудит"
	scopePath := writeProfileScope(t, port, "http", "HEAD")
	scopeDocument, err := os.ReadFile(scopePath)
	if err != nil {
		t.Fatal(err)
	}
	scopeDocument = []byte(strings.Replace(string(scopeDocument), "loopback profile integration", engagementName, 1))
	if err := os.WriteFile(scopePath, scopeDocument, 0o600); err != nil {
		t.Fatal(err)
	}
	// 1. Configuration loads; 2. the exact loopback target and HTTP method are authorized.
	loadedScope, err := scope.Parse(bytes.NewReader(scopeDocument))
	if err != nil {
		t.Fatalf("step 1: load scope: %v", err)
	}
	if !loadedScope.Engagement.Authorized || loadedScope.Engagement.Name != engagementName {
		t.Fatalf("step 1: unexpected engagement metadata: %#v", loadedScope.Engagement)
	}
	if err := loadedScope.Authorize(scope.Request{
		Host: "127.0.0.1", Port: port, Action: scope.ActionActive, Category: "http", Method: http.MethodHead,
		Rate: 1, Concurrency: 1, HostsRequested: 1, At: time.Now(),
	}); err != nil {
		t.Fatalf("step 2: loopback authorization rejected: %v", err)
	}

	var scanSequence atomic.Int32
	newDependencies := func(cancelAfterRequest context.CancelFunc) scanDependencies {
		return scanDependencies{
			AppVersion: "acceptance-test",
			NewScanID: func() (string, error) {
				return fmt.Sprintf("scan-e2e-%d", scanSequence.Add(1)), nil
			},
			Adapters: func(string) (map[string]scanner.Adapter, error) {
				return map[string]scanner.Adapter{
					"http-analysis": scannerAdapterFunc(func(ctx context.Context, task scanner.Task) scanner.ModuleResult {
						if task.Target.Host != "127.0.0.1" || task.Port != port || task.Method != http.MethodHead || task.Category != "http" {
							return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "fixture accepts only the authorized loopback HEAD target"}
						}
						if err := task.AuthorizedScope.Authorize(scope.Request{
							Host: task.Target.Host, Port: task.Port, Action: task.Action, Category: task.Category, Method: task.Method,
							Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now(),
						}); err != nil {
							return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "fixture request denied by the saved authorization scope"}
						}
						request, err := http.NewRequestWithContext(ctx, http.MethodHead, lab.URL+"/", nil)
						if err != nil {
							return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "create loopback fixture request"}
						}
						client := &http.Client{
							Timeout:       2 * time.Second,
							CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
						}
						response, err := client.Do(request)
						if err != nil {
							return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "loopback fixture request failed"}
						}
						_ = response.Body.Close()
						if response.StatusCode != http.StatusOK {
							return scanner.ModuleResult{Status: report.ExecutionFailedExit, Reason: "loopback fixture returned an unexpected status"}
						}
						evidenceID := task.ID + "-server-header"
						evidence := report.Evidence{
							ID: evidenceID, Kind: "http_server_header", SourceTool: "loopback-fixture", CollectorID: task.ModuleID,
							SubjectID: task.Target.Host, SourceType: report.EvidenceSourceSelfReported,
							ObservationType: "server_banner", ObservedValue: response.Header.Get("Server"),
							Interpretation:      "The loopback service reports this Server header.",
							ConfidenceClass:     report.ConfidenceSelfReported,
							ConfidenceRationale: "A single service banner is self-reported and may be spoofed.",
							VerificationStatus:  report.VerificationUnverified,
							Summary:             "Loopback service Server header", Content: "Server: " + response.Header.Get("Server"), CollectedAt: time.Now().UTC(),
						}
						result := scanner.ModuleResult{
							Status:   report.ExecutionCompleted,
							Assets:   []report.Asset{{Type: "host", Name: task.Target.Host, Address: task.Target.Host, Source: task.ModuleID, EvidenceIDs: []string{evidenceID}}},
							Evidence: []report.Evidence{evidence},
						}
						if cancelAfterRequest != nil {
							cancelAfterRequest()
						}
						return result
					}),
				}, nil
			},
		}
	}
	runScan := func(dependencies scanDependencies, ctx context.Context) report.Report {
		t.Helper()
		command := newScanCommandWithDependencies(dependencies)
		command.SetContext(ctx)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs([]string{
			"--profile", "web-application", "--target", lab.URL, "--modules", "http-analysis", "--preset", "standard",
			"--scope", scopePath, "--ack-authorized", "--json",
		})
		if err := command.Execute(); err != nil {
			t.Fatalf("orchestrated loopback scan failed: %v; output=%s", err, output.String())
		}
		var result report.Report
		if err := json.Unmarshal(output.Bytes(), &result); err != nil {
			t.Fatalf("decode scan JSON report: %v; output=%s", err, output.String())
		}
		if err := result.Validate(); err != nil {
			t.Fatalf("scan JSON report failed validation: %v", err)
		}
		return result
	}

	// 3–8. The orchestrator creates the scan, executes the selected module,
	// normalizes observations, and refuses to turn a self-reported PHP banner into a finding.
	first := runScan(newDependencies(nil), context.Background())
	if requests.Load() != 1 || first.ID != "scan-e2e-1" || first.ExecutionStatus != report.ExecutionCompleted || first.Coverage == nil || first.Coverage.State != report.CoverageFull {
		t.Fatalf("steps 3–5: scan did not complete one local request: requests=%d report=%#v", requests.Load(), first)
	}
	if len(first.ModuleExecutions) != 1 || first.ModuleExecutions[0].ModuleID != "http-analysis" || len(first.ModuleExecutions[0].Checks) != 1 || first.ModuleExecutions[0].Checks[0].Status != report.CheckCompleted {
		t.Fatalf("step 4: module execution/check state is incomplete: %#v", first.ModuleExecutions)
	}
	if len(first.Evidence) != 1 || first.Evidence[0].ObservedValue != "PHP/7.4.33" || first.Evidence[0].ConfidenceClass != report.ConfidenceSelfReported || first.Evidence[0].VerificationStatus != report.VerificationUnverified {
		t.Fatalf("steps 5–6: loopback observation lost its provenance: %#v", first.Evidence)
	}
	if len(first.Assets) != 1 || first.Assets[0].Address != "127.0.0.1" || len(first.Findings) != 0 {
		t.Fatalf("steps 7–8: normalized asset or evidence-based finding policy is wrong: assets=%#v findings=%#v", first.Assets, first.Findings)
	}

	storePath := filepath.Join(root, ".local", "share", "penta", "penta.db")
	store, err := storage.Open(storePath)
	if err != nil {
		t.Fatalf("open acceptance database: %v", err)
	}
	storeClosed := false
	t.Cleanup(func() {
		if !storeClosed {
			_ = store.Close()
		}
	})
	// 9–11. Persisted graph links, engagement metadata, and version snapshots are checked from SQLite.
	saved, err := store.GetScanReport(context.Background(), first.ID)
	if err != nil || len(saved.Evidence) != 1 || len(saved.Assets) != 1 || saved.Scope.Engagement != engagementName {
		t.Fatalf("steps 6–10: durable report lost evidence, asset, or engagement: report=%#v err=%v", saved, err)
	}
	scanRecord, err := store.GetScan(context.Background(), first.ID)
	if err != nil || scanRecord.EngagementName != engagementName || scanRecord.ProfileID != "web-application" {
		t.Fatalf("step 10: persisted scan metadata is incomplete: engagement=%q profile=%q err=%v", scanRecord.EngagementName, scanRecord.ProfileID, err)
	}
	var savedPlan scanner.Plan
	if err := json.Unmarshal(scanRecord.PlanJSON, &savedPlan); err != nil || savedPlan.EngagementName != engagementName || savedPlan.ProfileID != "web-application" {
		t.Fatalf("step 10: saved plan mixed engagement/profile metadata: engagement=%q profile=%q err=%v", savedPlan.EngagementName, savedPlan.ProfileID, err)
	}
	attempts, err := store.ListScanAttempts(context.Background(), first.ID)
	if err != nil || len(attempts) != 1 || attempts[0].ScopeReference != first.Reproducibility.ScopeReference || attempts[0].ConfigurationDigest != first.Reproducibility.ConfigurationDigest {
		t.Fatalf("step 10: attempt metadata was not persisted: attempts=%#v err=%v", attempts, err)
	}
	if attempts[0].PersistenceDurationNS == nil || *attempts[0].PersistenceDurationNS <= 0 || attempts[0].FinalizationDurationNS == nil || *attempts[0].FinalizationDurationNS <= 0 {
		t.Fatalf("step 10: measured checkpoint persistence/finalization durations are missing: %#v", attempts[0])
	}
	if first.SchemaVersion != report.ReportSchemaVersion || first.Reproducibility.EngagementID == "" || first.Reproducibility.ConfigurationDigest == "" || first.ToolVersions["penta"] != "acceptance-test" || first.ToolVersions["module/http-analysis"] == "" {
		t.Fatalf("step 11: reproducibility/tool version snapshot is incomplete: %#v %#v", first.Reproducibility, first.ToolVersions)
	}
	graph, err := store.GetDashboardGraph(context.Background(), storage.GraphQuery{Limit: 100})
	if err != nil {
		t.Fatalf("step 9: read persisted graph: %v", err)
	}
	assetNode, evidenceNode := false, false
	graphNodeIDs := make(map[string]bool, len(graph.Nodes))
	for _, node := range graph.Nodes {
		graphNodeIDs[node.ID] = true
		assetNode = assetNode || node.ScanID == first.ID && node.Type == "host" && node.Label == "127.0.0.1"
		evidenceNode = evidenceNode || node.ScanID == first.ID && node.Type == "evidence" && node.Metadata["observed_value"] == "PHP/7.4.33"
	}
	linkedNodes := false
	for _, edge := range graph.Edges {
		if edge.Type == "EVIDENCED_BY" && graphNodeIDs[edge.Source] && graphNodeIDs[edge.Target] {
			linkedNodes = true
		}
	}
	if !assetNode || !evidenceNode || !linkedNodes {
		t.Fatalf("step 9: persisted graph is missing linked asset/evidence nodes (asset=%t evidence=%t edge=%t)", assetNode, evidenceNode, linkedNodes)
	}

	// 12–13. The report command produces valid JSON and a Markdown rendering from the same report.
	inputPath := filepath.Join(root, "acceptance-report.json")
	if err := os.WriteFile(inputPath, mustMarshalAcceptance(t, first), 0o600); err != nil {
		t.Fatal(err)
	}
	jsonCommand := newReportCommand()
	var jsonOutput bytes.Buffer
	jsonCommand.SetOut(&jsonOutput)
	jsonCommand.SetErr(&jsonOutput)
	jsonCommand.SetArgs([]string{"--input", inputPath, "--format", "json"})
	var exportedReport report.Report
	if err := jsonCommand.Execute(); err != nil || !json.Valid(jsonOutput.Bytes()) || json.Unmarshal(jsonOutput.Bytes(), &exportedReport) != nil || exportedReport.SchemaVersion != report.ReportSchemaVersion || exportedReport.ToolVersions["penta"] != "acceptance-test" {
		t.Fatalf("step 12: JSON report export failed: err=%v output=%s", err, jsonOutput.String())
	}
	markdownCommand := newReportCommand()
	var markdownOutput bytes.Buffer
	markdownCommand.SetOut(&markdownOutput)
	markdownCommand.SetErr(&markdownOutput)
	markdownCommand.SetArgs([]string{"--input", inputPath, "--format", "markdown"})
	if err := markdownCommand.Execute(); err != nil {
		t.Fatalf("step 13: Markdown report export failed: %v", err)
	}
	for _, expected := range []string{"Executive Summary", "Engagement: " + engagementName, "Overall check coverage: **full**", "Report schema: " + report.ReportSchemaVersion, "Tool Versions", `penta: acceptance\-test`} {
		if !strings.Contains(markdownOutput.String(), expected) {
			t.Fatalf("step 13: Markdown report is missing %q: %s", expected, markdownOutput.String())
		}
	}

	// 14. The authenticated Dashboard API reads the same persisted scan and graph data.
	dashboardServer, err := dashboard.NewServer(store, acceptanceDashboardHost)
	if err != nil {
		t.Fatalf("create acceptance Dashboard: %v", err)
	}
	session, err := bootstrapAcceptanceDashboard(t, dashboardServer)
	if err != nil {
		t.Fatalf("step 14: bootstrap Dashboard session: %v", err)
	}
	dashboardScansResponse := acceptanceDashboardRequest(dashboardServer.Handler(), http.MethodGet, "/api/scans?limit=10", acceptanceDashboardHost, "", session, nil)
	var dashboardScans []storage.ScanSummary
	if dashboardScansResponse.Code != http.StatusOK || json.Unmarshal(dashboardScansResponse.Body.Bytes(), &dashboardScans) != nil || len(dashboardScans) != 1 || dashboardScans[0].Engagement != engagementName || dashboardScans[0].Profile != "web-application" {
		t.Fatalf("step 14: Dashboard scan API returned inconsistent data: status=%d body=%s", dashboardScansResponse.Code, dashboardScansResponse.Body.String())
	}
	dashboardGraphResponse := acceptanceDashboardRequest(dashboardServer.Handler(), http.MethodGet, "/api/graph?limit=100", acceptanceDashboardHost, "", session, nil)
	var dashboardGraph storage.DashboardGraph
	if dashboardGraphResponse.Code != http.StatusOK || json.Unmarshal(dashboardGraphResponse.Body.Bytes(), &dashboardGraph) != nil || len(dashboardGraph.Nodes) < 2 || len(dashboardGraph.Edges) == 0 {
		t.Fatalf("step 14: Dashboard graph API returned inconsistent data: status=%d body=%s", dashboardGraphResponse.Code, dashboardGraphResponse.Body.String())
	}
	coverageResponse := acceptanceDashboardRequest(dashboardServer.Handler(), http.MethodGet, "/api/scans/"+first.ID+"/execution", acceptanceDashboardHost, "", session, nil)
	var execution struct {
		SchemaVersion   string                  `json:"schema_version"`
		ToolVersions    map[string]string       `json:"tool_versions"`
		ExecutionStatus report.ExecutionStatus  `json:"execution_status"`
		Coverage        *report.CoverageSummary `json:"coverage"`
	}
	if coverageResponse.Code != http.StatusOK || json.Unmarshal(coverageResponse.Body.Bytes(), &execution) != nil || execution.SchemaVersion != report.ReportSchemaVersion || execution.ToolVersions["penta"] != "acceptance-test" || execution.ExecutionStatus != report.ExecutionCompleted || execution.Coverage == nil || execution.Coverage.State != report.CoverageFull {
		t.Fatalf("step 14: Dashboard execution API returned inconsistent coverage: status=%d body=%s", coverageResponse.Code, coverageResponse.Body.String())
	}

	second := runScan(newDependencies(nil), context.Background())
	if requests.Load() != 2 || second.ExecutionStatus != report.ExecutionCompleted || second.Scope.Engagement != engagementName {
		t.Fatalf("step 15: repeated engagement scan failed: requests=%d report=%#v", requests.Load(), second)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close acceptance database before read-only compare: %v", err)
	}
	storeClosed = true
	compareCommand := newCompareCommand()
	var comparisonOutput bytes.Buffer
	compareCommand.SetOut(&comparisonOutput)
	compareCommand.SetErr(&comparisonOutput)
	compareCommand.SetArgs([]string{first.ID, second.ID, "--json"})
	if err := compareCommand.Execute(); err != nil {
		t.Fatalf("step 15: compare repeated scans: %v; output=%s", err, comparisonOutput.String())
	}
	var comparison report.ScanComparison
	if err := json.Unmarshal(comparisonOutput.Bytes(), &comparison); err != nil || comparison.BaseScanID != first.ID || comparison.CurrentScanID != second.ID || appHasComparisonChange(comparison.Removed, "asset", first.Assets[0].ID) {
		t.Fatalf("step 15: compare lost scan identity or reported a false asset removal: %#v err=%v output=%s", comparison, err, comparisonOutput.String())
	}

	// 16. Cancellation after one completed local observation keeps that evidence in the final report and SQLite.
	cancelContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := runScan(newDependencies(cancel), cancelContext)
	if requests.Load() != 3 || cancelled.ExecutionStatus != report.ExecutionCancelled || cancelled.Coverage == nil || cancelled.Coverage.State == report.CoverageFull || len(cancelled.Evidence) != 1 || len(cancelled.Assets) != 1 || len(cancelled.Findings) != 0 {
		t.Fatalf("step 16: cancellation lost completed observations or started extra requests: requests=%d report=%#v", requests.Load(), cancelled)
	}
	finalStore, err := storage.Open(storePath)
	if err != nil {
		t.Fatalf("reopen acceptance database: %v", err)
	}
	defer finalStore.Close()
	cancelledSaved, err := finalStore.GetScanReport(context.Background(), cancelled.ID)
	if err != nil || cancelledSaved.ExecutionStatus != report.ExecutionCancelled || len(cancelledSaved.Evidence) != 1 || cancelledSaved.Evidence[0].ID != cancelled.Evidence[0].ID {
		t.Fatalf("step 16: cancellation finalization did not durably preserve the completed observation: report=%#v err=%v", cancelledSaved, err)
	}
	cancelledRecord, err := finalStore.GetScan(context.Background(), cancelled.ID)
	cancelledAttempts, attemptsErr := finalStore.ListScanAttempts(context.Background(), cancelled.ID)
	if err != nil || cancelledRecord.Status != "cancelled" || attemptsErr != nil || len(cancelledAttempts) != 1 || cancelledAttempts[0].Status != "cancelled" {
		t.Fatalf("step 16: cancellation outcome was not persisted: scan_status=%q attempts=%#v scan_err=%v attempts_err=%v", cancelledRecord.Status, cancelledAttempts, err, attemptsErr)
	}
}

func mustMarshalAcceptance(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal acceptance value: %v", err)
	}
	return data
}

func bootstrapAcceptanceDashboard(t *testing.T, server *dashboard.Server) (string, error) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"token": server.BootstrapToken()})
	if err != nil {
		return "", err
	}
	response := acceptanceDashboardRequest(server.Handler(), http.MethodPost, "/api/session", acceptanceDashboardHost, "http://"+acceptanceDashboardHost, "", body)
	if response.Code != http.StatusOK {
		return "", fmt.Errorf("bootstrap status %d: %s", response.Code, response.Body.String())
	}
	var session struct {
		Session string `json:"session"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
		return "", err
	}
	if session.Session == "" {
		return "", fmt.Errorf("bootstrap returned an empty session")
	}
	return session.Session, nil
}

func acceptanceDashboardRequest(handler http.Handler, method, path, host, origin, session string, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://"+host+path, bytes.NewReader(body))
	request.Host = host
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if session != "" {
		request.Header.Set("Authorization", "Bearer "+session)
	}
	if len(body) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
