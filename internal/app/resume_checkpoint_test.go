package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/storage"
	"penta/internal/target"
)

func TestDecodeStoredTaskResultRejectsCorruptCheckpointMetadata(t *testing.T) {
	expected := scanner.Task{ID: "task-1", ModuleID: "dns-inventory"}
	tests := []struct {
		name   string
		status string
		result string
	}{
		{name: "malformed JSON", status: "completed", result: `{"task_id":`},
		{name: "null result", status: "completed", result: `null`},
		{name: "wrong task ID", status: "completed", result: `{"task_id":"other","module_id":"dns-inventory","status":"completed"}`},
		{name: "wrong module", status: "completed", result: `{"task_id":"task-1","module_id":"http-analysis","status":"completed"}`},
		{name: "wrong status", status: "completed", result: `{"task_id":"task-1","module_id":"dns-inventory","status":"failed_exit"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stored := storage.StoredScanTask{TaskRecord: storage.TaskRecord{
				ID: "task-1", ModuleID: "dns-inventory", Status: test.status, ResultJSON: []byte(test.result),
			}}
			_, _, err := decodeStoredTaskResult(stored, expected)
			if err == nil {
				t.Fatal("corrupt checkpoint was accepted")
			}
		})
	}
}

func TestDecodeStoredTaskResultAllowsMissingLegacyResult(t *testing.T) {
	stored := storage.StoredScanTask{TaskRecord: storage.TaskRecord{ID: "task-1", ModuleID: "dns-inventory", Status: "completed"}}
	result, available, err := decodeStoredTaskResult(stored, scanner.Task{ID: "task-1", ModuleID: "dns-inventory"})
	if err != nil || available || result.TaskID != "" {
		t.Fatalf("missing legacy result = %#v, available=%t, error=%v", result, available, err)
	}
}

func TestReportValidationRejectsDanglingReferencesInResumeCheckpoint(t *testing.T) {
	checkpoint := scanner.TaskResult{
		TaskID: "task-1", ModuleID: "dns-inventory", Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "asset-1", Type: "host", EvidenceIDs: []string{"missing-evidence"}}},
	}
	input := buildScanReport("scan-checkpoint", "dns-server", scanner.Plan{
		Tasks: []scanner.Task{{ID: "task-1", ModuleID: "dns-inventory"}},
	}, map[string]scanner.TaskResult{"task-1": checkpoint})
	err := input.Validate()
	if err == nil || !strings.Contains(err.Error(), "unknown evidence") {
		t.Fatalf("corrupt checkpoint graph validation = %v", err)
	}
}

func TestMayReuseTaskCheckpointRequiresCompatibleConfigAndCurrentAuthorization(t *testing.T) {
	for _, test := range []struct {
		name                   string
		compatible, authorized bool
		want                   bool
	}{
		{name: "matching configuration and scope", compatible: true, authorized: true, want: true},
		{name: "configuration changed", authorized: true},
		{name: "current scope denies", compatible: true},
		{name: "both changed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := mayReuseTaskCheckpoint(test.compatible, test.authorized)
			if got != test.want {
				t.Fatalf("mayReuseTaskCheckpoint() = %t; want %t", got, test.want)
			}
		})
	}
}

func TestCheckpointConfigurationCompatibilityUsesSavedReportForLegacyPlan(t *testing.T) {
	current := scanner.Plan{
		ProfileID: "dns-server", ScopeReference: "sha256:current-scope",
		ModuleVersions: map[string]string{"dns-inventory": "0.1.0"},
		Tasks:          []scanner.Task{{ID: "task-1", ModuleID: "dns-inventory", ModuleVersion: "0.1.0"}},
	}
	legacy := current
	legacy.ModuleVersions = nil
	legacy.Tasks = []scanner.Task{{ID: "task-1", ModuleID: "dns-inventory"}}
	saved := report.Report{Reproducibility: report.Reproducibility{ConfigurationDigest: scanConfigurationDigest(current)}}
	if !checkpointConfigurationCompatible(legacy, current, &saved) {
		t.Fatal("saved report digest did not preserve compatibility for a legacy plan missing derived module versions")
	}
	changed := current
	changed.Ports = []int{443}
	if checkpointConfigurationCompatible(legacy, changed, &saved) {
		t.Fatal("changed effective plan reused the saved report digest")
	}
	if checkpointConfigurationCompatible(legacy, current, nil) {
		t.Fatal("legacy plan without a saved digest was treated as compatible despite missing metadata")
	}
}

func TestCheckpointConfigurationIgnoresPerRunPOSTConsentChange(t *testing.T) {
	base := scanner.Plan{
		ProfileID: "web-application", ScopeReference: "sha256:scope",
		Tasks: []scanner.Task{{ID: "task-1", ModuleID: "http-analysis", ModuleVersion: "1.0.0"}},
	}
	confirmed := base
	confirmed.PostConsentGranted = true
	if scanConfigurationDigest(base) != scanConfigurationDigest(confirmed) {
		t.Fatal("changing per-run POST consent invalidated unrelated completed task checkpoints")
	}
}

func TestCheckpointConfigurationIgnoresNewlyAuthorizedAdaptiveTasks(t *testing.T) {
	base := scanner.Plan{
		ProfileID: "blackbox-full", ScopeReference: "sha256:scope",
		Tasks: []scanner.Task{{ID: "http-task", ModuleID: "http-analysis", ModuleVersion: "1.0.0"}},
	}
	withPostReview := base
	withPostReview.Tasks = append(append([]scanner.Task(nil), base.Tasks...),
		scanner.Task{ID: "route-task", ModuleID: "web-route-discovery", ModuleVersion: "1.0.0"},
		scanner.Task{ID: "post-marker-task", ModuleID: "web-parameter-validation", ModuleVersion: "1.0.0", WebProbeTargets: []scanner.WebProbeTarget{{URL: "https://app.example.test/feedback", Method: "POST", Parameter: "message", CheckXSS: true, MarkerAllowed: true}}},
	)
	if scanConfigurationDigest(base) != scanConfigurationDigest(withPostReview) {
		t.Fatal("adding validated adaptive work invalidated completed static task checkpoints")
	}
	changedStatic := withPostReview
	changedStatic.Tasks = append([]scanner.Task(nil), withPostReview.Tasks...)
	changedStatic.Tasks[0].Rate++
	if scanConfigurationDigest(base) == scanConfigurationDigest(changedStatic) {
		t.Fatal("changing a static task configuration did not invalidate its checkpoints")
	}
}

func TestCheckpointSchemaCompatibilityRequiresCurrentSchemaEvidence(t *testing.T) {
	current := report.Report{ToolVersions: map[string]string{"report_schema": report.ReportSchemaVersion}}
	previous := report.Report{ToolVersions: map[string]string{"report_schema": "1"}}
	unknown := report.Report{ToolVersions: map[string]string{"report_schema": "unknown"}}
	for _, test := range []struct {
		name    string
		attempt string
		report  *report.Report
		want    bool
	}{
		{name: "current attempt and report", attempt: report.ReportSchemaVersion, report: &current, want: true},
		{name: "legacy attempt with current report", attempt: "legacy", report: &current, want: true},
		{name: "unknown attempt with current report", attempt: "unknown", report: &current, want: true},
		{name: "old attempt schema", attempt: "1", report: &current},
		{name: "old report schema", attempt: report.ReportSchemaVersion, report: &previous},
		{name: "no schema evidence", attempt: "legacy", report: nil},
		{name: "unknown report schema", attempt: "legacy", report: &unknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := checkpointSchemaCompatible(test.attempt, test.report); got != test.want {
				t.Fatalf("checkpointSchemaCompatible(%q, %#v) = %t; want %t", test.attempt, test.report, got, test.want)
			}
		})
	}
}

func TestBuildScanReportCarriesResumeWarnings(t *testing.T) {
	warning := "Saved observations were not reused after a configuration change."
	result := buildScanReport("scan-warning", "dns-server", scanner.Plan{Warnings: []string{warning}}, nil)
	if len(result.Warnings) != 1 || result.Warnings[0] != warning {
		t.Fatalf("scan report warnings = %#v", result.Warnings)
	}
}

func TestRestoreAdaptiveWebTasksRebuildsAndReauthorizesStoredRequests(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	savedScope := scope.Scope{
		Engagement: scope.Engagement{Name: "saved fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET"}, AllowedCategories: []string{"http"}},
	}
	httpTask := scanner.Task{ID: "scan-http-resume", ModuleID: "http-analysis", ProfileID: "blackbox-full", Target: parsed[0], Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: 10 * time.Second, AuthorizedScope: savedScope}
	httpResult := scanner.TaskResult{TaskID: httpTask.ID, ModuleID: httpTask.ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "web-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 401}}}}
	savedAuthorizationPlan := scanner.Plan{ProfileID: "blackbox-full", Tasks: []scanner.Task{httpTask}}
	routeTasks := buildAdaptiveWebRouteTasks(savedAuthorizationPlan, map[string]scanner.TaskResult{httpTask.ID: httpResult})
	if len(routeTasks) != 1 {
		t.Fatalf("route tasks = %#v; want one", routeTasks)
	}
	routeResult := scanner.TaskResult{TaskID: routeTasks[0].ID, ModuleID: routeTasks[0].ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}}}}}
	validationTasks, warnings := buildAdaptiveWebValidationTasks(scanner.Plan{ProfileID: savedAuthorizationPlan.ProfileID, Tasks: routeTasks}, map[string]scanner.TaskResult{routeTasks[0].ID: routeResult})
	if len(validationTasks) != 1 || len(warnings) != 0 {
		t.Fatalf("validation tasks=%#v warnings=%#v; want one safe task", validationTasks, warnings)
	}
	storedPlan := savedAuthorizationPlan
	storedPlan.Tasks = append(append([]scanner.Task(nil), savedAuthorizationPlan.Tasks...), routeTasks...)
	storedPlan.Tasks = append(storedPlan.Tasks, validationTasks...)
	storedPlan.ModuleVersions = map[string]string{"web-route-discovery": "0.1.0", "web-parameter-validation": "0.1.0"}
	storedResult := func(result scanner.TaskResult) storage.StoredScanTask {
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return storage.StoredScanTask{TaskRecord: storage.TaskRecord{ID: result.TaskID, ModuleID: result.ModuleID, Status: string(result.Status), ResultJSON: encoded}}
	}
	storedTasks := []storage.StoredScanTask{storedResult(httpResult), storedResult(routeResult)}
	currentScope := savedScope
	currentScope.Policy.AllowedMethods = []string{"HEAD"}
	restored, restoredWarnings, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, storedPlan, storedTasks, currentScope)
	if err != nil {
		t.Fatalf("restoreAdaptiveWebTasks(): %v", err)
	}
	if len(restored) != 2 || len(restoredWarnings) != 0 {
		t.Fatalf("restored adaptive tasks=%#v warnings=%#v; want route and validation tasks", restored, restoredWarnings)
	}
	for _, task := range restored {
		if task.InitialStatus != report.ExecutionDeniedScope || task.Method != "GET" {
			t.Errorf("restored dynamic request was not denied by current scope: %#v", task)
		}
	}
	tampered := storedPlan
	tampered.Tasks = append([]scanner.Task(nil), storedPlan.Tasks...)
	tampered.Tasks[len(tampered.Tasks)-1].WebProbeTargets[0].URL = "https://outside.example.test/search"
	if _, _, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, tampered, storedTasks, savedScope); err == nil {
		t.Fatal("resume accepted a stored adaptive request that differed from rebuilt route evidence")
	}
}

func TestRestoreAdaptiveWebTasksRebuildsAuthenticatedActorTasksAndReauthorizesThem(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	savedScope := scope.Scope{
		Engagement: scope.Engagement{Name: "auth resume fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET"}, AllowedCategories: []string{"http"}},
	}
	httpTask := scanner.Task{ID: "auth-resume-http", ModuleID: "http-analysis", ProfileID: "blackbox-full", Target: parsed[0], Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: savedScope}
	httpResult := scanner.TaskResult{TaskID: httpTask.ID, ModuleID: httpTask.ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "auth-resume-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 200}}}}
	savedAuthorizationPlan := scanner.Plan{ProfileID: "blackbox-full", AuthProfileID: "fixture-accounts", AuthActors: []scanner.AuthActor{{ID: "user_a", Role: "user", Type: "bearer-env"}}, Tasks: []scanner.Task{httpTask}}
	routeTasks := buildAdaptiveWebRouteTasks(savedAuthorizationPlan, map[string]scanner.TaskResult{httpTask.ID: httpResult})
	if len(routeTasks) != 1 {
		t.Fatalf("route tasks = %#v; want one", routeTasks)
	}
	routeResult := scanner.TaskResult{TaskID: routeTasks[0].ID, ModuleID: routeTasks[0].ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted}
	authPlan := savedAuthorizationPlan
	authPlan.Tasks = routeTasks
	authTasks, warnings := buildAdaptiveAuthenticatedTasks(authPlan, map[string]scanner.TaskResult{routeTasks[0].ID: routeResult})
	if len(authTasks) != 1 || len(warnings) != 0 {
		t.Fatalf("authenticated tasks=%#v warnings=%#v", authTasks, warnings)
	}
	storedPlan := savedAuthorizationPlan
	storedPlan.Tasks = append(append([]scanner.Task(nil), savedAuthorizationPlan.Tasks...), routeTasks...)
	storedPlan.Tasks = append(storedPlan.Tasks, authTasks...)
	storedPlan.ModuleVersions = map[string]string{"web-route-discovery": "0.1.0", "authenticated-web-observation": "0.1.0"}
	encodeStored := func(result scanner.TaskResult) storage.StoredScanTask {
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return storage.StoredScanTask{TaskRecord: storage.TaskRecord{ID: result.TaskID, ModuleID: result.ModuleID, Status: string(result.Status), ResultJSON: encoded}}
	}
	currentScope := savedScope
	currentScope.Policy.AuthenticatedAudit = false
	restored, restoredWarnings, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, storedPlan, []storage.StoredScanTask{encodeStored(httpResult), encodeStored(routeResult)}, currentScope)
	if err != nil {
		t.Fatalf("restoreAdaptiveWebTasks(): %v", err)
	}
	if len(restored) != 2 || len(restoredWarnings) != 1 || !strings.Contains(restoredWarnings[0], "no eligible safe GET parameters") {
		t.Fatalf("restored tasks=%#v warnings=%#v; want route and authenticated observation", restored, restoredWarnings)
	}
	var foundAuth bool
	for _, task := range restored {
		if task.ModuleID == "authenticated-web-observation" {
			foundAuth = true
			if task.AuthActorID != "user_a" || task.InitialStatus != report.ExecutionDeniedScope {
				t.Fatalf("resume did not reauthorize actor task against current scope: %#v", task)
			}
		}
	}
	if !foundAuth {
		t.Fatalf("authenticated actor task was not rebuilt: %#v", restored)
	}
}

func TestRestoreAdaptiveWebTasksRebuildsAuthenticatedObjectAccessFromRouteEvidence(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	savedScope := scope.Scope{
		Engagement: scope.Engagement{Name: "object-access resume fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy: scope.Policy{ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET"}, AllowedCategories: []string{"http"}},
	}
	httpTask := scanner.Task{ID: "object-resume-http", ModuleID: "http-analysis", ProfileID: "blackbox-full", Target: parsed[0], Port: 443,
		Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: savedScope}
	httpResult := scanner.TaskResult{TaskID: httpTask.ID, ModuleID: httpTask.ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "object-resume-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 200}}}}
	savedAuthorizationPlan := scanner.Plan{ProfileID: "blackbox-full", AuthProfileID: "fixture-accounts", AuthActors: []scanner.AuthActor{
		{ID: "user_a", Role: "user", Type: "bearer-env"}, {ID: "user_b", Role: "user", Type: "cookie-env"},
	}, Tasks: []scanner.Task{httpTask}}
	routeTasks := buildAdaptiveWebRouteTasks(savedAuthorizationPlan, map[string]scanner.TaskResult{httpTask.ID: httpResult})
	if len(routeTasks) != 1 {
		t.Fatalf("route tasks = %#v; want one", routeTasks)
	}
	routeResult := scanner.TaskResult{TaskID: routeTasks[0].ID, ModuleID: routeTasks[0].ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted,
		Assets: []report.Asset{
			{ID: "orders-collection", Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": "/api/orders", "parameters": []string{}, "source": "openapi"}},
			{ID: "order-detail", Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": "/api/orders/{order_id}", "parameters": []string{"path:order_id"}, "source": "openapi"}},
		}}
	results := map[string]scanner.TaskResult{routeTasks[0].ID: routeResult}
	adaptivePlan := savedAuthorizationPlan
	adaptivePlan.Tasks = routeTasks
	authTasks, authWarnings := buildAdaptiveAuthenticatedTasks(adaptivePlan, results)
	objectTasks, objectWarnings := buildAdaptiveObjectAccessTasks(adaptivePlan, results)
	if len(authTasks) != 2 || len(objectTasks) != 2 || len(authWarnings) != 0 || len(objectWarnings) != 0 {
		t.Fatalf("authenticated tasks=%#v warnings=%#v object tasks=%#v warnings=%#v", authTasks, authWarnings, objectTasks, objectWarnings)
	}
	storedPlan := savedAuthorizationPlan
	storedPlan.Tasks = append(append([]scanner.Task(nil), savedAuthorizationPlan.Tasks...), routeTasks...)
	storedPlan.Tasks = append(storedPlan.Tasks, authTasks...)
	storedPlan.Tasks = append(storedPlan.Tasks, objectTasks...)
	storedPlan.ModuleVersions = map[string]string{
		"web-route-discovery": "0.1.0", "authenticated-web-observation": "0.1.0", "authenticated-object-access": "0.1.0",
	}
	encodeStored := func(result scanner.TaskResult) storage.StoredScanTask {
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return storage.StoredScanTask{TaskRecord: storage.TaskRecord{ID: result.TaskID, ModuleID: result.ModuleID, Status: string(result.Status), ResultJSON: encoded}}
	}
	currentScope := savedScope
	currentScope.Policy.AuthenticatedAudit = false
	restored, warnings, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, storedPlan, []storage.StoredScanTask{encodeStored(httpResult), encodeStored(routeResult)}, currentScope)
	if err != nil {
		t.Fatalf("restoreAdaptiveWebTasks(): %v", err)
	}
	foundObjectTasks := 0
	for _, task := range restored {
		if task.ModuleID == "authenticated-object-access" {
			foundObjectTasks++
			if task.InitialStatus != report.ExecutionDeniedScope || len(task.AuthObjectProbes) != 1 || task.AuthObjectProbes[0].ObjectPathTemplate != "/api/orders/{order_id}" {
				t.Fatalf("object-access task was not rebuilt and reauthorized: %#v", task)
			}
		}
	}
	if foundObjectTasks != 2 || !strings.Contains(strings.Join(warnings, " "), "no eligible safe GET parameters") {
		t.Fatalf("restored object task count=%d warnings=%#v tasks=%#v", foundObjectTasks, warnings, restored)
	}
	tampered := storedPlan
	tampered.Tasks = append([]scanner.Task(nil), storedPlan.Tasks...)
	for index := range tampered.Tasks {
		if tampered.Tasks[index].ModuleID == "authenticated-object-access" {
			tampered.Tasks[index].AuthObjectProbes = []scanner.AuthObjectProbe{{ObjectSet: "orders", CollectionPath: "/api/orders", ObjectPathTemplate: "/api/orders/{other_id}", PathParameter: "other_id"}}
			break
		}
	}
	if _, _, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, tampered, []storage.StoredScanTask{encodeStored(httpResult), encodeStored(routeResult)}, savedScope); err == nil {
		t.Fatal("resume accepted an object-access task that differed from rebuilt route evidence")
	}
}

func TestRestoreAdaptiveWebTasksRebuildsFunctionAccessFromExactRoleEvidence(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	savedScope := scope.Scope{
		Engagement: scope.Engagement{Name: "function-access resume fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 4, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET"}, AllowedCategories: []string{"http"}},
	}
	httpTask := scanner.Task{ID: "function-resume-http", ModuleID: "http-analysis", ProfileID: "blackbox-full", Target: parsed[0], Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 2, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: savedScope}
	httpResult := scanner.TaskResult{TaskID: httpTask.ID, ModuleID: httpTask.ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "function-resume-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 200}}}}
	savedAuthorizationPlan := scanner.Plan{
		ProfileID: "blackbox-full", AuthProfileID: "fixture-accounts",
		AuthActors:         []scanner.AuthActor{{ID: "admin", Role: "admin", Type: "bearer-env"}, {ID: "user_a", Role: "user", Type: "bearer-env"}},
		AuthFunctionAccess: []scanner.AuthFunctionExpectation{{Path: "/api/admin/reports", Method: "GET", AllowRoles: []string{"admin"}, DenyRoles: []string{"user"}}},
		Tasks:              []scanner.Task{httpTask},
	}
	routeTasks := buildAdaptiveWebRouteTasks(savedAuthorizationPlan, map[string]scanner.TaskResult{httpTask.ID: httpResult})
	if len(routeTasks) != 1 {
		t.Fatalf("route tasks = %#v; want one", routeTasks)
	}
	routeResult := scanner.TaskResult{TaskID: routeTasks[0].ID, ModuleID: routeTasks[0].ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted,
		Assets: []report.Asset{{ID: "admin-reports", Type: "api_operation", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "parameters": []string{}, "source": "openapi"}}}}
	results := map[string]scanner.TaskResult{routeTasks[0].ID: routeResult}
	authPlan := savedAuthorizationPlan
	authPlan.Tasks = routeTasks
	authTasks, authWarnings := buildAdaptiveAuthenticatedTasks(authPlan, results)
	if len(authTasks) != 2 || len(authWarnings) != 0 {
		t.Fatalf("authenticated tasks=%#v warnings=%#v; want each mapped actor", authTasks, authWarnings)
	}
	for _, task := range authTasks {
		results[task.ID] = scanner.TaskResult{TaskID: task.ID, ModuleID: task.ModuleID, Target: task.Target.Host, Port: task.Port, Status: report.ExecutionCompleted,
			Assets: []report.Asset{{ID: "observed-report-route-" + task.AuthActorID, Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/api/admin/reports", "actor_id": task.AuthActorID, "status": 200}}}}
	}
	authPlan.Tasks = append(append([]scanner.Task(nil), routeTasks...), authTasks...)
	functionTasks, functionWarnings := buildAdaptiveFunctionAccessTasks(authPlan, results)
	if len(functionTasks) != 1 || len(functionWarnings) != 0 {
		t.Fatalf("function tasks=%#v warnings=%#v; want one evidence-backed task", functionTasks, functionWarnings)
	}

	storedPlan := savedAuthorizationPlan
	storedPlan.Tasks = append(append([]scanner.Task(nil), savedAuthorizationPlan.Tasks...), routeTasks...)
	storedPlan.Tasks = append(storedPlan.Tasks, authTasks...)
	storedPlan.Tasks = append(storedPlan.Tasks, functionTasks...)
	storedPlan.ModuleVersions = map[string]string{"web-route-discovery": "0.1.0", "authenticated-web-observation": "0.1.0", "authenticated-function-access": "0.2.0"}
	encodeStored := func(result scanner.TaskResult) storage.StoredScanTask {
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return storage.StoredScanTask{TaskRecord: storage.TaskRecord{ID: result.TaskID, ModuleID: result.ModuleID, Status: string(result.Status), ResultJSON: encoded}}
	}
	storedResults := []storage.StoredScanTask{encodeStored(httpResult), encodeStored(routeResult)}
	for _, task := range authTasks {
		storedResults = append(storedResults, encodeStored(results[task.ID]))
	}
	legacyStoredPlan := storedPlan
	legacyStoredPlan.Tasks = append([]scanner.Task(nil), storedPlan.Tasks...)
	legacyStoredPlan.ModuleVersions = map[string]string{"web-route-discovery": "0.1.0", "authenticated-web-observation": "0.1.0", "authenticated-function-access": "0.1.0"}
	for index := range legacyStoredPlan.Tasks {
		if legacyStoredPlan.Tasks[index].ModuleID == "authenticated-function-access" {
			legacyStoredPlan.Tasks[index].ModuleVersion = "0.1.0"
			legacyStoredPlan.Tasks[index].AuthFunctionProbes[0].RouteEvidenceSource = ""
		}
	}
	legacyRestored, _, legacyErr := restoreAdaptiveWebTasks(savedAuthorizationPlan, legacyStoredPlan, storedResults, savedScope)
	if legacyErr != nil {
		t.Fatalf("restoreAdaptiveWebTasks() legacy function task: %v", legacyErr)
	}
	foundLegacyFunction := false
	for _, task := range legacyRestored {
		if task.ModuleID == "authenticated-function-access" && task.AuthFunctionProbes[0].RouteEvidenceSource == "openapi" {
			foundLegacyFunction = true
			break
		}
	}
	if !foundLegacyFunction {
		t.Fatalf("legacy BFLA task did not recover route evidence source: %#v", legacyRestored)
	}
	currentScope := savedScope
	currentScope.Policy.AuthenticatedAudit = false
	restored, _, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, storedPlan, storedResults, currentScope)
	if err != nil {
		t.Fatalf("restoreAdaptiveWebTasks(): %v", err)
	}
	var foundFunction bool
	for _, task := range restored {
		if task.ModuleID != "authenticated-function-access" {
			continue
		}
		foundFunction = true
		if task.InitialStatus != report.ExecutionDeniedScope || len(task.AuthFunctionProbes) != 1 || task.AuthFunctionProbes[0].Path != "/api/admin/reports" {
			t.Fatalf("function-access task was not rebuilt and reauthorized: %#v", task)
		}
	}
	if !foundFunction {
		t.Fatalf("function-access task was not rebuilt from exact route evidence: %#v", restored)
	}

	tampered := storedPlan
	tampered.Tasks = append([]scanner.Task(nil), storedPlan.Tasks...)
	for index := range tampered.Tasks {
		if tampered.Tasks[index].ModuleID == "authenticated-function-access" {
			tampered.Tasks[index].AuthFunctionProbes[0].Path = "/api/admin/other"
			break
		}
	}
	if _, _, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, tampered, storedResults, savedScope); err == nil {
		t.Fatal("resume accepted a function-access task that differed from exact route/role evidence")
	}
}

func TestRestoreAdaptiveWebTasksRebuildsPOSTMarkerWithoutCarryingConsent(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	savedScope := scope.Scope{
		Engagement: scope.Engagement{Name: "POST resume fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, AllowPost: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET", "POST"}, AllowedCategories: []string{"http"}},
	}
	httpTask := scanner.Task{ID: "post-resume-http", ModuleID: "http-analysis", ProfileID: "blackbox-full", Target: parsed[0], Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: time.Minute, AuthorizedScope: savedScope}
	httpResult := scanner.TaskResult{TaskID: httpTask.ID, ModuleID: httpTask.ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "web-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 200}}}}
	savedAuthorizationPlan := scanner.Plan{ProfileID: "blackbox-full", PostConsentGranted: false, Tasks: []scanner.Task{httpTask}}
	routeTasks := buildAdaptiveWebRouteTasks(savedAuthorizationPlan, map[string]scanner.TaskResult{httpTask.ID: httpResult})
	if len(routeTasks) != 1 {
		t.Fatalf("route tasks = %#v; want one", routeTasks)
	}
	routeResult := scanner.TaskResult{TaskID: routeTasks[0].ID, ModuleID: routeTasks[0].ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "feedback", Type: "web_form", Metadata: map[string]any{"method": "POST", "path": "/feedback", "fields": []map[string]any{{"name": "message", "type": "text"}}}}}}
	previousConsentPlan := scanner.Plan{ProfileID: "blackbox-full", PostConsentGranted: true, PostRouteApprovals: []string{"/feedback"}, Tasks: routeTasks}
	postTasks, warnings := buildAdaptiveWebValidationTasks(previousConsentPlan, map[string]scanner.TaskResult{routeTasks[0].ID: routeResult})
	if len(postTasks) != 1 || len(warnings) != 2 || !strings.Contains(strings.Join(warnings, " "), "no eligible safe GET parameters") || !strings.Contains(strings.Join(warnings, " "), "may remain as a test record") || postTasks[0].WebProbeTargets[0].Method != "POST" {
		t.Fatalf("saved POST plan tasks=%#v warnings=%#v; want one prior authorized marker task and explicit GET coverage note", postTasks, warnings)
	}
	storedPlan := savedAuthorizationPlan
	storedPlan.PostConsentGranted = true
	storedPlan.Tasks = append(append([]scanner.Task(nil), savedAuthorizationPlan.Tasks...), routeTasks...)
	storedPlan.Tasks = append(storedPlan.Tasks, postTasks...)
	storedPlan.ModuleVersions = map[string]string{"web-route-discovery": "0.1.0", "web-parameter-validation": "0.1.0"}
	encodeStored := func(result scanner.TaskResult) storage.StoredScanTask {
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return storage.StoredScanTask{TaskRecord: storage.TaskRecord{ID: result.TaskID, ModuleID: result.ModuleID, Status: string(result.Status), ResultJSON: encoded}}
	}
	restored, restoredWarnings, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, storedPlan, []storage.StoredScanTask{encodeStored(httpResult), encodeStored(routeResult)}, savedScope)
	if err != nil {
		t.Fatalf("restoreAdaptiveWebTasks(): %v", err)
	}
	if len(restored) != 2 || len(restoredWarnings) != 2 || !strings.Contains(strings.Join(restoredWarnings, " "), "no eligible safe GET parameters") || !strings.Contains(strings.Join(restoredWarnings, " "), "fresh --allow-post") {
		t.Fatalf("restored tasks=%#v warnings=%#v; want route and saved marker tasks plus explicit GET coverage note", restored, restoredWarnings)
	}
	var foundMarker bool
	for _, task := range restored {
		for _, candidate := range task.WebProbeTargets {
			if candidate.Method == "POST" {
				foundMarker = true
				if task.PostConsent || task.InitialStatus != report.ExecutionDeniedScope || !candidate.MarkerAllowed {
					t.Fatalf("resume carried saved POST consent into the current run: %#v candidate=%#v", task, candidate)
				}
			}
		}
	}
	if !foundMarker {
		t.Fatalf("saved POST marker task was not rebuilt: %#v", restored)
	}
}

func TestRestoreAdaptiveWebTasksRebuildsLegacyNonBlackboxWork(t *testing.T) {
	parsed, err := target.Parse("https://app.example.test")
	if err != nil {
		t.Fatal(err)
	}
	savedScope := scope.Scope{
		Engagement: scope.Engagement{Name: "legacy saved fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 1, AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "GET"}, AllowedCategories: []string{"http"}},
	}
	httpTask := scanner.Task{ID: "legacy-http-source", ModuleID: "http-analysis", ProfileID: "web-application", Target: parsed[0], Port: 443, Action: scope.ActionActive, Method: "HEAD", Category: "http", Rate: 1, Concurrency: 1, HostsRequested: 1, Timeout: 10 * time.Second, AuthorizedScope: savedScope}
	httpResult := scanner.TaskResult{TaskID: httpTask.ID, ModuleID: httpTask.ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "web-service", Type: "web_service", Address: "app.example.test:443", Metadata: map[string]any{"status_code": 200}}}}
	savedAuthorizationPlan := scanner.Plan{ProfileID: "web-application", Tasks: []scanner.Task{httpTask}}
	legacyRouteTasks := buildAdaptiveWebRouteTasks(scanner.Plan{ProfileID: "blackbox-full", Tasks: savedAuthorizationPlan.Tasks}, map[string]scanner.TaskResult{httpTask.ID: httpResult})
	if len(legacyRouteTasks) != 1 {
		t.Fatalf("fixture route tasks = %#v; want one pre-gate route task", legacyRouteTasks)
	}
	legacyRouteTasks[0].ProfileID = savedAuthorizationPlan.ProfileID
	routeResult := scanner.TaskResult{TaskID: legacyRouteTasks[0].ID, ModuleID: legacyRouteTasks[0].ModuleID, Target: httpTask.Target.Host, Port: httpTask.Port, Status: report.ExecutionCompleted, Assets: []report.Asset{{ID: "search", Type: "web_endpoint", Metadata: map[string]any{"method": "GET", "path": "/search", "query_parameters": []string{"q"}}}}}
	validationPlan := scanner.BuildWebParameterValidationPlan(legacyRouteTasks[0], []scanner.TaskResult{routeResult})
	if len(validationPlan.Tasks) != 1 {
		t.Fatalf("fixture validation tasks = %#v; want one", validationPlan.Tasks)
	}
	validationPlan.Tasks[0].ModuleVersion = "0.1.0"
	storedPlan := savedAuthorizationPlan
	storedPlan.Tasks = append(append([]scanner.Task(nil), savedAuthorizationPlan.Tasks...), legacyRouteTasks...)
	storedPlan.Tasks = append(storedPlan.Tasks, validationPlan.Tasks...)
	storedPlan.ModuleVersions = map[string]string{"web-route-discovery": "0.1.0", "web-parameter-validation": "0.1.0"}
	encodeStored := func(result scanner.TaskResult) storage.StoredScanTask {
		t.Helper()
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return storage.StoredScanTask{TaskRecord: storage.TaskRecord{ID: result.TaskID, ModuleID: result.ModuleID, Status: string(result.Status), ResultJSON: encoded}}
	}
	storedTasks := []storage.StoredScanTask{encodeStored(httpResult), encodeStored(routeResult)}
	currentScope := savedScope
	currentScope.Policy.AllowedMethods = []string{"HEAD"}
	restored, warnings, err := restoreAdaptiveWebTasks(savedAuthorizationPlan, storedPlan, storedTasks, currentScope)
	if err != nil {
		t.Fatalf("restoreAdaptiveWebTasks(): %v", err)
	}
	if len(restored) != 2 || len(warnings) != 0 {
		t.Fatalf("legacy restored tasks=%#v warnings=%#v; want route and validation tasks", restored, warnings)
	}
	for _, task := range restored {
		if task.InitialStatus != report.ExecutionDeniedScope || task.Method != "GET" {
			t.Errorf("legacy resumed request was not reauthorized against current scope: %#v", task)
		}
	}
}
