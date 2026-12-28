package scanner

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
)

func TestBuildWebParameterValidationPlanMapsSafeGETQueryAndFormFields(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	results := []TaskResult{{
		TaskID: "discovery-task-fixture", ModuleID: "web-route-discovery", Target: discovery.Target.Host, Port: discovery.Port,
		Status: report.ExecutionPartial,
		Assets: []report.Asset{
			{ID: "endpoint-search", Type: "web_endpoint", Metadata: map[string]any{
				"method": "GET", "path": "/search", "query_parameters": []string{"q", "token"}, "query_value": "response-value-secret",
			}},
			{ID: "form-search", Type: "web_form", Metadata: map[string]any{
				"method": "GET", "path": "/lookup", "query_parameters": []string{"category"},
				"fields": []map[string]any{
					{"name": "term", "type": "search", "required": true, "value": "form-value-secret"},
					{"name": "password", "type": "password"},
					{"name": "csrf", "type": "hidden"},
				},
			}},
			{ID: "operation-get", Type: "api_operation", Metadata: map[string]any{
				"method": "GET", "path": "/api/items", "parameters": []string{"query:filter", "path:item_id", "header:authorization"},
			}},
			{ID: "endpoint-post", Type: "web_endpoint", Metadata: map[string]any{
				"method": "POST", "path": "/comments", "query_parameters": []string{"message"},
			}},
			{ID: "form-post", Type: "web_form", Metadata: map[string]any{
				"method": "POST", "path": "/comments", "fields": []map[string]any{{"name": "message", "type": "text"}},
			}},
		},
	}}

	plan := BuildWebParameterValidationPlan(discovery, results)
	if plan.Status != report.ExecutionPartial || plan.Truncated || len(plan.Tasks) != 1 || plan.Reason == "" {
		t.Fatalf("plan = %#v; want one bounded GET task and partial status for filtered candidates", plan)
	}
	generated := plan.Tasks[0]
	if generated.ModuleID != "web-parameter-validation" || generated.Method != "GET" || generated.Action != scope.ActionActive || generated.Category != "http" {
		t.Fatalf("generated task contract = %#v", generated)
	}
	if generated.PostConsent || generated.Target != discovery.Target || generated.Port != discovery.Port || generated.Rate != discovery.Rate || generated.Concurrency != discovery.Concurrency || generated.HostsRequested != discovery.HostsRequested || generated.MaxResolvedAddresses != discovery.MaxResolvedAddresses || generated.Timeout != discovery.Timeout || generated.Preset != discovery.Preset {
		t.Fatalf("generated task did not inherit only safe discovery controls: %#v", generated)
	}
	got := make(map[string]string)
	for _, candidate := range generated.WebProbeTargets {
		key := candidate.URL + "?" + candidate.Parameter
		got[key] = candidate.Method
		if candidate.Method != "GET" || candidate.MarkerAllowed || !candidate.CheckSQLi || !candidate.CheckXSS {
			t.Errorf("generated candidate is not GET-only and marker-disabled: %#v", candidate)
		}
	}
	want := map[string]string{
		"https://app.example.test/search?q":         "GET",
		"https://app.example.test/lookup?category":  "GET",
		"https://app.example.test/lookup?term":      "GET",
		"https://app.example.test/api/items?filter": "GET",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("generated route parameters = %#v; want %#v", got, want)
	}
}

func TestBuildWebParameterValidationPlanSkipsActionsPlaceholdersAndTokenPaths(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	result := TaskResult{
		TaskID: "discovery-task-fixture", ModuleID: "web-route-discovery", Target: discovery.Target.Host, Port: discovery.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{
			{ID: "logout", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/account/logout", "query_parameters": []string{"next"}}},
			{ID: "object", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/orders/{order_id}", "query_parameters": []string{"expand"}}},
			{ID: "reset-token", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/account/reset/Ab12cD34", "query_parameters": []string{"return_to"}}},
			{ID: "reset-password", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/account/reset-password", "query_parameters": []string{"next"}}},
			{ID: "verify-email", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/account/verify-email", "query_parameters": []string{"next"}}},
			{ID: "long", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/" + strings.Repeat("a", 513), "query_parameters": []string{"q"}}},
		},
	}
	plan := BuildWebParameterValidationPlan(discovery, []TaskResult{result})
	if len(plan.Tasks) != 0 || plan.Status != report.ExecutionSkippedConfiguration || plan.SkippedCandidates < 6 {
		t.Fatalf("unsafe route plan = %#v; want no tasks and explicit skipped candidates", plan)
	}
}

func TestBuildWebParameterValidationPlanFailsClosedWhenScopeDeniesGET(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	discovery.AuthorizedScope.Policy.AllowedMethods = []string{"POST"}
	result := TaskResult{
		TaskID: "discovery-task-fixture", ModuleID: "web-route-discovery", Target: discovery.Target.Host, Port: discovery.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}}}},
	}
	plan := BuildWebParameterValidationPlan(discovery, []TaskResult{result})
	if plan.Status != report.ExecutionDeniedScope || len(plan.Tasks) != 0 {
		t.Fatalf("scope-denied plan = %#v; want denied with no task", plan)
	}
}

func TestBuildWebParameterValidationPlanCapsTotalCandidatesAndReportsTruncation(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	parameters := make([]string, 40)
	for index := range parameters {
		parameters[index] = fmt.Sprintf("parameter_%02d", index)
	}
	result := TaskResult{
		TaskID: "discovery-task-fixture", ModuleID: "web-route-discovery", Target: discovery.Target.Host, Port: discovery.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "wide", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/wide", "query_parameters": parameters}}},
	}
	plan := BuildWebParameterValidationPlan(discovery, []TaskResult{result})
	if plan.Status != report.ExecutionPartial || !plan.Truncated || len(plan.Tasks) != 1 || len(plan.Tasks[0].WebProbeTargets) != 32 || plan.SkippedCandidates != 8 || plan.Reason == "" {
		t.Fatalf("capped plan = %#v; want exactly 32 probes and an explicit partial reason", plan)
	}
	if len([]rune(plan.Reason)) > maxWebValidationPlanReasonRunes {
		t.Fatalf("truncation reason exceeded display bound: %q", plan.Reason)
	}
}

func TestBuildWebParameterValidationPlanHasStableIDsAndDoesNotCopyValuesOrConsent(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	makeResult := func(parameters []string) TaskResult {
		return TaskResult{
			TaskID: "discovery-task-fixture", ModuleID: "web-route-discovery", Target: discovery.Target.Host, Port: discovery.Port,
			Status: report.ExecutionCompleted,
			Assets: []report.Asset{{ID: "search", Type: "web_endpoint", Metadata: map[string]any{
				"method": "GET", "path": "/search", "query_parameters": parameters, "body": "response-body-secret",
			}}},
			Evidence: []report.Evidence{{Content: "response-value-secret"}},
		}
	}
	first := BuildWebParameterValidationPlan(discovery, []TaskResult{makeResult([]string{"b", "a"})})
	second := BuildWebParameterValidationPlan(discovery, []TaskResult{makeResult([]string{"a", "b"})})
	if len(first.Tasks) != 1 || len(second.Tasks) != 1 || first.Tasks[0].ID != second.Tasks[0].ID || !reflect.DeepEqual(first.Tasks[0].WebProbeTargets, second.Tasks[0].WebProbeTargets) {
		t.Fatalf("plan IDs/targets vary with metadata order: first=%#v second=%#v", first, second)
	}
	encoded, err := json.Marshal(first.Tasks[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"response-body-secret", "response-value-secret", "post_consent", "POST"} {
		if strings.Contains(string(encoded), secret) {
			t.Errorf("serialized validation task copied forbidden response/POST data %q: %s", secret, encoded)
		}
	}
	if first.Tasks[0].PostConsent {
		t.Fatal("generated task inherited run-time POST consent")
	}
	for _, candidate := range first.Tasks[0].WebProbeTargets {
		if candidate.Method != "GET" || candidate.MarkerAllowed {
			t.Fatalf("candidate unexpectedly grants POST marker permission: %#v", candidate)
		}
	}
}

func TestBuildWebParameterValidationPlanRejectsMismatchedDiscoveryResult(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	result := TaskResult{
		TaskID: "other-host-discovery", ModuleID: "web-route-discovery", Target: "other.example.test", Port: discovery.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}}}},
	}
	plan := BuildWebParameterValidationPlan(discovery, []TaskResult{result})
	if len(plan.Tasks) != 0 || plan.Status != report.ExecutionSkippedConfiguration || plan.SkippedCandidates == 0 {
		t.Fatalf("mismatched result plan = %#v; want result skipped without task", plan)
	}
}

func TestBuildWebPostMarkerPlanSelectsOneSafeTextFieldPerAuthorizedForm(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	discovery.ProfileID = "blackbox-full"
	discovery.AuthorizedScope.Policy.AllowPost = true
	discovery.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	result := TaskResult{
		TaskID: discovery.ID, ModuleID: discovery.ModuleID, Target: discovery.Target.Host, Port: discovery.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "feedback-form", Type: "web_form", Metadata: map[string]any{
			"method": "POST", "path": "/feedback", "fields": []map[string]any{
				{"name": "message", "type": "textarea", "required": true},
				{"name": "password", "type": "password"},
				{"name": "csrf", "type": "hidden"},
			}, "submitted_value": "must-not-copy",
		}}},
	}

	plan := BuildWebPostMarkerPlan(discovery, []TaskResult{result}, true, []string{"/feedback"})
	if plan.Status != report.ExecutionCompleted || len(plan.Tasks) != 1 || plan.Reason != "" {
		t.Fatalf("POST marker plan = %#v; want one task from the authorized form", plan)
	}
	task := plan.Tasks[0]
	if task.ModuleID != "web-parameter-validation" || task.Method != "GET" || task.Action != scope.ActionActive || task.Category != "http" || !task.PostConsent {
		t.Fatalf("generated task contract = %#v", task)
	}
	if len(task.WebProbeTargets) != 1 {
		t.Fatalf("POST marker candidates = %#v; want one safe text field", task.WebProbeTargets)
	}
	candidate := task.WebProbeTargets[0]
	if candidate.URL != "https://app.example.test/feedback" || candidate.Method != "POST" || candidate.Parameter != "message" || !candidate.CheckXSS || !candidate.MarkerAllowed || candidate.CheckSQLi {
		t.Fatalf("unsafe or incomplete POST marker candidate: %#v", candidate)
	}
	encoded, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"must-not-copy", "password", "csrf"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("POST marker task copied disallowed form data %q: %s", forbidden, encoded)
		}
	}
	withoutConsent := BuildWebPostMarkerPlan(discovery, []TaskResult{result}, false, nil)
	if len(withoutConsent.Tasks) != 0 || !strings.Contains(withoutConsent.Reason, "current-run POST confirmation") {
		t.Fatalf("planner scheduled a POST marker without current-run consent: %#v", withoutConsent)
	}
}

func TestBuildWebPostMarkerPlanCreatesOneResumableTaskPerForm(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	discovery.AuthorizedScope.Policy.AllowPost = true
	discovery.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	result := TaskResult{
		TaskID: discovery.ID, ModuleID: discovery.ModuleID, Target: discovery.Target.Host, Port: discovery.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{
			{ID: "feedback-form", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/feedback", "fields": []map[string]any{{"name": "message", "type": "textarea"}}}},
			{ID: "review-form", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/reviews", "fields": []map[string]any{{"name": "comment", "type": "text"}}}},
		},
	}

	plan := BuildWebPostMarkerPlan(discovery, []TaskResult{result}, true, []string{"/feedback", "/reviews"})
	if len(plan.Tasks) != 2 {
		t.Fatalf("POST marker tasks=%#v; want one independently resumable task per form", plan.Tasks)
	}
	seenIDs := make(map[string]bool, len(plan.Tasks))
	seenURLs := make(map[string]bool, len(plan.Tasks))
	for _, task := range plan.Tasks {
		if seenIDs[task.ID] || len(task.WebProbeTargets) != 1 {
			t.Fatalf("POST task was grouped or reused an ID: %#v", task)
		}
		seenIDs[task.ID] = true
		candidate := task.WebProbeTargets[0]
		if candidate.Method != "POST" || !candidate.MarkerAllowed || seenURLs[candidate.URL] {
			t.Fatalf("POST task does not isolate a unique form candidate: %#v", task)
		}
		seenURLs[candidate.URL] = true
	}
}

func TestBuildWebPostMarkerPlanFailsClosedForMissingScopeGrantOrBusinessPath(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	discovery.ProfileID = "blackbox-full"
	result := TaskResult{
		TaskID: discovery.ID, ModuleID: discovery.ModuleID, Target: discovery.Target.Host, Port: discovery.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{
			{ID: "feedback", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/feedback", "fields": []map[string]any{{"name": "message", "type": "text"}}}},
			{ID: "checkout", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/checkout", "fields": []map[string]any{{"name": "message", "type": "text"}}}},
		},
	}
	plan := BuildWebPostMarkerPlan(discovery, []TaskResult{result}, true, []string{"/feedback"})
	if len(plan.Tasks) != 0 || plan.SkippedCandidates != 2 || plan.Status != report.ExecutionSkippedConfiguration {
		t.Fatalf("POST scope denial = %#v; want both discovered forms skipped before task creation", plan)
	}

	discovery.AuthorizedScope.Policy.AllowPost = true
	discovery.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	plan = BuildWebPostMarkerPlan(discovery, []TaskResult{result}, true, []string{"/feedback"})
	if len(plan.Tasks) != 1 || plan.SkippedCandidates != 1 || len(plan.Tasks[0].WebProbeTargets) != 1 || plan.Tasks[0].WebProbeTargets[0].URL != "https://app.example.test/feedback" {
		t.Fatalf("business-action path was not filtered: %#v", plan)
	}
}

func TestBuildWebPostMarkerPlanRequiresExactApprovedRoute(t *testing.T) {
	discovery := webValidationDiscoveryTask(t)
	discovery.AuthorizedScope.Policy.AllowPost = true
	discovery.AuthorizedScope.Policy.AllowedMethods = []string{"GET", "POST"}
	result := TaskResult{
		TaskID: discovery.ID, ModuleID: discovery.ModuleID, Target: discovery.Target.Host, Port: discovery.Port,
		Status: report.ExecutionCompleted,
		Assets: []report.Asset{
			{ID: "contact", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/contact", "fields": []map[string]any{{"name": "message", "type": "text"}}}},
			{ID: "feedback", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/feedback", "fields": []map[string]any{{"name": "comment", "type": "textarea"}}}},
		},
	}

	plan := BuildWebPostMarkerPlan(discovery, []TaskResult{result}, true, []string{"/feedback/"})
	if len(plan.Tasks) != 1 || plan.Tasks[0].WebProbeTargets[0].URL != "https://app.example.test/feedback" {
		t.Fatalf("route approval was not exact and canonicalized: %#v", plan)
	}
	blocked := BuildWebPostMarkerPlan(discovery, []TaskResult{result}, true, nil)
	if len(blocked.Tasks) != 0 {
		t.Fatalf("broad POST consent scheduled an unreviewed route: %#v", blocked.Tasks)
	}
	if _, err := NormalizePOSTRouteApprovals([]string{"https://app.example.test/feedback"}); err == nil {
		t.Fatal("route approval accepted a full URL instead of an exact path")
	}
}

func webValidationDiscoveryTask(t *testing.T) Task {
	t.Helper()
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	return Task{
		ID: "discovery-task-fixture", ModuleID: "web-route-discovery", ProfileID: "web-application",
		Target: parsed[0], Port: 443, Action: scope.ActionActive, Method: "GET", Category: "http",
		Rate: 4, Concurrency: 2, HostsRequested: 1, MaxDiscoveredHosts: 20, MaxResolvedAddresses: 3,
		Preset: "standard", Timeout: 90 * time.Second,
		AuthorizedScope: scope.Scope{
			Engagement: scope.Engagement{Name: "synthetic fixture", Authorized: true},
			Targets:    scope.Targets{Domains: []string{"app.example.test"}},
			Policy: scope.Policy{
				ActiveScanning: true, MaxRate: 10, MaxConcurrency: 4, MaxHosts: 25,
				AllowedPorts: []int{443}, AllowedMethods: []string{"GET"}, AllowedCategories: []string{"http"},
			},
		},
	}
}
