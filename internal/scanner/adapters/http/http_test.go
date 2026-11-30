package http

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/target"
	"penta/internal/tools"
)

const httpxFixture = `{"url":"https://example.org/","input":"https://example.org/","host":"example.org","scheme":"https","port":"443","path":"/","method":"HEAD","status_code":200,"title":"Example","webserver":"nginx/1.25","location":"","tech":["nginx"],"header":{"Server":"nginx/1.25","X-Powered-By":"Express/4.17.1","Access-Control-Allow-Origin":"*","Access-Control-Allow-Credentials":"true","Set-Cookie":"session=private-token"}}`

func TestParseHTTPXJSONLRetainsValidLinesAndRedactsHeaders(t *testing.T) {
	input := httpxFixture + "\ninvalid-json\n{\"url\":\"https://api.example.org/\",\"status_code\":204}\n"
	records, err := ParseJSONL([]byte(input))
	if err == nil || len(records) != 2 {
		t.Fatalf("ParseJSONL() records=%#v err=%v", records, err)
	}
	if records[0].StatusCode != 200 || records[0].Header["Access-Control-Allow-Origin"] != "*" {
		t.Fatalf("HTTP record was not parsed: %#v", records[0])
	}
	if _, exists := records[0].Header["Set-Cookie"]; exists {
		t.Fatalf("sensitive response header was retained: %#v", records[0].Header)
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
	for _, expected := range []string{"-u https://example.org/", "-j", "-sc", "-title", "-location", "-server", "-td", "-irh", "-duc", "-x HEAD", "-rl 4", "-t 2", "-allow 192.0.2.10"} {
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

func TestNormalizeOptionsResponseRecordsOnlyCORSFinding(t *testing.T) {
	result := Normalize(httpTask(), []Record{{
		Host: "example.org", Scheme: "https", Path: "/", Port: 443, Method: "OPTIONS", StatusCode: 204,
		Header: map[string]string{"Access-Control-Allow-Origin": "*", "Access-Control-Allow-Credentials": "true"},
	}})
	if len(result.Findings) != 1 || !strings.Contains(strings.ToLower(result.Findings[0].Title), "cors") {
		t.Fatalf("OPTIONS response should yield only a CORS finding: %#v", result.Findings)
	}
}

func httpTask() scanner.Task {
	return scanner.Task{
		ModuleID: "http-analysis", Target: target.Target{Kind: target.KindDomain, Host: "example.org", Scheme: "https", Port: 443},
		Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 4, Concurrency: 2, HostsRequested: 1,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "HTTP fixture", Authorized: true},
			Targets:    scope.Targets{Domains: []string{"example.org", "*.example.org"}},
			Policy:     scope.Policy{ActiveScanning: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 8, AllowedPorts: []int{443, 8443}, AllowedMethods: []string{"HEAD"}, AllowedCategories: []string{"http"}},
		},
	}
}
