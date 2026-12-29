package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
	"penta/internal/tools"
)

const httpxFixture = `{"url":"https://example.org/","input":"https://example.org/","host":"example.org","scheme":"https","port":"443","path":"/","method":"HEAD","status_code":200,"title":"Example","webserver":"nginx/1.25","location":"","tech":["nginx"],"header":{"Server":"nginx/1.25","X-Powered-By":"Express/4.17.1","Access-Control-Allow-Origin":"*","Access-Control-Allow-Credentials":"true","Content-Type":"text/html; charset=utf-8; boundary=private-response-body","Content-Length":"128","Set-Cookie":"session=private-token"},"body":"private-response-body"}`

type httpRateGateProbe struct{ elapsed time.Duration }

func (probe *httpRateGateProbe) Run(ctx context.Context, _ scanner.Task) scanner.ModuleResult {
	started := time.Now()
	for range 2 {
		if err := waitForRequestRate(ctx, 1000); err != nil {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "rate gate stopped"}
		}
	}
	probe.elapsed = time.Since(started)
	return scanner.ModuleResult{Status: report.ExecutionCompleted}
}

func TestHTTPFollowupRequestsUseScanWideRateGate(t *testing.T) {
	probe := &httpRateGateProbe{}
	result := (scanner.Scheduler{}).Run(context.Background(), scanner.Plan{
		MaxRate: 1, MaxConcurrency: 1,
		Tasks: []scanner.Task{{ID: "http-gate", ModuleID: "http-analysis", Action: scope.ActionActive, Rate: 1, Concurrency: 1, Timeout: 5 * time.Second}},
	}, map[string]scanner.Adapter{"http-analysis": probe}, scanner.SchedulerLimits{Rate: 1, Concurrency: 1}, nil)
	if len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionCompleted {
		t.Fatalf("scan result = %#v", result.Tasks)
	}
	if probe.elapsed < 1700*time.Millisecond {
		t.Fatalf("two follow-up requests completed in %s; scheduler-wide 1 request/second pacing was not applied", probe.elapsed)
	}
}

func TestParseHTTPXJSONLRetainsValidLinesAndRedactsHeaders(t *testing.T) {
	input := httpxFixture + "\ninvalid-json\n{\"url\":\"https://api.example.org/\",\"status_code\":204}\n"
	records, err := ParseJSONL([]byte(input))
	if err == nil || len(records) != 2 {
		t.Fatalf("ParseJSONL() records=%#v err=%v", records, err)
	}
	if records[0].StatusCode != 200 || records[0].Header["Access-Control-Allow-Origin"] != "*" {
		t.Fatalf("HTTP record was not parsed: %#v", records[0])
	}
	if records[0].Header["Content-Type"] != "text/html" || records[0].Header["Content-Length"] != "128" {
		t.Fatalf("allowlisted content metadata was not retained: %#v", records[0].Header)
	}
	if _, exists := records[0].Header["Set-Cookie"]; exists {
		t.Fatalf("sensitive response header was retained: %#v", records[0].Header)
	}
}

func TestParseHTTPXJSONLRestoresHeaderNamesFromHTTPXJSON(t *testing.T) {
	input := []byte(`{"url":"http://127.0.0.1/","host":"127.0.0.1","scheme":"http","port":"80","path":"/","method":"HEAD","status_code":200,"header":{"content_security_policy":"default-src 'none'; frame-ancestors 'none'","x_frame_options":"DENY","x_content_type_options":"nosniff","referrer_policy":"no-referrer"}}`)
	records, err := ParseJSONL(input)
	if err != nil {
		t.Fatalf("ParseJSONL() error = %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("ParseJSONL() returned %d records, want 1", len(records))
	}
	for key, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'",
		"X-Frame-Options":         "DENY",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
	} {
		if got := records[0].Header[key]; got != want {
			t.Errorf("header %q = %q, want %q; headers=%#v", key, got, want, records[0].Header)
		}
	}
}

func TestParseHTTPXGETDropsBodyDerivedSummaryFields(t *testing.T) {
	input := `{"url":"https://example.org/metrics","host":"example.org","scheme":"https","port":"443","path":"/metrics","method":"GET","status_code":200,"title":"Private page title","webserver":"nginx/1.25","location":"https://example.org/private?token=private-token","tech":["PrivateFramework:9.9"],"words":12,"lines":4,"header":{"Content-Type":"text/plain; charset=utf-8","Server":"nginx/1.25","Set-Cookie":"session=private-token"},"body":"private-response-body"}`
	records, err := ParseJSONL([]byte(input))
	if err != nil || len(records) != 1 {
		t.Fatalf("ParseJSONL() records=%#v err=%v", records, err)
	}
	if records[0].Title != "" || records[0].WebServer != "" || records[0].Location != "" || len(records[0].Tech) != 0 {
		t.Fatalf("GET parser retained body-derived summaries: %#v", records[0])
	}
	if records[0].Header["Content-Type"] != "text/plain" || records[0].Header["Set-Cookie"] != "" {
		t.Fatalf("GET parser should keep only sanitized allowlisted headers: %#v", records[0].Header)
	}
}

func TestParseHTTPXJSONLReadsRawHeaderBlockWithoutRetainingCookies(t *testing.T) {
	input := `{"host":"example.org","scheme":"https","port":"443","path":"/","status_code":200,"header":"HTTP/1.1 200 OK\r\nStrict-Transport-Security: max-age=31536000\r\nSet-Cookie: session=private-token\r\n"}`
	records, err := ParseJSONL([]byte(input))
	if err != nil || len(records) != 1 {
		t.Fatalf("ParseJSONL() records=%#v err=%v", records, err)
	}
	if records[0].Header["Strict-Transport-Security"] != "max-age=31536000" {
		t.Fatalf("raw security headers were not parsed: %#v", records[0].Header)
	}
	if strings.Contains(strings.Join([]string{records[0].Header["Set-Cookie"], records[0].Header["Strict-Transport-Security"]}, " "), "private-token") {
		t.Fatalf("Set-Cookie leaked into normalized headers: %#v", records[0].Header)
	}
}

func TestHTTPXBuildArgsUsesJSONMetadataAndDoesNotFollowRedirects(t *testing.T) {
	task := httpTask()
	args, err := HTTPXArgs(task, "https://example.org/", []netip.Addr{netip.MustParseAddr("192.0.2.10")})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, expected := range []string{"-u https://example.org/", "-j", "-sc", "-title", "-location", "-server", "-td", "-irh", "-nfs", "-duc", "-x HEAD", "-rl 4", "-t 2", "-allow 192.0.2.10"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("httpx args %q missing %q", joined, expected)
		}
	}
	if strings.Contains(joined, "-fr") || strings.Contains(joined, "-irr") || strings.Contains(joined, "-bp") {
		t.Fatalf("httpx may follow redirects or capture bodies: %s", joined)
	}
}

func TestHTTPXOptionsArgsUsesOnlyScopedMetadataPreflight(t *testing.T) {
	task := httpTask()
	task.AuthorizedScope.Policy.AllowedMethods = append(task.AuthorizedScope.Policy.AllowedMethods, "OPTIONS")
	args, err := HTTPXOptionsArgs(task, "https://example.org/", []netip.Addr{netip.MustParseAddr("192.0.2.10")})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, expected := range []string{"-x OPTIONS", "Origin: https://penta.invalid", "Access-Control-Request-Method: GET", "-irh", "-rl 4", "-allow 192.0.2.10"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("OPTIONS args %q missing %q", joined, expected)
		}
	}
	if strings.Contains(joined, "-path") || strings.Contains(joined, "-fr") || strings.Contains(joined, "-irr") {
		t.Fatalf("CORS check should be one bodyless request without redirect following: %s", joined)
	}
}

func TestHTTPXDiagnosticGETArgsUsesBoundedFixedPathMetadata(t *testing.T) {
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	task.AuthorizedScope.Policy.AllowedMethods = append(task.AuthorizedScope.Policy.AllowedMethods, "GET")
	args, err := HTTPXDiagnosticGETArgs(task, "https://example.org/", []netip.Addr{netip.MustParseAddr("192.0.2.10")})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, expected := range []string{"-x GET", "-rstr 4096", "-path /metrics,/actuator,/actuator/health,/health,/swagger,/openapi.json,/graphiql,/.git/HEAD,/.env", "-irh", "-nfs", "-allow 192.0.2.10"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("diagnostic GET args %q missing %q", joined, expected)
		}
	}
	for _, forbidden := range []string{"-title", "-td", "-irr", "-irrb", "-bp", "-sr", "-fr", "-body"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("diagnostic GET args must not collect body-derived output or follow redirects: %s", joined)
		}
	}
}

func TestHTTPXDiagnosticGETArgsRequiresAuthorizedMethodAndResolvedAddress(t *testing.T) {
	address := netip.MustParseAddr("192.0.2.10")
	task := httpTask()
	if _, err := HTTPXDiagnosticGETArgs(task, "https://example.org/", []netip.Addr{address}); err == nil {
		t.Fatal("GET args accepted a method outside the authorized scope")
	}
	task.AuthorizedScope.Policy.AllowedMethods = append(task.AuthorizedScope.Policy.AllowedMethods, "GET")
	if _, err := HTTPXDiagnosticGETArgs(task, "https://example.org/", []netip.Addr{address}); err == nil {
		t.Fatal("GET args accepted an address not listed in scope")
	}
	task.AuthorizedScope.Targets.IPs = []string{address.String()}
	if _, err := HTTPXDiagnosticGETArgs(task, "https://example.org/", []netip.Addr{netip.MustParseAddr("198.51.100.22")}); err == nil {
		t.Fatal("GET args accepted a resolved address outside the authorized scope")
	}
}

func TestNormalizeDiagnosticGETFindingKeepsMetadataButNotResponseBody(t *testing.T) {
	record := Record{
		URL: "https://example.org/metrics", Host: "example.org", Scheme: "https", Path: "/metrics", Port: 443,
		Method: "GET", StatusCode: 200, Header: map[string]string{"Content-Type": "text/plain", "Content-Length": "128"},
	}
	result := Normalize(httpTask(), []Record{record})
	if len(result.Findings) != 1 || !strings.Contains(result.Findings[0].Title, "GET") {
		t.Fatalf("GET diagnostic response should produce a method-specific finding: %#v", result.Findings)
	}
	if !strings.Contains(result.Findings[0].Description, "body") || !strings.Contains(result.Evidence[0].Content, "Content-Type=text/plain") {
		t.Fatalf("GET finding should explain the response-body limit and retain safe metadata: %#v", result)
	}
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content+evidence.Summary, "private-response-body") {
			t.Fatalf("response body was retained: %#v", evidence)
		}
	}
}

func TestNormalizeGETDoesNotPersistBodyDerivedSummaryFields(t *testing.T) {
	record := Record{
		URL: "https://example.org/metrics", Host: "example.org", Scheme: "https", Path: "/metrics", Port: 443,
		Method: "GET", StatusCode: 200, Title: "Private page title", WebServer: "nginx/1.25", Location: "https://example.org/private?token=private-token", Tech: []string{"PrivateFramework:9.9"},
	}
	result := Normalize(httpTask(), []Record{record})
	if strings.Contains(result.Evidence[0].Content, "Private page title") || strings.Contains(result.Evidence[0].Content, "PrivateFramework") || strings.Contains(result.Evidence[0].Content, "nginx/1.25") || strings.Contains(result.Evidence[0].Content, "private-token") {
		t.Fatalf("GET body-derived summary fields leaked into evidence: %#v", result.Evidence)
	}
	for _, asset := range result.Assets {
		if asset.Type == "web_service" && asset.Metadata["server"] != "" {
			t.Fatalf("GET web-service metadata retained a server summary: %#v", asset.Metadata)
		}
	}
}

func TestNormalizeMergesEvidenceForSameDiagnosticEndpointAcrossMethods(t *testing.T) {
	records := []Record{
		{URL: "https://example.org/metrics", Host: "example.org", Scheme: "https", Path: "/metrics", Port: 443, Method: "HEAD", StatusCode: 200},
		{URL: "https://example.org/metrics", Host: "example.org", Scheme: "https", Path: "/metrics", Port: 443, Method: "GET", StatusCode: 200},
	}
	result := Normalize(httpTask(), records)
	var endpoint *report.Asset
	for i := range result.Assets {
		if result.Assets[i].Type == "web_endpoint" {
			endpoint = &result.Assets[i]
		}
	}
	if endpoint == nil || len(endpoint.EvidenceIDs) != 2 {
		t.Fatalf("same endpoint should retain evidence for HEAD and GET: %#v", result.Assets)
	}
	var exposed *report.Relation
	for i := range result.Relations {
		if result.Relations[i].Type == report.RelationRuns && result.Relations[i].ToID == endpoint.ID {
			exposed = &result.Relations[i]
		}
	}
	if exposed == nil || len(exposed.EvidenceIDs) != 2 {
		t.Fatalf("endpoint relation should retain evidence for both methods: %#v", result.Relations)
	}
	if len(result.Findings) != 2 || result.Findings[0].ID == result.Findings[1].ID {
		t.Fatalf("HEAD and GET findings should remain distinct: %#v", result.Findings)
	}
}

func TestHTTPAdapterRunsDiagnosticGETOnlyWhenExplicitlyAuthorized(t *testing.T) {
	for _, allowGET := range []bool{false, true} {
		name := "scope_without_get"
		if allowGET {
			name = "scope_with_get"
		}
		t.Run(name, func(t *testing.T) {
			tracePath := filepath.Join(t.TempDir(), "invocations.txt")
			toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
case " $* " in
  *" -x GET "*) printf '%%s\n' '{"url":"https://example.org/metrics","host":"example.org","scheme":"https","port":"443","path":"/metrics","method":"GET","status_code":200,"header":{"Content-Type":"text/plain"},"body":"private-response-body"}' ;;
  *) printf '%%s\n' '{"url":"https://example.org/","host":"example.org","scheme":"https","port":"443","path":"/","method":"HEAD","status_code":200,"header":{"Strict-Transport-Security":"max-age=31536000"}}' ;;
esac
`, tracePath)
			if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			task := httpTask()
			task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
			if allowGET {
				task.AuthorizedScope.Policy.AllowedMethods = append(task.AuthorizedScope.Policy.AllowedMethods, "GET")
			}
			resolver := staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}
			runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
			result := (Adapter{Runner: runner, Resolver: resolver}).Run(context.Background(), task)
			if result.Status != report.ExecutionPartial {
				t.Fatalf("HTTP adapter status=%s, want partial because fixture only returns one required path; reason=%q", result.Status, result.Reason)
			}
			coverage := report.SummarizeCoverage(result.Checks)
			if coverage.State != report.CoveragePartial || coverage.CompletedRequiredChecks != 1 {
				t.Fatalf("HTTP check coverage=%#v, want one completed required check and partial coverage", coverage)
			}
			invocations, err := os.ReadFile(tracePath)
			if err != nil {
				t.Fatal(err)
			}
			gotGET := strings.Contains(string(invocations), "-x GET")
			if gotGET != allowGET {
				t.Fatalf("GET invocation=%t, scope allows GET=%t; calls=%q", gotGET, allowGET, invocations)
			}
			if !allowGET && !strings.Contains(result.Reason, "GET is outside the authorized scope") {
				t.Fatalf("scope-denied GET skip reason is missing: %q", result.Reason)
			}
			for _, evidence := range result.Evidence {
				if strings.Contains(evidence.Content+evidence.Summary, "private-response-body") {
					t.Fatalf("response body leaked into evidence: %#v", evidence)
				}
			}
			if allowGET {
				found := false
				for _, finding := range result.Findings {
					found = found || strings.Contains(finding.Title, "GET")
				}
				if !found {
					t.Fatalf("authorized GET result was not normalized: %#v", result)
				}
			}
		})
	}
}

func TestHTTPAdapterReportsDiagnosticGETFailureWithoutDroppingHEADEvidence(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
case " $* " in
  *" -x GET "*) exit 7 ;;
  *) printf '%%s\n' '{"url":"https://example.org/","host":"example.org","scheme":"https","port":"443","path":"/","method":"HEAD","status_code":200}' ;;
esac
`, tracePath)
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	task.AuthorizedScope.Policy.AllowedMethods = append(task.AuthorizedScope.Policy.AllowedMethods, "GET")
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	adapter := Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}
	result := adapter.Run(context.Background(), task)
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "diagnostic GET failed (failed_exit)") {
		t.Fatalf("GET process failure should remain visible as a partial result: %#v", result)
	}
	if len(result.Evidence) == 0 {
		t.Fatalf("successful HEAD evidence was lost after GET failure: %#v", result)
	}
}

func TestHTTPAdapterReportsPerCheckCoverageAndUnknownPaths(t *testing.T) {
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := `#!/bin/sh
printf '%s\n' '{"url":"https://example.org/","host":"example.org","scheme":"https","port":"443","path":"/","method":"HEAD","status_code":200}'
`
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	result := (Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}).Run(context.Background(), task)
	if result.Status != report.ExecutionPartial {
		t.Fatalf("missing fixed-path results were reported as complete: %#v", result)
	}
	coverage := report.SummarizeCoverage(result.Checks)
	if coverage.State != report.CoveragePartial || coverage.RequiredChecks != len(fixedPaths) || coverage.CompletedRequiredChecks != 1 {
		t.Fatalf("coverage summary = %#v; checks=%#v", coverage, result.Checks)
	}
	if result.ParsingDuration <= 0 || result.NormalizationDuration <= 0 {
		t.Fatalf("HTTP adapter did not measure parsing and normalization: parse=%s normalize=%s", result.ParsingDuration, result.NormalizationDuration)
	}
	statuses := make(map[string]report.CheckStatus, len(result.Checks))
	for _, check := range result.Checks {
		statuses[check.ID] = check.Status
	}
	if statuses[httpPathCheckID("HEAD", "/")] != report.CheckCompleted || statuses[httpPathCheckID("HEAD", "/metrics")] != report.CheckFailed {
		t.Fatalf("observed and missing paths have wrong statuses: %#v", statuses)
	}
	if statuses["http-options-cors"] != report.CheckSkipped || statuses[checkIDForPath("GET", "/metrics")] != report.CheckSkipped {
		t.Fatalf("out-of-scope optional methods should be explicitly skipped: %#v", statuses)
	}
}

func TestHTTPAdapterFullCoverageRequiresStructuredResultForEveryFixedPath(t *testing.T) {
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	var script strings.Builder
	script.WriteString("#!/bin/sh\n")
	for _, path := range fixedPaths {
		line, err := json.Marshal(map[string]any{
			"url": "https://example.org" + path, "host": "example.org", "scheme": "https", "port": "443",
			"path": path, "method": "HEAD", "status_code": 200,
		})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&script, "printf '%%s\\n' '%s'\n", line)
	}
	if err := os.WriteFile(toolPath, []byte(script.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	result := (Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}).Run(context.Background(), task)
	coverage := report.SummarizeCoverage(result.Checks)
	if result.Status != report.ExecutionCompleted || coverage.State != report.CoverageFull || coverage.CompletedRequiredChecks != len(fixedPaths) {
		t.Fatalf("complete fixture did not satisfy required checks: status=%s reason=%q coverage=%#v checks=%#v", result.Status, result.Reason, coverage, result.Checks)
	}
}

func TestHTTPAdapterRejectsZeroBudgetBeforeResolutionOrProcessStart(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	if err := os.WriteFile(toolPath, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\n", tracePath)), 0o700); err != nil {
		t.Fatal(err)
	}
	resolver := &countingHTTPResolver{}
	task := httpTask()
	task.Timeout = 0
	result := (Adapter{
		Runner: &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}, Resolver: resolver,
	}).Run(context.Background(), task)
	if result.Status != report.ExecutionFailedStart || !strings.Contains(result.Reason, "positive configured execution budget") || resolver.calls != 0 {
		t.Fatalf("zero budget did not fail before resolution: status=%s reason=%q resolver calls=%d", result.Status, result.Reason, resolver.calls)
	}
	if _, err := os.Stat(tracePath); !os.IsNotExist(err) {
		t.Fatalf("zero budget launched the external process; trace stat error=%v", err)
	}
	for _, check := range result.Checks {
		if check.Status != report.CheckFailed || check.ErrorCode != "invalid_configuration" {
			t.Fatalf("zero-budget check is not explicitly failed: %#v", check)
		}
	}
}

func TestHTTPAdapterDeniesOutOfScopeDomainBeforeResolutionOrProcessStart(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	if err := os.WriteFile(toolPath, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\n", tracePath)), 0o700); err != nil {
		t.Fatal(err)
	}
	resolver := &countingHTTPResolver{}
	task := httpTask()
	task.Target.Host = "outside.example.test"
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	result := (Adapter{Runner: runner, Resolver: resolver}).Run(context.Background(), task)
	if result.Status != report.ExecutionDeniedScope || resolver.calls != 0 {
		t.Fatalf("out-of-scope HTTP target was not denied before DNS: status=%s resolver calls=%d reason=%q", result.Status, resolver.calls, result.Reason)
	}
	if _, err := os.Stat(tracePath); !os.IsNotExist(err) {
		t.Fatalf("out-of-scope HTTP target started the external process; trace stat error=%v", err)
	}
}

func TestHTTPAdapterDoesNotStartFollowupsAfterCancellation(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	readyPath := filepath.Join(t.TempDir(), "root-response-ready")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
printf '%%s\n' '{"url":"https://example.org/","host":"example.org","scheme":"https","port":"443","path":"/","method":"HEAD","status_code":302,"location":"/next"}'
printf ready > %q
sleep 2
`, tracePath, readyPath)
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.Timeout = 4 * time.Second
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	task.AuthorizedScope.Policy.AllowedMethods = append(task.AuthorizedScope.Policy.AllowedMethods, "OPTIONS", "GET")
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan scanner.ModuleResult, 1)
	go func() {
		finished <- (Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}).Run(ctx, task)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture did not emit the root response")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	var result scanner.ModuleResult
	select {
	case result = <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP adapter did not stop after cancellation")
	}
	invocations, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(invocations), "-x HEAD") != 1 || strings.Contains(string(invocations), "-x OPTIONS") || strings.Contains(string(invocations), "-x GET") {
		t.Fatalf("HTTP adapter started a follow-up process after cancellation: %q", invocations)
	}
	if result.Status != report.ExecutionCancelled || len(result.Evidence) != 1 || len(result.Checks) == 0 {
		t.Fatalf("cancelled execution did not retain its completed response and state: %#v", result)
	}
	coverage := report.SummarizeCoverage(result.Checks)
	if coverage.CompletedRequiredChecks != 1 || coverage.CancelledChecks == 0 || coverage.PendingChecks != 0 || coverage.State != report.CoveragePartial {
		t.Fatalf("cancelled HTTP checks were not finalized: %#v", coverage)
	}
}

type countingHTTPResolver struct{ calls int }

func (resolver *countingHTTPResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	resolver.calls++
	return nil, fmt.Errorf("resolver should not be called")
}

func TestHTTPAdapterPreservesPartialResultsWhenSchedulerTimesOut(t *testing.T) {
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := `#!/bin/sh
printf '%s\n' '{"url":"https://example.org/","host":"example.org","scheme":"https","port":"443","path":"/","method":"HEAD","status_code":200,"header":{"Strict-Transport-Security":"max-age=31536000"}}'
sleep 2
`
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.ID = "http-partial-timeout"
	task.Timeout = 250 * time.Millisecond
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	adapter := Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}
	plan := scanner.Plan{MaxRate: task.Rate, MaxConcurrency: 1, Tasks: []scanner.Task{task}}
	result := (scanner.Scheduler{}).Run(context.Background(), plan, map[string]scanner.Adapter{"http-analysis": adapter}, scanner.SchedulerLimits{}, nil)
	if len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionFailedTimeout {
		t.Fatalf("task result = %#v, want one timed out task", result.Tasks)
	}
	if len(result.Tasks[0].Evidence) != 1 || result.Tasks[0].Evidence[0].Kind != "http_response_metadata" {
		t.Fatalf("completed HEAD evidence was discarded after the later timeout: %#v", result.Tasks[0])
	}
	if len(result.Tasks[0].ProcessExecutions) != 1 || result.Tasks[0].ProcessExecutions[0].ToolVersion != "fixture-1.0" ||
		result.Tasks[0].ProcessExecutions[0].Status != report.ExecutionFailedTimeout ||
		result.Tasks[0].ProcessExecutions[0].ParsingStatus != "valid" || !result.Tasks[0].ProcessExecutions[0].OutputAvailable {
		t.Fatalf("process lifecycle/parser outcome was discarded: %#v", result.Tasks[0].ProcessExecutions)
	}
	coverage := report.SummarizeCoverage(result.Tasks[0].Checks)
	if coverage.State != report.CoveragePartial || coverage.CompletedRequiredChecks != 1 || coverage.TimedOutChecks != len(fixedPaths)-1 || coverage.SkippedChecks != 1+len(diagnosticGETPaths) {
		t.Fatalf("timeout check coverage did not preserve the one completed result: %#v", coverage)
	}
}

func TestHTTPAdapterTimeoutBeforeFirstResponseMarksRequiredChecksIncomplete(t *testing.T) {
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\nsleep 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.ID = "http-timeout-before-first-response"
	task.Timeout = 300 * time.Millisecond
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	adapter := Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}
	plan := scanner.Plan{MaxRate: task.Rate, MaxConcurrency: 1, Tasks: []scanner.Task{task}}
	result := (scanner.Scheduler{}).Run(context.Background(), plan, map[string]scanner.Adapter{"http-analysis": adapter}, scanner.SchedulerLimits{}, nil)
	if len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionFailedTimeout {
		t.Fatalf("task result = %#v, want a timeout before the first response", result.Tasks)
	}
	if len(result.Tasks[0].Evidence) != 0 || len(result.Tasks[0].Assets) != 0 || len(result.Tasks[0].Findings) != 0 {
		t.Fatalf("timeout before a response fabricated observations: %#v", result.Tasks[0])
	}
	coverage := report.SummarizeCoverage(result.Tasks[0].Checks)
	if coverage.State != report.CoverageNone || coverage.CompletedRequiredChecks != 0 || coverage.TimedOutChecks != len(fixedPaths) || coverage.SkippedChecks != 1+len(diagnosticGETPaths) || coverage.PendingChecks != 0 {
		t.Fatalf("checks were not finalized as incomplete after an early timeout: %#v", coverage)
	}
}

func TestHTTPAdapterTimeoutAfterSeveralResponsesRetainsOnlyCompletedEvidence(t *testing.T) {
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	var script strings.Builder
	script.WriteString("#!/bin/sh\n")
	for _, path := range []string{"/", "/metrics", "/actuator"} {
		line, err := json.Marshal(map[string]any{
			"url": "https://example.org" + path, "host": "example.org", "scheme": "https", "port": "443",
			"path": path, "method": "HEAD", "status_code": 200,
		})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&script, "printf '%%s\\n' '%s'\n", line)
	}
	script.WriteString("sleep 2\n")
	if err := os.WriteFile(toolPath, []byte(script.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.ID = "http-timeout-after-several-responses"
	task.Timeout = 750 * time.Millisecond
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	adapter := Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}
	plan := scanner.Plan{MaxRate: task.Rate, MaxConcurrency: 1, Tasks: []scanner.Task{task}}
	result := (scanner.Scheduler{}).Run(context.Background(), plan, map[string]scanner.Adapter{"http-analysis": adapter}, scanner.SchedulerLimits{}, nil)
	if len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionFailedTimeout {
		t.Fatalf("task result = %#v, want a timeout after partial output", result.Tasks)
	}
	endpointAssets := 0
	for _, asset := range result.Tasks[0].Assets {
		if asset.Type == "web_endpoint" {
			endpointAssets++
		}
	}
	if len(result.Tasks[0].Evidence) != 3 || endpointAssets != 3 {
		t.Fatalf("valid completed HTTP observations were not retained exactly once: endpoint assets=%d assets=%#v evidence=%#v", endpointAssets, result.Tasks[0].Assets, result.Tasks[0].Evidence)
	}
	if len(result.Tasks[0].ProcessExecutions) != 1 || result.Tasks[0].ProcessExecutions[0].Status != report.ExecutionFailedTimeout || result.Tasks[0].ProcessExecutions[0].ParsingStatus != "valid" {
		t.Fatalf("partial process output lost its timeout or parse outcome: %#v", result.Tasks[0].ProcessExecutions)
	}
	coverage := report.SummarizeCoverage(result.Tasks[0].Checks)
	if coverage.State != report.CoveragePartial || coverage.CompletedRequiredChecks != 3 || coverage.TimedOutChecks != len(fixedPaths)-3 || coverage.SkippedChecks != 1+len(diagnosticGETPaths) || coverage.PendingChecks != 0 || coverage.EvidenceCount != 3 {
		t.Fatalf("partial HTTP output was not reflected in finalized coverage: %#v", coverage)
	}
}

func TestHTTPAdapterStopsSlowLoopbackRequestAtModuleDeadline(t *testing.T) {
	requestObserved := make(chan struct{}, 2)
	requestCancelled := make(chan struct{}, 2)
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requestCount.Add(1)
		requestObserved <- struct{}{}
		<-request.Context().Done()
		requestCancelled <- struct{}{}
	}))
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(serverURL.Port())
	if err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	toolPath := filepath.Join(t.TempDir(), "httpx-loopback-helper")
	script := fmt.Sprintf("#!/bin/sh\nexec %s -test.run='^TestHTTPProcessHelper$' -- --penta-helper \"$@\"\n", shellQuoteForTest(testBinary))
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.ID = "http-slow-loopback-response"
	task.Target.Scheme, task.Target.Port = "http", port
	task.Port, task.Timeout = port, 300*time.Millisecond
	task.AuthorizedScope.Targets.IPs = []string{"127.0.0.1"}
	task.AuthorizedScope.Policy.AllowedPorts = append(task.AuthorizedScope.Policy.AllowedPorts, port)
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	adapter := Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}
	plan := scanner.Plan{MaxRate: task.Rate, MaxConcurrency: 1, Tasks: []scanner.Task{task}}
	result := (scanner.Scheduler{}).Run(context.Background(), plan, map[string]scanner.Adapter{"http-analysis": adapter}, scanner.SchedulerLimits{}, nil)
	if len(result.Tasks) != 1 || result.Tasks[0].Status != report.ExecutionFailedTimeout {
		t.Fatalf("slow loopback task result = %#v, want module timeout", result.Tasks)
	}
	if len(result.Tasks[0].Evidence) != 0 || report.SummarizeCoverage(result.Tasks[0].Checks).CompletedRequiredChecks != 0 {
		t.Fatalf("slow response produced evidence or completed coverage: %#v", result.Tasks[0])
	}
	select {
	case <-requestObserved:
	case <-time.After(time.Second):
		t.Fatal("the controlled loopback fixture did not receive the request")
	}
	select {
	case <-requestCancelled:
	case <-time.After(time.Second):
		t.Fatal("module timeout did not cancel the active loopback request")
	}
	if got := requestCount.Load(); got != 1 {
		t.Fatalf("slow-response timeout issued %d loopback requests, want exactly one", got)
	}
}

// TestHTTPProcessHelper is invoked as a local child process by the slow-server
// acceptance test above. It pins the request to an explicitly supplied
// loopback IP while preserving the synthetic HTTP Host header.
func TestHTTPProcessHelper(t *testing.T) {
	separator := -1
	for index, argument := range os.Args {
		if argument == "--" {
			separator = index
			break
		}
	}
	if separator < 0 || separator+2 >= len(os.Args) || os.Args[separator+1] != "--penta-helper" {
		return
	}
	arguments := os.Args[separator+2:]
	value := func(name string) string {
		for index := 0; index+1 < len(arguments); index++ {
			if arguments[index] == name {
				return arguments[index+1]
			}
		}
		return ""
	}
	targetURL, err := url.Parse(value("-u"))
	if err != nil || targetURL.Hostname() != "example.org" || targetURL.Port() == "" {
		t.Fatalf("helper received unexpected synthetic target URL %q", value("-u"))
	}
	allowedAddress := strings.Split(value("-allow"), ",")[0]
	parsedAddress, err := netip.ParseAddr(allowedAddress)
	if err != nil || !parsedAddress.IsLoopback() {
		t.Fatalf("helper requires an explicitly authorized loopback address, got %q", allowedAddress)
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(address)
		if err != nil || port != targetURL.Port() {
			return nil, fmt.Errorf("helper received unexpected dial address %q", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(parsedAddress.String(), port))
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequest(http.MethodHead, targetURL.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		t.Fatalf("controlled loopback request failed: %v", err)
	}
	defer response.Body.Close()
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
		"url": targetURL.String(), "host": targetURL.Hostname(), "scheme": targetURL.Scheme,
		"port": targetURL.Port(), "path": targetURL.Path, "method": http.MethodHead, "status_code": response.StatusCode,
	}); err != nil {
		t.Fatal(err)
	}
}

func shellQuoteForTest(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

type httpToolResolver struct{ path string }

func (resolver httpToolResolver) StatusForIDs(_ context.Context, ids []string) ([]tools.ToolStatus, error) {
	if len(ids) != 1 || ids[0] != "httpx" {
		return nil, fmt.Errorf("unexpected Tool Manager IDs: %v", ids)
	}
	return []tools.ToolStatus{{ToolID: "httpx", Status: tools.StatusInstalled, Version: "fixture-1.0", Path: resolver.path}}, nil
}

func TestHTTPAdapterPropagatesMissingToolStatusFromToolManager(t *testing.T) {
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	statusResolver := missingHTTPToolResolver{}
	runner := &scanner.ProcessRunner{Tools: statusResolver, Workspace: t.TempDir()}
	adapter := Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}
	result := adapter.Run(context.Background(), task)
	if result.Status != report.ExecutionSkippedMissingTool || !strings.Contains(result.Reason, "Tool Manager") {
		t.Fatalf("httpx adapter result = %#v, want explicit Tool Manager missing status", result)
	}
}

type missingHTTPToolResolver struct{}

func (missingHTTPToolResolver) StatusForIDs(_ context.Context, ids []string) ([]tools.ToolStatus, error) {
	if len(ids) != 1 || ids[0] != "httpx" {
		return nil, fmt.Errorf("unexpected Tool Manager IDs: %v", ids)
	}
	return []tools.ToolStatus{{ToolID: "httpx", Status: tools.StatusMissing}}, nil
}

type staticHTTPResolver struct{ addresses []netip.Addr }

func (resolver staticHTTPResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return resolver.addresses, nil
}

func TestRedirectMustRemainInAuthorizedHostPortAndDropsQuery(t *testing.T) {
	task := httpTask()
	redirect, err := ScopedRedirect(task, "https://example.org/", "https://api.example.org/next?token=secret")
	if err != nil || redirect != "https://api.example.org/next" {
		t.Fatalf("ScopedRedirect() = %q, %v", redirect, err)
	}
	for _, raw := range []string{"https://evil.test/", "http://example.org:8081/", "https://user:pass@example.org/"} {
		if _, err := ScopedRedirect(task, "https://example.org/", raw); err == nil {
			t.Errorf("ScopedRedirect(%q) accepted out-of-scope destination", raw)
		}
	}
}

func TestNormalizeHTTPProducesEvidenceFindingsAndRelationsWithoutSecrets(t *testing.T) {
	records, err := ParseJSONL([]byte(httpxFixture))
	if err != nil {
		t.Fatal(err)
	}
	result := Normalize(httpTask(), records)
	if len(result.Findings) < 3 || len(result.Evidence) == 0 || len(result.Relations) < 2 {
		t.Fatalf("HTTP audit output is incomplete: %#v", result)
	}
	var cors, serverLeak bool
	for _, finding := range result.Findings {
		cors = cors || strings.Contains(strings.ToLower(finding.Title), "cors")
		serverLeak = serverLeak || strings.Contains(strings.ToLower(finding.Title), "version")
	}
	if !cors || !serverLeak {
		t.Fatalf("CORS and version disclosure checks missing: %#v", result.Findings)
	}
	serialized := report.Report{GeneratedAt: time.Now().UTC(), Scope: report.AuditScope{Targets: []string{"https://example.org"}}, Assets: result.Assets, Findings: result.Findings, Evidence: result.Evidence, Relations: result.Relations}
	if err := report.WriteJSON(&strings.Builder{}, serialized); err != nil {
		t.Fatalf("normalized HTTP result violates report schema: %v", err)
	}
	for _, evidence := range result.Evidence {
		if strings.Contains(evidence.Content+evidence.Summary, "private-token") {
			t.Fatalf("response secret leaked: %#v", evidence)
		}
	}
}

func TestNormalizeAppliesSecurityHeaderChecksToRootOnly(t *testing.T) {
	root, err := ParseJSONL([]byte(httpxFixture))
	if err != nil {
		t.Fatal(err)
	}
	metrics := root[0]
	metrics.Path = "/metrics"
	metrics.URL = "https://example.org/metrics"
	result := Normalize(httpTask(), append(root, metrics))
	missingHeaderFindings := 0
	for _, finding := range result.Findings {
		if strings.HasPrefix(finding.Title, "Missing ") {
			missingHeaderFindings++
		}
	}
	if missingHeaderFindings != 5 {
		t.Fatalf("security header checks should be recorded once at the root response, got %d findings", missingHeaderFindings)
	}
}

func TestNormalizeFrameAncestorsRequiresAValuedCSPDirective(t *testing.T) {
	cases := []struct {
		name              string
		policy            string
		wantMissingPolicy bool
	}{
		{name: "text inside another source is not a directive", policy: "img-src https://cdn.example/frame-ancestors", wantMissingPolicy: true},
		{name: "empty directive is malformed", policy: "default-src 'self'; frame-ancestors;", wantMissingPolicy: true},
		{name: "valid frame ancestors directive", policy: "default-src 'self'; frame-ancestors 'none'"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			result := Normalize(httpTask(), []Record{{
				Host: "example.org", Scheme: "https", Path: "/", Port: 443, Method: "HEAD", StatusCode: 200,
				Header: map[string]string{"Content-Security-Policy": test.policy},
			}})
			missing := false
			for _, finding := range result.Findings {
				missing = missing || finding.Title == "Missing clickjacking framing policy"
			}
			if missing != test.wantMissingPolicy {
				t.Fatalf("missing framing policy=%t, want %t: %#v", missing, test.wantMissingPolicy, result.Findings)
			}
		})
	}
}

func TestNormalizeOptionsResponseRecordsOnlyCORSFinding(t *testing.T) {
	result := Normalize(httpTask(), []Record{{
		Host: "example.org", Scheme: "https", Path: "/", Port: 443, Method: "OPTIONS", StatusCode: 204,
		Header: map[string]string{"Access-Control-Allow-Origin": "*", "Access-Control-Allow-Credentials": "true"},
	}})
	if len(result.Findings) != 1 || !strings.Contains(strings.ToLower(result.Findings[0].Title), "cors") {
		t.Fatalf("OPTIONS response should yield only a CORS finding: %#v", result.Findings)
	}
}

func TestNormalizeCORSRequiresCredentialedOriginReflectionAndAllowedMethod(t *testing.T) {
	cases := []struct {
		name        string
		headers     map[string]string
		wantFinding bool
	}{
		{name: "reflected origin with credentials and GET", headers: map[string]string{"Access-Control-Allow-Origin": "https://penta.invalid", "Access-Control-Allow-Credentials": "true", "Access-Control-Allow-Methods": "GET, OPTIONS"}, wantFinding: true},
		{name: "credentials disabled", headers: map[string]string{"Access-Control-Allow-Origin": "https://penta.invalid", "Access-Control-Allow-Credentials": "false", "Access-Control-Allow-Methods": "GET"}},
		{name: "requested method not allowed", headers: map[string]string{"Access-Control-Allow-Origin": "https://penta.invalid", "Access-Control-Allow-Credentials": "true", "Access-Control-Allow-Methods": "POST"}},
		{name: "unrelated fixed origin", headers: map[string]string{"Access-Control-Allow-Origin": "https://trusted.example", "Access-Control-Allow-Credentials": "true", "Access-Control-Allow-Methods": "GET"}},
		{name: "credentials value is case sensitive", headers: map[string]string{"Access-Control-Allow-Origin": "https://penta.invalid", "Access-Control-Allow-Credentials": "True", "Access-Control-Allow-Methods": "GET"}},
		{name: "origin value must match serialized probe origin", headers: map[string]string{"Access-Control-Allow-Origin": "https://PENTA.invalid", "Access-Control-Allow-Credentials": "true", "Access-Control-Allow-Methods": "GET"}},
		{name: "method token is case sensitive", headers: map[string]string{"Access-Control-Allow-Origin": "https://penta.invalid", "Access-Control-Allow-Credentials": "true", "Access-Control-Allow-Methods": "get"}},
		{name: "wildcard with credentials is contradictory metadata", headers: map[string]string{"Access-Control-Allow-Origin": "*", "Access-Control-Allow-Credentials": "true"}, wantFinding: true},
		{name: "wildcard without credentials is not flagged", headers: map[string]string{"Access-Control-Allow-Origin": "*", "Access-Control-Allow-Credentials": "false"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			result := Normalize(httpTask(), []Record{{Host: "example.org", Scheme: "https", Path: "/", Port: 443, Method: "OPTIONS", StatusCode: 204, Header: test.headers}})
			found := false
			for _, finding := range result.Findings {
				found = found || strings.Contains(strings.ToLower(finding.Title), "cors")
			}
			if found != test.wantFinding {
				t.Fatalf("CORS finding=%t, want %t: %#v", found, test.wantFinding, result.Findings)
			}
		})
	}
}

func TestParseMalformedHTTPHeaderValuesAreDiscarded(t *testing.T) {
	input := `{"host":"example.org","scheme":"https","port":"443","path":"/","method":"OPTIONS","status_code":204,"raw_header":"HTTP/1.1 204 No Content\r\nAccess-Control-Allow-Origin https://penta.invalid\r\nAccess-Control-Allow-Credentials: true\r\nAccess-Control-Allow-Methods: GET\r\nContent-Length: private\r\n"}`
	records, err := ParseJSONL([]byte(input))
	if err != nil || len(records) != 1 {
		t.Fatalf("malformed header fixture should remain a parseable response: records=%#v err=%v", records, err)
	}
	if _, exists := records[0].Header["Access-Control-Allow-Origin"]; exists {
		t.Fatalf("malformed CORS header was retained: %#v", records[0].Header)
	}
	if _, exists := records[0].Header["Content-Length"]; exists {
		t.Fatalf("malformed content length was retained: %#v", records[0].Header)
	}
	if records[0].Header["Access-Control-Allow-Methods"] != "GET" {
		t.Fatalf("valid CORS method metadata was discarded: %#v", records[0].Header)
	}
}

func TestHTTPAdapterStopsRedirectLoopBeforeRepeatingRequest(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nprintf '%%s\\n' '{\"url\":\"https://example.org/\",\"host\":\"example.org\",\"scheme\":\"https\",\"port\":\"443\",\"path\":\"/\",\"method\":\"HEAD\",\"status_code\":302,\"location\":\"https://example.org/\"}'\n", tracePath)
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	result := (Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}).Run(context.Background(), task)
	invocations, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "redirect loop") || strings.Count(string(invocations), "-x HEAD") != 1 {
		t.Fatalf("redirect loop was not reported and stopped: status=%s reason=%q calls=%q", result.Status, result.Reason, invocations)
	}
}

func TestHTTPAdapterReauthorizesChangedDNSAnswerBeforeRedirectRequest(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nprintf '%%s\\n' '{\"url\":\"https://example.org/\",\"host\":\"example.org\",\"scheme\":\"https\",\"port\":\"443\",\"path\":\"/\",\"method\":\"HEAD\",\"status_code\":302,\"location\":\"/next\"}'\n", tracePath)
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	resolver := &changingHTTPResolver{answers: [][]netip.Addr{{netip.MustParseAddr("192.0.2.10")}, {netip.MustParseAddr("198.51.100.20")}}}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	result := (Adapter{Runner: runner, Resolver: resolver}).Run(context.Background(), task)
	invocations, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != report.ExecutionPartial || resolver.calls != 2 || strings.Count(string(invocations), "-x HEAD") != 1 || !strings.Contains(result.Reason, "redirect chain stopped") {
		t.Fatalf("changed DNS answer was not reauthorized before redirect: lookups=%d calls=%q result=%#v", resolver.calls, invocations, result)
	}
}

func TestHTTPAdapterStopsAtRedirectHopLimit(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
case "$*" in
  *"https://example.org/ -j"*) url='https://example.org/'; path='/'; location='/hop1' ;;
  *"https://example.org/hop1 -j"*) url='https://example.org/hop1'; path='/hop1'; location='/hop2' ;;
  *"https://example.org/hop2 -j"*) url='https://example.org/hop2'; path='/hop2'; location='/hop3' ;;
  *"https://example.org/hop3 -j"*) url='https://example.org/hop3'; path='/hop3'; location='/hop4' ;;
  *"https://example.org/hop4 -j"*) url='https://example.org/hop4'; path='/hop4'; location='/hop5' ;;
  *) url='https://example.org/hop5'; path='/hop5'; location='/hop6' ;;
esac
printf '{"url":"%%s","host":"example.org","scheme":"https","port":"443","path":"%%s","method":"HEAD","status_code":302,"location":"%%s"}\n' "$url" "$path" "$location"
`, tracePath)
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	result := (Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}).Run(context.Background(), task)
	invocations, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "5-hop limit") || strings.Count(string(invocations), "-x HEAD") != maxRedirects+1 {
		t.Fatalf("redirect hop limit was not enforced: status=%s reason=%q calls=%q", result.Status, result.Reason, invocations)
	}
}

type changingHTTPResolver struct {
	answers [][]netip.Addr
	calls   int
}

func (resolver *changingHTTPResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	index := min(resolver.calls, len(resolver.answers)-1)
	resolver.calls++
	return resolver.answers[index], nil
}

func httpTask() scanner.Task {
	return scanner.Task{
		ModuleID: "http-analysis", Target: target.Target{Kind: target.KindDomain, Host: "example.org", Scheme: "https", Port: 443},
		Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 4, Concurrency: 2, HostsRequested: 1,
		Timeout: 10 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "HTTP fixture", Authorized: true},
			Targets:    scope.Targets{Domains: []string{"example.org", "*.example.org"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 8, AllowedPorts: []int{443, 8443}, AllowedMethods: []string{"HEAD"}, AllowedCategories: []string{"http"}},
		},
	}
}

func httpPathCheckID(method, path string) string {
	return checkIDForPath(method, path)
}

func TestNormalizeKeepsEvidenceDistinctAcrossPorts(t *testing.T) {
	records := []Record{
		{URL: "https://example.org/", Host: "example.org", Scheme: "https", Path: "/", Port: 443, Method: "HEAD", StatusCode: 200},
		{URL: "https://example.org:8443/", Host: "example.org", Scheme: "https", Path: "/", Port: 8443, Method: "HEAD", StatusCode: 200},
	}
	result := Normalize(httpTask(), records)
	if len(result.Evidence) != 2 {
		t.Fatalf("evidence count = %d, want separate evidence for both ports: %#v", len(result.Evidence), result.Evidence)
	}
	if result.Evidence[0].ID == result.Evidence[1].ID {
		t.Fatalf("different service ports collided on evidence ID %q", result.Evidence[0].ID)
	}
	for _, expectedURL := range []string{"https://example.org/", "https://example.org:8443/"} {
		found := false
		for _, evidence := range result.Evidence {
			if strings.Contains(evidence.Content, expectedURL) {
				found = true
			}
		}
		if !found {
			t.Errorf("normalized evidence lost endpoint %s: %#v", expectedURL, result.Evidence)
		}
	}
}

func TestHTTPAdapterDoesNotFollowLocationOnSuccessfulResponse(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nprintf '%%s\\n' '{\"url\":\"https://example.org/\",\"host\":\"example.org\",\"scheme\":\"https\",\"port\":\"443\",\"path\":\"/\",\"method\":\"HEAD\",\"status_code\":200,\"location\":\"/next\"}'\n", tracePath)
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.AuthorizedScope.Targets.IPs = []string{"192.0.2.10"}
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	result := (Adapter{Runner: runner, Resolver: staticHTTPResolver{addresses: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}}).Run(context.Background(), task)
	invocations, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(invocations), "-x HEAD"); got != 1 {
		t.Fatalf("successful response Location triggered %d HEAD requests, want only the initial request: %q", got, invocations)
	}
	if result.Status != report.ExecutionPartial {
		t.Fatalf("single successful root response should remain partial while required paths are missing: status=%s reason=%q", result.Status, result.Reason)
	}
	coverage := report.SummarizeCoverage(result.Checks)
	if coverage.CompletedRequiredChecks != 1 || coverage.State != report.CoveragePartial {
		t.Fatalf("root response coverage=%#v, want one completed required check and partial coverage", coverage)
	}
}

func TestHTTPAdapterEnforcesResolvedHostBudgetAcrossRedirects(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "invocations.txt")
	toolPath := filepath.Join(t.TempDir(), "httpx-fixture")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nprintf '%%s\\n' '{\"url\":\"https://192.0.2.10/\",\"host\":\"192.0.2.10\",\"scheme\":\"https\",\"port\":\"443\",\"path\":\"/\",\"method\":\"HEAD\",\"status_code\":302,\"location\":\"https://198.51.100.20/next\"}'\n", tracePath)
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	task := httpTask()
	task.Target = target.Target{Kind: target.KindAddress, Host: "192.0.2.10", Scheme: "https", Port: 443}
	task.AuthorizedScope.Targets = scope.Targets{IPs: []string{"192.0.2.10", "198.51.100.20"}}
	task.AuthorizedScope.Policy.MaxHosts = 1
	runner := &scanner.ProcessRunner{Tools: httpToolResolver{path: toolPath}, Workspace: t.TempDir()}
	result := (Adapter{Runner: runner}).Run(context.Background(), task)
	invocations, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != report.ExecutionPartial || !strings.Contains(result.Reason, "redirect chain stopped") {
		t.Fatalf("redirect outside the resolved-host budget was not recorded: %#v", result)
	}
	if got := strings.Count(string(invocations), "-x HEAD"); got != 1 {
		t.Fatalf("HTTP issued %d HEAD probes for a max_hosts=1 scope, want only the initial request: %q", got, invocations)
	}
}
