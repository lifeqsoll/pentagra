package dashboard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

func TestDashboardReportsViewListsViewsExportsAndComparesSavedReports(t *testing.T) {
	server, store := newTestServer(t)
	ctx := t.Context()
	started := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	makeSavedReport := func(id, engagement, title, assetName string, at time.Time) {
		t.Helper()
		scan := storage.ScanRecord{
			ID: id, EngagementID: "eng-" + id, EngagementName: engagement,
			ProfileID: "web-application", Preset: "passive", Status: "completed",
			ScopeYAML: "engagement:\n  name: " + engagement + "\n  authorized: true\n",
			Targets:   []string{"127.0.0.1"}, Modules: []string{"http-analysis"},
			PlanJSON:  []byte(`{"profile_id":"web-application","preset":"passive","targets":[{"kind":"ip","host":"127.0.0.1"}],"include_modules":["http-analysis"],"tasks":[{"module_id":"http-analysis","target":{"kind":"ip","host":"127.0.0.1"},"port":80}]}`),
			StartedAt: at, CompletedAt: at.Add(time.Minute),
		}
		if err := store.CreateScan(ctx, scan); err != nil {
			t.Fatalf("CreateScan(%s): %v", id, err)
		}
		evidenceID := "evidence-" + id
		if err := store.PersistScanReport(ctx, id, scan.EngagementID, report.Report{
			ID: id, Title: title, Summary: "Synthetic local report", GeneratedAt: at.Add(time.Minute),
			Scope:        report.AuditScope{Engagement: engagement, Targets: scan.Targets},
			ToolVersions: map[string]string{"penta": "test-build", "fixture-tool": "1.2.3"},
			Assets:       []report.Asset{{ID: "asset-loopback", Type: "host", Name: assetName, EvidenceIDs: []string{evidenceID}}},
			Evidence:     []report.Evidence{{ID: evidenceID, Kind: "fixture", Summary: "Synthetic response", Content: "Authorization: Bearer synthetic-report-secret"}},
		}); err != nil {
			t.Fatalf("PersistScanReport(%s): %v", id, err)
		}
	}

	makeSavedReport("scan-report-base", "Local fixture", "Baseline report", "loopback service", started)
	makeSavedReport("scan-report-current", "Local fixture", "Current report", "updated loopback service", started.Add(2*time.Minute))
	if err := store.CreateScan(ctx, storage.ScanRecord{
		ID: "scan-without-report", EngagementID: "eng-no-report", EngagementName: "Local fixture",
		ProfileID: "web-application", Status: "failed", ScopeYAML: "engagement:\n  authorized: true\n",
		Targets: []string{"127.0.0.1"}, StartedAt: started.Add(4 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateScan(without report): %v", err)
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
	cookie := &http.Cookie{Value: session.Session}

	unauthenticated := apiRequest(server, http.MethodGet, "/api/reports", dashboardTestHost, origin, nil, nil, "")
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("reports without session returned %d, want 401", unauthenticated.Code)
	}

	list := apiRequest(server, http.MethodGet, "/api/reports?limit=10", dashboardTestHost, origin, nil, cookie, "")
	var summaries []struct {
		Scan struct {
			ID         string `json:"id"`
			Engagement string `json:"engagement"`
		} `json:"scan"`
		Title           string                 `json:"title"`
		ExecutionStatus report.ExecutionStatus `json:"execution_status"`
		Coverage        report.CoverageSummary `json:"coverage"`
		Limitations     []string               `json:"limitations"`
		ToolVersions    map[string]string      `json:"tool_versions"`
		AssetCount      int                    `json:"asset_count"`
		EvidenceCount   int                    `json:"evidence_count"`
	}
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &summaries) != nil {
		t.Fatalf("reports list failed: status=%d body=%s", list.Code, list.Body.String())
	}
	if len(summaries) != 2 || summaries[0].Scan.ID != "scan-report-current" || summaries[0].Title != "Current report" || summaries[0].Scan.Engagement != "Local fixture" || summaries[0].Coverage.State != report.CoverageUnknown || len(summaries[0].Limitations) == 0 || !strings.Contains(strings.Join(summaries[0].Limitations, "\n"), "does not establish that no issues exist") || summaries[0].ToolVersions["fixture-tool"] != "1.2.3" || summaries[0].AssetCount != 1 || summaries[0].EvidenceCount != 1 {
		t.Fatalf("reports list did not expose actual saved report metadata: %#v", summaries)
	}
	if strings.Contains(list.Body.String(), "synthetic-report-secret") {
		t.Fatalf("reports list exposed saved evidence content: %s", list.Body.String())
	}

	markdown := apiRequest(server, http.MethodGet, "/api/reports/scan-report-current/export?format=markdown", dashboardTestHost, origin, nil, cookie, "")
	if markdown.Code != http.StatusOK || !strings.Contains(markdown.Body.String(), "Current report") || !strings.Contains(markdown.Header().Get("Content-Type"), "text/markdown") || strings.Contains(markdown.Body.String(), "synthetic-report-secret") {
		t.Fatalf("Markdown report export failed or was unsafe: status=%d type=%q body=%s", markdown.Code, markdown.Header().Get("Content-Type"), markdown.Body.String())
	}
	localizedReport := apiRequest(server, http.MethodGet, "/api/reports/scan-report-current/export?format=markdown&variant=technical&language=ru", dashboardTestHost, origin, nil, cookie, "")
	if localizedReport.Code != http.StatusOK || !strings.Contains(localizedReport.Body.String(), "# Технический отчёт") || !strings.Contains(localizedReport.Body.String(), "## Выполнение проверок") || !strings.Contains(localizedReport.Body.String(), "неизвестно") {
		t.Fatalf("localized technical report export failed: status=%d body=%s", localizedReport.Code, localizedReport.Body.String())
	}
	invalidReportVariant := apiRequest(server, http.MethodGet, "/api/reports/scan-report-current/export?format=markdown&variant=internal", dashboardTestHost, origin, nil, cookie, "")
	if invalidReportVariant.Code != http.StatusBadRequest {
		t.Fatalf("unsupported report variant returned %d, want 400", invalidReportVariant.Code)
	}
	jsonWithVariant := apiRequest(server, http.MethodGet, "/api/reports/scan-report-current/export?format=json&variant=client", dashboardTestHost, origin, nil, cookie, "")
	if jsonWithVariant.Code != http.StatusBadRequest {
		t.Fatalf("JSON report variant returned %d, want 400", jsonWithVariant.Code)
	}
	jsonExport := apiRequest(server, http.MethodGet, "/api/reports/scan-report-current/export?format=json", dashboardTestHost, origin, nil, cookie, "")
	var exported report.Report
	if jsonExport.Code != http.StatusOK || json.Unmarshal(jsonExport.Body.Bytes(), &exported) != nil || exported.Title != "Current report" || !strings.Contains(jsonExport.Body.String(), `"title": "Current report"`) || strings.Contains(jsonExport.Body.String(), "synthetic-report-secret") {
		t.Fatalf("JSON report export failed or was unsafe: status=%d body=%s", jsonExport.Code, jsonExport.Body.String())
	}
	if exported.Reproducibility.LatestAttemptNumber != 0 {
		t.Fatal("current report unexpectedly marked as an older snapshot")
	}
	invalidFormat := apiRequest(server, http.MethodGet, "/api/reports/scan-report-current/export?format=html", dashboardTestHost, origin, nil, cookie, "")
	if invalidFormat.Code != http.StatusBadRequest {
		t.Fatalf("unsupported export format returned %d, want 400", invalidFormat.Code)
	}

	comparison := apiRequest(server, http.MethodGet, "/api/reports/compare?base=scan-report-base&current=scan-report-current&format=json", dashboardTestHost, origin, nil, cookie, "")
	var compared report.ScanComparison
	if comparison.Code != http.StatusOK || json.Unmarshal(comparison.Body.Bytes(), &compared) != nil {
		t.Fatalf("report comparison failed: status=%d body=%s", comparison.Code, comparison.Body.String())
	}
	if compared.BaseScanID != "scan-report-base" || compared.CurrentScanID != "scan-report-current" || len(compared.Changed) != 1 || compared.Changed[0].Name != "updated loopback service" {
		t.Fatalf("report comparison lost the saved asset change: %#v", compared)
	}
	comparisonMarkdown := apiRequest(server, http.MethodGet, "/api/reports/compare?base=scan-report-base&current=scan-report-current&format=markdown", dashboardTestHost, origin, nil, cookie, "")
	if comparisonMarkdown.Code != http.StatusOK || !strings.Contains(comparisonMarkdown.Body.String(), "updated loopback service") || !strings.Contains(comparisonMarkdown.Header().Get("Content-Type"), "text/markdown") {
		t.Fatalf("Markdown comparison failed: status=%d body=%s", comparisonMarkdown.Code, comparisonMarkdown.Body.String())
	}
	attempt, err := store.BeginScanAttempt(ctx, "scan-report-current", "", "", report.ReportSchemaVersion)
	if err != nil || attempt != 2 {
		t.Fatalf("begin second attempt: attempt=%d err=%v", attempt, err)
	}
	for _, item := range []struct{ query, marker string }{
		{"format=json", `"latest_attempt_number": 2`},
		{"format=markdown", "Latest recorded attempt: 2"},
		{"format=markdown&variant=technical&language=all", "Последняя записанная попытка: 2"},
	} {
		out := apiRequest(server, http.MethodGet, "/api/reports/scan-report-current/export?"+item.query, dashboardTestHost, origin, nil, cookie, "")
		if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), item.marker) {
			t.Errorf("older export %s did not indicate a newer attempt: status=%d", item.query, out.Code)
		}
	}
	olderComparison := apiRequest(server, http.MethodGet, "/api/reports/compare?base=scan-report-base&current=scan-report-current&format=json", dashboardTestHost, origin, nil, cookie, "")
	if olderComparison.Code != http.StatusOK || !strings.Contains(olderComparison.Body.String(), "current report predates attempt 2") {
		t.Fatalf("comparison omitted the snapshot freshness warning: status=%d", olderComparison.Code)
	}
}

func TestDashboardGraphAPIReadsConsistentSnapshotDuringReportReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph-snapshot.db")
	writerStore, err := storage.Open(path)
	if err != nil {
		t.Fatalf("storage.Open(writer): %v", err)
	}
	defer writerStore.Close()
	readerStore, err := storage.OpenReadOnly(path)
	if err != nil {
		t.Fatalf("storage.OpenReadOnly(dashboard): %v", err)
	}
	defer readerStore.Close()
	server, err := NewServer(readerStore, dashboardTestHost)
	if err != nil {
		t.Fatalf("NewServer(): %v", err)
	}

	ctx := context.Background()
	started := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	scan := storage.ScanRecord{
		ID: "scan-dashboard-graph-snapshot", EngagementID: "eng-dashboard-graph-snapshot", EngagementName: "synthetic lab",
		ProfileID: "web-application", Status: "completed", ScopeYAML: "engagement:\n  name: synthetic lab\n  authorized: true\n",
		Targets: []string{"127.0.0.1"}, StartedAt: started, CompletedAt: started.Add(time.Minute),
	}
	if err := writerStore.CreateScan(ctx, scan); err != nil {
		t.Fatalf("CreateScan(): %v", err)
	}
	makeReport := func(revision int) report.Report {
		stamp := started.Add(time.Duration(revision) * time.Second)
		evidenceID := fmt.Sprintf("evidence-revision-%03d", revision)
		return report.Report{
			ID: scan.ID, Title: fmt.Sprintf("revision %03d", revision), GeneratedAt: stamp,
			Scope: report.AuditScope{Engagement: scan.EngagementName, Targets: scan.Targets},
			Assets: []report.Asset{{
				ID: fmt.Sprintf("asset-revision-%03d", revision), Type: "domain",
				Name: fmt.Sprintf("asset revision %03d", revision), EvidenceIDs: []string{evidenceID},
			}},
			Evidence: []report.Evidence{{ID: evidenceID, Kind: "fixture", Summary: fmt.Sprintf("evidence revision %03d", revision), CollectedAt: stamp}},
		}
	}
	if err := writerStore.PersistScanReport(ctx, scan.ID, scan.EngagementID, makeReport(0)); err != nil {
		t.Fatalf("PersistScanReport(initial): %v", err)
	}
	initialGraph, err := readerStore.GetDashboardGraph(ctx, storage.GraphQuery{Limit: 100})
	if err != nil || len(initialGraph.Edges) != 1 {
		t.Fatalf("initial graph fixture is missing its one evidence edge: graph=%#v error=%v", initialGraph, err)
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
	cookie := &http.Cookie{Value: session.Session}

	const readerCount, readsPerReader, writes = 3, 100, 50
	startReaders := make(chan struct{})
	errorsFound := make(chan error, readerCount+1)
	var group sync.WaitGroup
	var activeWrite atomic.Bool
	var writerDone atomic.Bool
	var overlappingReads atomic.Int64
	group.Add(1)
	go func() {
		defer group.Done()
		<-startReaders
		activeWrite.Store(true)
		for revision := 1; revision <= writes; revision++ {
			if err := writerStore.PersistScanReport(ctx, scan.ID, scan.EngagementID, makeReport(revision)); err != nil {
				errorsFound <- fmt.Errorf("persist revision %d: %w", revision, err)
				activeWrite.Store(false)
				writerDone.Store(true)
				return
			}
		}
		activeWrite.Store(false)
		writerDone.Store(true)
	}()

	for readerIndex := 0; readerIndex < readerCount; readerIndex++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-startReaders
			for readIndex := 0; readIndex < readsPerReader; readIndex++ {
				response := apiRequest(server, http.MethodGet, "/api/graph?limit=100", dashboardTestHost, origin, nil, cookie, "")
				if response.Code != http.StatusOK {
					errorsFound <- fmt.Errorf("graph API status %d: %s", response.Code, response.Body.String())
					return
				}
				var graph storage.DashboardGraph
				if err := json.Unmarshal(response.Body.Bytes(), &graph); err != nil {
					errorsFound <- fmt.Errorf("decode graph API response: %w", err)
					return
				}
				nodes := make(map[string]storage.DashboardNode, len(graph.Nodes))
				var asset, evidence *storage.DashboardNode
				for index := range graph.Nodes {
					node := &graph.Nodes[index]
					nodes[node.ID] = *node
					if node.Type == "domain" {
						asset = node
					}
					if node.Type == "evidence" {
						evidence = node
					}
				}
				if asset == nil || evidence == nil {
					errorsFound <- fmt.Errorf("graph snapshot omitted asset/evidence nodes: %#v", graph)
					return
				}
				assetRevision := strings.TrimPrefix(asset.Label, "asset revision ")
				evidenceRevision := strings.TrimPrefix(evidence.Label, "evidence revision ")
				if assetRevision == asset.Label || evidenceRevision == evidence.Label || assetRevision != evidenceRevision {
					errorsFound <- fmt.Errorf("graph API mixed report revisions: asset=%q evidence=%q", asset.Label, evidence.Label)
					return
				}
				foundEvidenceEdge := false
				for _, edge := range graph.Edges {
					if _, ok := nodes[edge.Source]; !ok {
						errorsFound <- fmt.Errorf("graph edge source is absent from response: %#v", edge)
						return
					}
					if _, ok := nodes[edge.Target]; !ok {
						errorsFound <- fmt.Errorf("graph edge target is absent from response: %#v", edge)
						return
					}
					if edge.Source == asset.ID && edge.Target == evidence.ID && edge.Type == "EVIDENCED_BY" {
						foundEvidenceEdge = true
					}
				}
				if !foundEvidenceEdge {
					errorsFound <- fmt.Errorf("graph snapshot omitted matching evidence edge for revision %s: %#v", assetRevision, graph)
					return
				}
				if activeWrite.Load() && !writerDone.Load() {
					overlappingReads.Add(1)
				}
			}
		}()
	}
	close(startReaders)
	group.Wait()
	close(errorsFound)
	for err := range errorsFound {
		t.Error(err)
	}
	if overlappingReads.Load() == 0 {
		t.Fatal("no authenticated graph API read overlapped report replacements")
	}
}

func TestDashboardDoesNotExposeScanLaunchOrResumeRoutes(t *testing.T) {
	server, _ := newTestServer(t)
	for _, test := range []struct {
		method string
		path   string
		want   int
	}{
		{method: http.MethodPost, path: "/api/scans", want: http.StatusMethodNotAllowed},
		{method: http.MethodPost, path: "/api/scans/scan-fixture/resume", want: http.StatusMethodNotAllowed},
	} {
		response := apiRequest(server, test.method, test.path, dashboardTestHost, "", nil, nil, "")
		if response.Code != test.want {
			t.Errorf("%s %s status = %d, want %d; body=%s", test.method, test.path, response.Code, test.want, response.Body.String())
		}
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

func TestDashboardScanExecutionAPIRequiresSessionAndReturnsScopeAndCoverage(t *testing.T) {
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
		Scope: report.AuditScope{
			Engagement: scan.EngagementName, Targets: scan.Targets,
			Restrictions: &report.ScopeRestrictions{Passive: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD"}, AllowedCategories: []string{"http"}},
		},
		ModuleExecutions: []report.ModuleExecution{{
			ID: "execution-http", ModuleID: "http-analysis", Status: report.ExecutionPartial, Reason: "one required check failed",
			ParsingDurationNS: 125_000, NormalizationDurationNS: 250_000,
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
	if err := store.UpdateScanStatus(ctx, scan.ID, "completed", finished, []byte(`{"status":"completed","persistence_duration_ns":1234,"finalization_duration_ns":5678}`)); err != nil {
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
		SchemaVersion    string                   `json:"schema_version"`
		ToolVersions     map[string]string        `json:"tool_versions"`
		ExecutionStatus  report.ExecutionStatus   `json:"execution_status"`
		Coverage         report.CoverageSummary   `json:"coverage"`
		Scope            report.AuditScope        `json:"scope"`
		Warnings         []string                 `json:"warnings"`
		ModuleExecutions []report.ModuleExecution `json:"module_executions"`
		Attempts         []storage.ScanAttempt    `json:"attempts"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &details); err != nil {
		t.Fatalf("decode execution details: %v", err)
	}
	if details.SchemaVersion != report.ReportSchemaVersion || details.ToolVersions["penta"] != "unknown" || details.ExecutionStatus != report.ExecutionPartial || details.Coverage.State != report.CoveragePartial || details.Coverage.RequiredChecks != 2 || details.Coverage.CompletedRequiredChecks != 1 || len(details.ModuleExecutions) != 1 || len(details.ModuleExecutions[0].Checks) != 2 || len(details.Attempts) != 2 || details.Attempts[0].Status != "partial" || details.Attempts[1].Status != "completed" {
		t.Fatalf("execution details lost coverage outcomes: %#v", details)
	}
	if details.ModuleExecutions[0].Failure == nil || details.ModuleExecutions[0].Failure.Code != report.ErrorDeadlineExceeded || !details.ModuleExecutions[0].Failure.Retryable {
		t.Fatalf("execution details lost typed failure: %#v", details.ModuleExecutions)
	}
	if len(details.Attempts) != 2 || details.Attempts[1].PersistenceDurationNS == nil || *details.Attempts[1].PersistenceDurationNS != 1234 || details.Attempts[1].FinalizationDurationNS == nil || *details.Attempts[1].FinalizationDurationNS != 5678 {
		t.Fatalf("execution details lost persistence/finalization timings: %#v", details.Attempts)
	}
	if details.ModuleExecutions[0].ParsingDurationNS != 125_000 || details.ModuleExecutions[0].NormalizationDurationNS != 250_000 {
		t.Fatalf("execution details lost parse/normalization phase durations: %#v", details.ModuleExecutions[0])
	}
	if details.Scope.Restrictions == nil || !details.Scope.Restrictions.Passive || details.Scope.Restrictions.MaxRate != 2 || len(details.Scope.Restrictions.AllowedPorts) != 1 || details.Scope.Restrictions.AllowedPorts[0] != 443 {
		t.Fatalf("execution details omitted the saved authorization policy: %#v", details.Scope)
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
	legacyScan := storage.ScanRecord{
		ID: "scan-legacy-coverage-api", EngagementID: "eng-legacy-coverage-api", EngagementName: "legacy fixture",
		ProfileID: "web-application", Preset: "standard", Status: "failed",
		ScopeYAML: "engagement:\n  name: legacy fixture\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: started,
	}
	if err := store.CreateScan(ctx, legacyScan); err != nil {
		t.Fatalf("CreateScan(legacy): %v", err)
	}
	legacyReport := report.Report{
		ID: legacyScan.ID, Title: "Legacy report without checks", GeneratedAt: finished,
		ExecutionStatus: report.ExecutionFailedExit,
		Scope:           report.AuditScope{Engagement: legacyScan.EngagementName, Targets: legacyScan.Targets},
	}
	if err := store.PersistScanReport(ctx, legacyScan.ID, legacyScan.EngagementID, legacyReport); err != nil {
		t.Fatalf("PersistScanReport(legacy): %v", err)
	}
	persistedLegacy, err := store.GetScanReport(ctx, legacyScan.ID)
	if err != nil || persistedLegacy.Coverage == nil || persistedLegacy.Coverage.State != report.CoverageUnknown {
		t.Fatalf("stored legacy coverage = %#v, error=%v; want explicit unknown", persistedLegacy.Coverage, err)
	}
	legacyResponse := apiRequest(server, http.MethodGet, "/api/scans/"+legacyScan.ID+"/execution", dashboardTestHost, origin, nil, cookie, "")
	var legacyDetails struct {
		ExecutionStatus report.ExecutionStatus `json:"execution_status"`
		Coverage        report.CoverageSummary `json:"coverage"`
		Limitations     []string               `json:"limitations"`
	}
	if legacyResponse.Code != http.StatusOK || json.Unmarshal(legacyResponse.Body.Bytes(), &legacyDetails) != nil || legacyDetails.ExecutionStatus != report.ExecutionFailedExit || legacyDetails.Coverage.State != report.CoverageUnknown || legacyDetails.Coverage.TotalChecks != 0 {
		t.Fatalf("Dashboard lost failed outcome or unknown legacy coverage: status=%d details=%#v body=%s", legacyResponse.Code, legacyDetails, legacyResponse.Body.String())
	}
	if len(legacyDetails.Limitations) == 0 || !strings.Contains(strings.Join(legacyDetails.Limitations, "\n"), "does not establish that no issues exist") {
		t.Fatalf("Dashboard omitted the report's coverage limitation: %#v", legacyDetails.Limitations)
	}

	noneScan := storage.ScanRecord{
		ID: "scan-none-coverage-api", EngagementID: "eng-none-coverage-api", EngagementName: "local fixture",
		ProfileID: "web-application", Status: "failed", ScopeYAML: "engagement:\n  authorized: true\n", Targets: []string{"127.0.0.1"}, StartedAt: started,
	}
	if err := store.CreateScan(ctx, noneScan); err != nil {
		t.Fatalf("CreateScan(none coverage): %v", err)
	}
	failedReport := report.Report{
		ID: noneScan.ID, Title: "Failed fixture report", GeneratedAt: finished, ExecutionStatus: report.ExecutionFailedParse,
		ModuleExecutions: []report.ModuleExecution{{
			ID: "execution-failed-parse", ModuleID: "http-analysis", Status: report.ExecutionFailedParse,
			Reason: "synthetic parser failure", Failure: &report.ExecutionFailure{Code: report.ErrorOutputInvalid, Component: "http-analysis", Message: "fixture output malformed"},
			Checks: []report.CheckResult{{ID: "http-root", Name: "HEAD /", ModuleID: "http-analysis", Required: true, Status: report.CheckFailed, ErrorCode: string(report.ErrorOutputInvalid), ErrorMessage: "fixture output malformed"}},
		}},
	}
	if err := store.PersistScanReport(ctx, noneScan.ID, noneScan.EngagementID, failedReport); err != nil {
		t.Fatalf("PersistScanReport(none coverage): %v", err)
	}
	noneResponse := apiRequest(server, http.MethodGet, "/api/scans/"+noneScan.ID+"/execution", dashboardTestHost, origin, nil, cookie, "")
	var noneDetails struct {
		ExecutionStatus report.ExecutionStatus `json:"execution_status"`
		Coverage        report.CoverageSummary `json:"coverage"`
		Limitations     []string               `json:"limitations"`
	}
	if noneResponse.Code != http.StatusOK || json.Unmarshal(noneResponse.Body.Bytes(), &noneDetails) != nil || noneDetails.ExecutionStatus != report.ExecutionFailedParse || noneDetails.Coverage.State != report.CoverageNone || noneDetails.Coverage.CompletedRequiredChecks != 0 || !strings.Contains(strings.Join(noneDetails.Limitations, "\n"), "No required checks completed") {
		t.Fatalf("Dashboard did not preserve failed/none coverage: status=%d details=%#v body=%s", noneResponse.Code, noneDetails, noneResponse.Body.String())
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
	var importedReport report.Report
	const reportInput = `{"id":"scan-unknown-api-time","title":"Fixture","generated_at":"2026-12-02T11:00:00Z","scope":{"engagement":"local fixture","targets":["127.0.0.1"]},"evidence":[{"id":"evidence-1","kind":"fixture","source_tool":"nmap","collector_id":"nmap","source_type":"nmap_service_probe","observation_type":"service_identification","observed_value":"http","interpretation":"Nmap identified service as http","upstream_confidence":"10","summary":"synthetic observation","content":"Set-Cookie: sid=private-dashboard-cookie; Secure","metadata":{"session_token":"private-dashboard-session"}}]}`
	if err := json.Unmarshal([]byte(reportInput), &importedReport); err != nil {
		t.Fatalf("decode imported report fixture: %v", err)
	}
	if err := store.PersistScanReport(ctx, scan.ID, scan.EngagementID, importedReport); err != nil {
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
	redaction, ok := evidence.Metadata["redaction"].(map[string]any)
	if !ok || redaction["applied"] != true || redaction["policy"] != report.EvidenceRedactionPolicyV1 {
		t.Fatalf("Dashboard evidence redaction metadata = %#v, want applied %s policy", evidence.Metadata["redaction"], report.EvidenceRedactionPolicyV1)
	}
	if evidence.Metadata["upstream_confidence"] != "10" {
		t.Fatalf("Dashboard evidence omitted raw tool confidence: %#v", evidence.Metadata)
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

func TestDashboardAttachmentAPIRejectsLegacyContentTypeHeaderControls(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "penta.db")
	store, err := storage.Open(databasePath)
	if err != nil {
		t.Fatalf("storage.Open(): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server, err := NewServer(store, dashboardTestHost)
	if err != nil {
		t.Fatalf("NewServer(): %v", err)
	}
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
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &session); err != nil || session.Session == "" {
		t.Fatalf("bootstrap returned no session: %s (%v)", bootstrap.Body.String(), err)
	}
	note, err := store.SaveDashboardNote(context.Background(), storage.DashboardNote{Title: "Malformed MIME fixture"})
	if err != nil {
		t.Fatalf("SaveDashboardNote(): %v", err)
	}
	content := []byte("legacy text")
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatalf("open fixture SQLite database: %v", err)
	}
	defer db.Close()
	fixtures := []struct {
		id          string
		contentType string
		secret      string
	}{
		{id: "attachment-header-controls", contentType: "text/plain\r\nX-Injected: yes"},
		{id: "attachment-mime-credential", contentType: "text/plain; charset=utf-8; token=fixture-mime-credential-secret", secret: "fixture-mime-credential-secret"},
	}
	for _, fixture := range fixtures {
		if _, err := db.ExecContext(context.Background(), `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, fixture.id, note.ID, "legacy-"+fixture.id+".txt", fixture.contentType, len(content), strings.Repeat("a", 64), content, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("insert synthetic legacy attachment %s: %v", fixture.id, err)
		}
		download := apiRequest(server, http.MethodGet, "/api/notes/"+note.ID+"/attachments/"+fixture.id, dashboardTestHost, origin, nil, &http.Cookie{Value: session.Session}, "")
		if download.Code == http.StatusOK && strings.ContainsAny(download.Header().Get("Content-Type"), "\r\n") {
			t.Fatalf("download %s returned control characters in Content-Type: %q", fixture.id, download.Header().Get("Content-Type"))
		}
		if download.Header().Get("X-Injected") != "" {
			t.Fatalf("download %s accepted an injected response header: %q", fixture.id, download.Header().Get("X-Injected"))
		}
		if fixture.secret != "" && (strings.Contains(download.Header().Get("Content-Type"), fixture.secret) || strings.Contains(download.Body.String(), fixture.secret)) {
			t.Fatalf("download %s exposed sensitive legacy MIME parameter: %q", fixture.id, download.Header().Get("Content-Type"))
		}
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
