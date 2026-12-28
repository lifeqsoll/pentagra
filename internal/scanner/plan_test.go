package scanner

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"penta/internal/modules"
	"penta/internal/profiles"
	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
	builtinmodules "penta/modules"
	builtinprofiles "penta/profiles"
)

func plannerRegistry(t *testing.T) *modules.Registry {
	t.Helper()
	const module = "version: 1.0.0\ndescription: test module\nstatus: %s\ndependencies: [%s]\napplicable_profiles: [%s]\nrequired_tools: []\npermissions: [%s]\nrisk_level: low\nactivity: %s\ntimeout: 2s\nrate_limit: 5\ninput_schema: {type: object}\noutput_schema: {type: object}\n"
	files := fstest.MapFS{
		"dns.yaml":         {Data: []byte("id: dns-inventory\n" + sprintfModule(module, "implemented", "", "web", "network:passive", "passive"))},
		"tls.yaml":         {Data: []byte("id: tls-audit\n" + sprintfModule(module, "implemented", "dns-inventory", "web", "network:connect", "active"))},
		"http.yaml":        {Data: []byte("id: http-analysis\n" + sprintfModule(module, "implemented", "tls-audit", "web", "network:connect", "active"))},
		"independent.yaml": {Data: []byte("id: independent-probe\n" + sprintfModule(module, "implemented", "", "web", "network:connect", "active"))},
		"planned.yaml":     {Data: []byte("id: planned-probe\n" + sprintfModule(module, "planned", "", "web", "network:connect", "active"))},
		"other.yaml":       {Data: []byte("id: other-profile\n" + sprintfModule(module, "implemented", "", "database", "network:connect", "active"))},
		"postgres.yaml":    {Data: []byte("id: postgres-inventory\n" + sprintfModule(module, "implemented", "", "postgresql", "network:connect, database:read-only", "active"))},
		"local.yaml":       {Data: []byte("id: linux-inventory\n" + sprintfModule(module, "implemented", "", "linux-vps", "filesystem:read, local:inventory", "passive") + "target_kinds: [local]\n")},
	}
	registry, err := modules.LoadFS(files)
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

func sprintfModule(template, status, dependencies, profiles, permission, activity string) string {
	return fmt.Sprintf(template, status, dependencies, profiles, permission, activity)
}

func plannerScope() scope.Scope {
	return scope.Scope{
		Engagement: scope.Engagement{Name: "planner test", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"example.org"}},
		Policy: scope.Policy{
			Passive: true, ActiveScanning: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 8,
			AllowedPorts: []int{80, 443}, AllowedMethods: []string{"HEAD", "TLS_HANDSHAKE", "NUCLEI_HTTP_SAFE"},
			AllowedCategories: []string{"dns", "http", "tls", "vulnerability"},
		},
	}
}

func parsedTargets(t *testing.T, raw ...string) []target.Target {
	t.Helper()
	var result []target.Target
	for _, item := range raw {
		parsed, err := target.Parse(item)
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, parsed...)
	}
	return result
}

func TestBuildPlanResolvesDependenciesAndCapsLimits(t *testing.T) {
	plan, err := BuildPlan("web", []string{"http-analysis"}, nil, "standard", parsedTargets(t, "https://example.org"), plannerScope(), plannerRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Tasks) != 3 || plan.Tasks[0].ModuleID != "dns-inventory" || plan.Tasks[1].ModuleID != "tls-audit" || plan.Tasks[2].ModuleID != "http-analysis" {
		t.Fatalf("dependency plan order = %#v", plan.Tasks)
	}
	if len(plan.ModuleVersions) != 3 || plan.ModuleVersions["dns-inventory"] != "1.0.0" || plan.Tasks[2].ModuleVersion != "1.0.0" {
		t.Fatalf("plan did not snapshot selected module versions: %#v / %#v", plan.ModuleVersions, plan.Tasks)
	}
	if plan.MaxRate != 4 || plan.MaxConcurrency != 2 || plan.Tasks[1].Rate != 4 || plan.Tasks[1].Concurrency != 2 {
		t.Fatalf("policy limits were not applied: %#v", plan)
	}
	if plan.ScopeRestrictions == nil || plan.ScopeRestrictions.MaxRate != 4 || plan.ScopeRestrictions.MaxConcurrency != 2 || plan.ScopeRestrictions.MaxHosts != 8 ||
		!plan.ScopeRestrictions.Passive || !plan.ScopeRestrictions.ActiveScanning || len(plan.ScopeRestrictions.AllowedPorts) != 2 ||
		len(plan.ScopeRestrictions.AllowedMethods) != 3 || len(plan.ScopeRestrictions.AllowedCategories) != 4 {
		t.Fatalf("plan omitted validated scope restrictions: %#v", plan.ScopeRestrictions)
	}
	if plan.Tasks[2].Preset != "standard" || len(plan.Tasks[2].Dependencies) != 1 || plan.Tasks[2].Dependencies[0] != plan.Tasks[1].ID {
		t.Fatalf("http task is missing preset or resolved dependency: %#v", plan.Tasks[2])
	}
	for _, task := range plan.Tasks {
		if len(task.Checks) != 1 || task.Checks[0].ID != task.ModuleID+"-task" || task.Checks[0].ModuleID != task.ModuleID || !task.Checks[0].Required || task.Checks[0].Status != report.CheckPending || task.Checks[0].ConfiguredBudgetMS != task.Timeout.Milliseconds() {
			t.Fatalf("task %s is missing its declared required check: %#v", task.ID, task.Checks)
		}
	}
}

func TestBuildPlanPreservesCanonicalEngagementName(t *testing.T) {
	for _, name := range []string{"PENTAGRA loopback test lab — аудит", strings.Repeat("é", 1024)} {
		t.Run(fmt.Sprintf("name-bytes-%d", len(name)), func(t *testing.T) {
			authorized := plannerScope()
			authorized.Engagement.Name = name
			plan, err := BuildPlan("web", []string{"dns-inventory"}, nil, "passive", parsedTargets(t, "example.org"), authorized, plannerRegistry(t))
			if err != nil {
				t.Fatalf("BuildPlan(): %v", err)
			}
			if plan.EngagementName != name {
				t.Fatalf("plan engagement = %q, want canonical name %q", plan.EngagementName, name)
			}
		})
	}
}

func TestTaskCarriesCurrentPostConsentWithoutSerializingIt(t *testing.T) {
	authorized := plannerScope()
	authorized.Policy.AllowPost = true
	authorized.Policy.AllowedMethods = append(authorized.Policy.AllowedMethods, "POST")
	task := Task{
		Target: target.Target{Kind: target.KindDomain, Host: "example.org"}, Port: 443,
		Action: scope.ActionActive, Category: "http", Method: "POST", Rate: 1, Concurrency: 1,
		HostsRequested: 1, AuthorizedScope: authorized,
	}
	if err := authorizeTask(authorized, task); err == nil || !strings.Contains(err.Error(), "confirmation") {
		t.Fatalf("POST task without current consent was authorized: %v", err)
	}

	postConsent := reflect.ValueOf(&task).Elem().FieldByName("PostConsent")
	if !postConsent.IsValid() || postConsent.Kind() != reflect.Bool || !postConsent.CanSet() {
		t.Fatal("Task must carry a transient PostConsent bool for the current run")
	}
	postConsent.SetBool(true)
	if err := authorizeTask(authorized, task); err != nil {
		t.Fatalf("confirmed scoped POST task was denied: %v", err)
	}

	encoded, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "post_consent") || strings.Contains(string(encoded), "PostConsent") {
		t.Fatalf("per-run POST consent leaked into persisted task data: %s", encoded)
	}
}

func TestAuthenticatedWebPermissionCannotDowngradeToOrdinaryActive(t *testing.T) {
	module := modules.Module{ID: "authenticated-web-observation", Permissions: []string{"network:connect", "network:authenticated"}}
	action, ok := actionForModule(module)
	if !ok || action != scope.ActionAuthenticated {
		t.Fatalf("actionForModule() = %q, %t; authenticated permission must take precedence", action, ok)
	}
	category, method := categoryAndMethod(module)
	if category != "http" || method != "GET" {
		t.Fatalf("categoryAndMethod() = %q/%q; authenticated web observations must be scoped HTTP GET", category, method)
	}
}

func TestAuthenticatedWebObservationRequiresExplicitAuthenticatedScope(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	unauthorized := plannerScope()
	unauthorized.Policy.AllowedMethods = append(unauthorized.Policy.AllowedMethods, "GET")
	plan, err := BuildPlan("blackbox-full", []string{"authenticated-web-observation"}, nil, "standard", parsedTargets(t, "https://example.org"), unauthorized, registry)
	if err != nil {
		t.Fatalf("BuildPlan() without auth grant: %v", err)
	}
	if len(plan.Tasks) != 1 || plan.Tasks[0].Action != scope.ActionAuthenticated || plan.Tasks[0].InitialStatus != report.ExecutionDeniedScope {
		t.Fatalf("ordinary active scope authorized authenticated observation: %#v", plan.Tasks)
	}

	authorized := plannerScope()
	authorized.Policy.AllowedMethods = append(authorized.Policy.AllowedMethods, "GET")
	authorized.Policy.AuthenticatedAudit = true
	plan, err = BuildPlan("blackbox-full", []string{"authenticated-web-observation"}, nil, "standard", parsedTargets(t, "https://example.org"), authorized, registry)
	if err != nil {
		t.Fatalf("BuildPlan() with explicit auth grant: %v", err)
	}
	if len(plan.Tasks) != 1 || plan.Tasks[0].Action != scope.ActionAuthenticated || plan.Tasks[0].InitialStatus != "" {
		t.Fatalf("explicit authenticated scope was not accepted: %#v", plan.Tasks)
	}
}

func TestBuildPlanRejectsTaskExpansionBeyondBound(t *testing.T) {
	authorized := plannerScope()
	authorized.Policy.AllowedPorts = []int{1}
	requestedPorts := make([]int, 65535)
	for index := range requestedPorts {
		requestedPorts[index] = index + 1
	}
	_, err := BuildPlanWithPorts("web", []string{"independent-probe"}, nil, "standard", parsedTargets(t, "example.org"), authorized, plannerRegistry(t), requestedPorts)
	if err == nil || !strings.Contains(err.Error(), "task limit") {
		t.Fatalf("BuildPlan() error = %v, want bounded plan task limit", err)
	}
}

func TestBuildPlanCarriesNormalizedScopeExclusions(t *testing.T) {
	authorized := plannerScope()
	authorized.Exclusions = scope.Exclusions{
		Domains: []string{"blocked.example.org"}, IPs: []string{"192.0.2.9"},
		CIDRs: []string{"192.0.2.0/24"}, Ports: []int{8080, 80},
	}
	plan, err := BuildPlan("web", []string{"dns-inventory"}, nil, "passive", parsedTargets(t, "example.org"), authorized, plannerRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cidr:192.0.2.0/24", "domain:blocked.example.org", "ip:192.0.2.9", "port:80", "port:8080"}
	if !reflect.DeepEqual(plan.ScopeExclusions, want) {
		t.Fatalf("plan exclusions = %v, want %v", plan.ScopeExclusions, want)
	}
}

func TestBuiltinNetworkAuditsDoNotCreateUnnecessaryDependencies(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	for _, moduleID := range []string{"tls-audit", "http-analysis", "web-template-audit", "postgres-inventory", "panel-fingerprint"} {
		module, ok := registry.Get(moduleID)
		if !ok {
			t.Fatalf("module %q is missing", moduleID)
		}
		if len(module.Dependencies) != 0 {
			t.Errorf("module %q dependencies = %v, want none because its adapter collects its own required inputs", moduleID, module.Dependencies)
		}
	}

	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "direct IP web audit", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"192.0.2.10"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 4, MaxConcurrency: 3, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "TLS_HANDSHAKE", "NUCLEI_HTTP_SAFE"},
			AllowedCategories: []string{"http", "tls", "vulnerability"},
		},
	}
	plan, err := BuildPlanWithPorts("https-landing", []string{"tls-audit", "http-analysis", "web-template-audit"}, nil, "standard", parsedTargets(t, "192.0.2.10"), authorized, registry, []int{443})
	if err != nil {
		t.Fatalf("BuildPlanWithPorts(): %v", err)
	}
	if len(plan.Tasks) != 3 {
		t.Fatalf("direct-IP HTTPS plan has %d tasks, want 3: %#v", len(plan.Tasks), plan.Tasks)
	}
	for _, task := range plan.Tasks {
		if len(task.Dependencies) != 0 {
			t.Errorf("direct-IP task %q is gated by unrelated task IDs %v", task.ModuleID, task.Dependencies)
		}
	}
}

func TestBuildPlanIncludesProfileIDInEveryTask(t *testing.T) {
	plan, err := BuildPlan("web", []string{"http-analysis"}, nil, "standard", parsedTargets(t, "https://example.org"), plannerScope(), plannerRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range plan.Tasks {
		encoded, err := json.Marshal(task)
		if err != nil {
			t.Fatalf("marshal task %q: %v", task.ModuleID, err)
		}
		var fields map[string]any
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatalf("unmarshal task %q: %v", task.ModuleID, err)
		}
		if fields["profile_id"] != "web" {
			t.Errorf("task %q profile_id = %v, want web", task.ModuleID, fields["profile_id"])
		}
	}
}

func TestBuildPlanSelectsProxyVPNModulesByTargetKind(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "mixed proxy-vpn targets", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"example.org"}, IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{
			Passive: true, ActiveScanning: true, MaxRate: 2, MaxConcurrency: 2, MaxHosts: 2,
			AllowedPorts: []int{80, 443}, AllowedMethods: []string{"HEAD"},
			AllowedCategories: []string{"http", "local_inventory"},
		},
	}
	plan, err := BuildPlan("proxy-vpn", nil, nil, "standard", parsedTargets(t, "example.org", "local"), authorized, registry)
	if err != nil {
		t.Fatalf("BuildPlan(): %v", err)
	}
	seenLocal, seenNetwork := false, false
	networkModules := map[string]bool{
		"dns-inventory":     true,
		"tls-audit":         true,
		"http-analysis":     true,
		"panel-fingerprint": true,
	}
	for _, task := range plan.Tasks {
		if task.Target.Kind == target.KindLocal {
			seenLocal = true
			if task.ModuleID == "panel-fingerprint" {
				t.Errorf("network panel module was planned for local target: %#v", task)
			}
		} else {
			seenNetwork = true
			if !networkModules[task.ModuleID] {
				t.Errorf("local module %q was planned for network target", task.ModuleID)
			}
		}
	}
	if !seenLocal || !seenNetwork {
		t.Fatalf("mixed plan missing local or network tasks: %#v", plan.Tasks)
	}
}

func TestBuildPlanRejectsExplicitModuleForWrongTargetKind(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "target-kind check", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"example.org"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedCategories: []string{"local_inventory"}},
	}
	if _, err := BuildPlan("proxy-vpn", []string{"core-inventory"}, nil, "standard", parsedTargets(t, "example.org"), authorized, registry); err == nil || !strings.Contains(err.Error(), "target kind") {
		t.Fatalf("BuildPlan() incompatible module error = %v, want target kind error", err)
	}
}

func TestBuildPlanRejectsDependencyWithoutMatchingTargetKind(t *testing.T) {
	const template = "version: 1.0.0\ndescription: test module\nstatus: implemented\ndependencies: [%s]\napplicable_profiles: [linux-vps]\nrequired_tools: []\npermissions: [%s]\nrisk_level: low\nactivity: passive\ntimeout: 2s\nrate_limit: 1\ninput_schema: {type: object}\noutput_schema: {type: object}\n"
	registry, err := modules.LoadFS(fstest.MapFS{
		"dependency.yaml": {Data: []byte("id: network-dependency\n" + fmt.Sprintf(template, "", "network:passive") + "target_kinds: [network]\n")},
		"local.yaml":      {Data: []byte("id: local-root\n" + fmt.Sprintf(template, "network-dependency", "local:inventory") + "target_kinds: [local]\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "dependency target kind", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy:     scope.Policy{ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1, AllowedCategories: []string{"local_inventory"}},
	}
	if _, err := BuildPlan("linux-vps", []string{"local-root"}, nil, "standard", parsedTargets(t, "local"), authorized, registry); err == nil || !strings.Contains(err.Error(), "dependency") {
		t.Fatalf("BuildPlan() incompatible dependency error = %v, want dependency target kind error", err)
	}
}

func TestBuildPlanWithPortsRestrictsTasksAndStillAppliesScope(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := BuildPlanWithPorts("https-landing", []string{"http-analysis"}, nil, "standard", parsedTargets(t, "https://example.org"), plannerScope(), registry, []int{443, 8443})
	if err != nil {
		t.Fatal(err)
	}
	var active int
	for _, task := range selected.Tasks {
		if task.Action == scope.ActionActive {
			active++
			if task.Port != 443 && task.Port != 8443 {
				t.Errorf("active task port = %d, not explicitly selected", task.Port)
			}
			if task.Port == 8443 && task.InitialStatus != report.ExecutionDeniedScope {
				t.Errorf("out-of-scope selected port status = %q, want denied", task.InitialStatus)
			}
		}
	}
	if active == 0 {
		t.Fatal("port selection did not create active tasks")
	}
}

func TestBuildPlanWithPortsKeepsTaskIDsDistinctForSameHostEndpoints(t *testing.T) {
	plan, err := BuildPlanWithPorts("web", []string{"independent-probe"}, nil, "standard",
		parsedTargets(t, "192.0.2.10:80", "192.0.2.10:81"), plannerScope(), plannerRegistry(t), []int{443})
	if err != nil {
		t.Fatalf("BuildPlanWithPorts(): %v", err)
	}
	if len(plan.Tasks) != 2 {
		t.Fatalf("plan task count = %d, want 2", len(plan.Tasks))
	}
	if plan.Tasks[0].ID == plan.Tasks[1].ID {
		t.Fatalf("distinct endpoints share task ID %q: %#v", plan.Tasks[0].ID, plan.Tasks)
	}
}

func TestDNSZoneTransferIsOptInAndUsesOnlyTCP53(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "DNS AXFR planner", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"example.test", "ns.example.test"}, IPs: []string{"192.0.2.53"}},
		Policy: scope.Policy{Passive: true, ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 2,
			AllowedPorts: []int{53}, AllowedMethods: []string{"DNS_QUERY", "DNSSEC_CHECK", "DNS_AXFR"}, AllowedCategories: []string{"dns"}},
	}
	defaultPlan, err := BuildPlan("dns-server", nil, nil, "standard", parsedTargets(t, "ns.example.test"), authorized, registry)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range defaultPlan.Tasks {
		if task.ModuleID == "dns-zone-transfer" {
			t.Fatal("AXFR was included in the default DNS profile")
		}
	}
	selectedPlan, err := BuildPlanWithPorts("dns-server", []string{"dns-zone-transfer"}, nil, "standard", parsedTargets(t, "ns.example.test"), authorized, registry, []int{53})
	if err != nil {
		t.Fatal(err)
	}
	if len(selectedPlan.Tasks) != 1 || selectedPlan.Tasks[0].Port != 53 || selectedPlan.Tasks[0].Method != "DNS_AXFR" {
		t.Fatalf("explicit AXFR plan=%#v, want one TCP/53 DNS_AXFR task", selectedPlan.Tasks)
	}
	if _, err := BuildPlanWithPorts("dns-server", []string{"dns-zone-transfer"}, nil, "standard", parsedTargets(t, "ns.example.test"), authorized, registry, []int{443}); err == nil {
		t.Fatal("AXFR accepted a port selection without TCP/53")
	}
}

func TestMySQLProfilePlansOnlyExplicitAuthorizedPort(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "MySQL planner test", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{
			Passive: true, ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{3306}, AllowedMethods: []string{"DNS_QUERY", "MYSQL_CAPABILITY"},
			AllowedCategories: []string{"dns", "mysql"},
		},
	}
	plan, err := BuildPlan("mysql", nil, nil, "standard", parsedTargets(t, "127.0.0.1:3306"), authorized, registry)
	if err != nil {
		t.Fatalf("BuildPlan(mysql): %v", err)
	}
	var mysqlTask *Task
	for index := range plan.Tasks {
		if plan.Tasks[index].ModuleID == "mysql-capability" {
			mysqlTask = &plan.Tasks[index]
		}
	}
	if mysqlTask == nil || mysqlTask.Port != 3306 || mysqlTask.InitialStatus != "" {
		t.Fatalf("MySQL profile plan = %#v, want an authorized explicit-port capability check", plan.Tasks)
	}
	denied, err := BuildPlan("mysql", nil, nil, "standard", parsedTargets(t, "127.0.0.1:3307"), authorized, registry)
	if err != nil {
		t.Fatalf("BuildPlan(out-of-scope MySQL port): %v", err)
	}
	for _, task := range denied.Tasks {
		if task.ModuleID == "mysql-capability" && task.InitialStatus != report.ExecutionDeniedScope {
			t.Fatalf("out-of-scope MySQL port task = %#v, want explicit scope denial", task)
		}
	}
}

func TestMongoDBProfilePlansOnlyExplicitAuthorizedPort(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "MongoDB planner test", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{27017}, AllowedMethods: []string{"DNS_QUERY", "MONGODB_CAPABILITY"},
			AllowedCategories: []string{"dns", "mongodb"},
		},
	}
	plan, err := BuildPlan("mongodb", nil, nil, "standard", parsedTargets(t, "127.0.0.1:27017"), authorized, registry)
	if err != nil {
		t.Fatalf("BuildPlan(mongodb): %v", err)
	}
	var mongodbTask *Task
	for index := range plan.Tasks {
		if plan.Tasks[index].ModuleID == "mongodb-capability" {
			mongodbTask = &plan.Tasks[index]
		}
	}
	if mongodbTask == nil || mongodbTask.Port != 27017 || mongodbTask.InitialStatus != "" {
		t.Fatalf("MongoDB profile plan = %#v, want an authorized explicit-port capability check", plan.Tasks)
	}
	denied, err := BuildPlan("mongodb", nil, nil, "standard", parsedTargets(t, "127.0.0.1:27018"), authorized, registry)
	if err != nil {
		t.Fatalf("BuildPlan(out-of-scope MongoDB port): %v", err)
	}
	for _, task := range denied.Tasks {
		if task.ModuleID == "mongodb-capability" && task.InitialStatus != report.ExecutionDeniedScope {
			t.Fatalf("out-of-scope MongoDB task = %#v, want explicit scope denial", task)
		}
	}
}

func TestPhase6AdapterModulesHaveExplicitScopeCategoryAndMethod(t *testing.T) {
	for _, test := range []struct {
		id, category, method string
	}{
		{"passive-subdomain-discovery", "dns", "SUBDOMAIN_DISCOVERY"},
		{"web-template-audit", "vulnerability", "NUCLEI_HTTP_SAFE"},
		{"email-dns-audit", "email", "EMAIL_DNS"},
		{"mail-starttls-audit", "email", "MAIL_STARTTLS_METADATA"},
		{"mysql-capability", "mysql", "MYSQL_CAPABILITY"},
		{"mongodb-capability", "mongodb", "MONGODB_CAPABILITY"},
		{"search-api-audit", "search", "SEARCH_API_GET"},
		{"docker-api-audit", "docker_api", "DOCKER_API_GET"},
		{"kubernetes-api-audit", "kubernetes_api", "KUBERNETES_API_GET"},
	} {
		category, method := categoryAndMethod(modules.Module{ID: test.id})
		if category != test.category || method != test.method {
			t.Errorf("categoryAndMethod(%q) = %q, %q; want %q, %q", test.id, category, method, test.category, test.method)
		}
	}
}

func TestServiceAPIProfilesPlanOnlyTheirExplicitAuthorizedPort(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		profile, endpoint, category, method string
		port                                int
	}{
		{"search-api", "127.0.0.1:9200", "search", "SEARCH_API_GET", 9200},
		{"docker-api", "127.0.0.1:2375", "docker_api", "DOCKER_API_GET", 2375},
		{"kubernetes-api", "127.0.0.1:6443", "kubernetes_api", "KUBERNETES_API_GET", 6443},
	}
	for _, test := range tests {
		t.Run(test.profile, func(t *testing.T) {
			authorized := scope.Scope{
				Engagement: scope.Engagement{Name: "service API planner test", Authorized: true},
				Targets:    scope.Targets{IPs: []string{"127.0.0.1"}},
				Policy: scope.Policy{ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 8,
					AllowedPorts: []int{test.port}, AllowedMethods: []string{"DNS_QUERY", test.method},
					AllowedCategories: []string{"dns", test.category}},
			}
			plan, err := BuildPlan(test.profile, nil, nil, "standard", parsedTargets(t, test.endpoint), authorized, registry)
			if err != nil {
				t.Fatalf("BuildPlan(%s): %v", test.profile, err)
			}
			if len(plan.Tasks) != 1 || plan.Tasks[0].Port != test.port || plan.Tasks[0].Category != test.category || plan.Tasks[0].Method != test.method || plan.Tasks[0].InitialStatus != "" {
				t.Fatalf("%s plan task = %#v, want one authorized fixed API request", test.profile, plan.Tasks)
			}
			cidrPlan, err := BuildPlan(test.profile, nil, nil, "standard", parsedTargets(t, "192.0.2.0/30"), authorized, registry)
			if err != nil {
				t.Fatalf("BuildPlan(%s CIDR): %v", test.profile, err)
			}
			if len(cidrPlan.Tasks) != 1 || cidrPlan.Tasks[0].InitialStatus != report.ExecutionDeniedScope {
				t.Fatalf("%s CIDR task = %#v, want explicit scope denial", test.profile, cidrPlan.Tasks)
			}
		})
	}
}

func TestMailSecurityProfilePlansOnlyAuthorizedMailPorts(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	profilesRegistry, err := profiles.LoadFS(builtinprofiles.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := profilesRegistry.Get("mail-security"); !ok {
		t.Fatal("mail-security profile is not embedded")
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "mail plan test", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"mail.example.org"}},
		Policy: scope.Policy{
			Passive: true, ActiveScanning: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 1,
			AllowedPorts: []int{25, 443, 587}, AllowedMethods: []string{"DNS_QUERY", "EMAIL_DNS", "MAIL_STARTTLS_METADATA"},
			AllowedCategories: []string{"email"},
		},
	}
	plan, err := BuildPlan("mail-security", nil, nil, "standard", parsedTargets(t, "mail.example.org"), authorized, registry)
	if err != nil {
		t.Fatal(err)
	}
	var dnsTask bool
	var mailPorts []int
	for _, task := range plan.Tasks {
		switch task.ModuleID {
		case "email-dns-audit":
			dnsTask = task.Action == scope.ActionPassive && task.Port == 0 && task.InitialStatus == ""
		case "mail-starttls-audit":
			mailPorts = append(mailPorts, task.Port)
			if task.InitialStatus != "" {
				t.Errorf("in-scope standard mail port was denied: %#v", task)
			}
		}
	}
	if !dnsTask || !reflect.DeepEqual(mailPorts, []int{25, 587}) {
		t.Fatalf("mail security tasks: dns=%v ports=%v", dnsTask, mailPorts)
	}
}

func TestBuildPlanDistributesDiscoveredHostBudgetAcrossScopedDomains(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "passive discovery", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"example.org", "other.example.org"}},
		Policy:     scope.Policy{Passive: true, MaxRate: 5, MaxConcurrency: 2, MaxHosts: 4, AllowedCategories: []string{"dns"}},
	}
	plan, err := BuildPlan("passive-attack-surface", nil, nil, "passive", parsedTargets(t, "example.org", "other.example.org"), authorized, registry)
	if err != nil {
		t.Fatal(err)
	}
	var discoveryTasks []Task
	for _, task := range plan.Tasks {
		if task.ModuleID == "passive-subdomain-discovery" {
			discoveryTasks = append(discoveryTasks, task)
		}
	}
	if len(discoveryTasks) != 2 || discoveryTasks[0].MaxDiscoveredHosts != 1 || discoveryTasks[1].MaxDiscoveredHosts != 1 {
		t.Fatalf("discovery budget was not split across two domains: %#v", discoveryTasks)
	}
}

func TestBuildPostgreSQLPlanDistributesResolvedAddressBudgetAcrossDomains(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	domains := []string{"a.db.example.org", "b.db.example.org", "c.db.example.org"}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "PostgreSQL address budget", Authorized: true},
		Targets:    scope.Targets{Domains: domains},
		Policy: scope.Policy{
			Passive: true, ActiveScanning: true, AuthenticatedAudit: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 5,
			AllowedPorts: []int{5432}, AllowedMethods: []string{"DNS_QUERY", "PG_SSL_REQUEST", "PG_GSSENC_REQUEST", "PG_TLS_NEGOTIATION", "PG_STARTUP_PROBE", "PG_AUTH_READONLY"},
			AllowedCategories: []string{"dns", "postgresql"},
		},
	}
	plan, err := BuildPlan("postgresql", nil, nil, "standard", parsedTargets(t, domains...), authorized, registry)
	if err != nil {
		t.Fatal(err)
	}
	budgets := make(map[string]int)
	for _, task := range plan.Tasks {
		if task.ModuleID == "postgres-capability" || task.ModuleID == "postgres-inventory" {
			budgets[task.ModuleID+"|"+task.Target.Host] = task.MaxResolvedAddresses
		}
	}
	for _, moduleID := range []string{"postgres-capability", "postgres-inventory"} {
		for index, domain := range domains {
			want := 1
			if index < 2 {
				want = 2
			}
			if got := budgets[moduleID+"|"+domain]; got != want {
				t.Errorf("%s resolved address budget for %s = %d, want %d", moduleID, domain, got, want)
			}
		}
	}
}

func TestBuildProxyVPNPlanBudgetsPanelResolvedAddresses(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	domains := []string{"one.proxy.example.org", "two.proxy.example.org", "three.proxy.example.org"}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "Proxy/VPN address budget", Authorized: true},
		Targets:    scope.Targets{Domains: domains},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 1, MaxConcurrency: 1, MaxHosts: 5,
			AllowedPorts: []int{443}, AllowedMethods: []string{"HEAD", "TLS_HANDSHAKE"},
			AllowedCategories: []string{"dns", "http", "tls"},
		},
	}
	plan, err := BuildPlan("proxy-vpn", []string{"panel-fingerprint"}, nil, "standard", parsedTargets(t, domains...), authorized, registry)
	if err != nil {
		t.Fatal(err)
	}
	budgets := make(map[string]int)
	for _, task := range plan.Tasks {
		if task.ModuleID == "panel-fingerprint" {
			budgets[task.Target.Host] = task.MaxResolvedAddresses
		}
	}
	for index, domain := range domains {
		want := 1
		if index < 2 {
			want = 2
		}
		if got := budgets[domain]; got != want {
			t.Errorf("panel resolved address budget for %s = %d, want %d", domain, got, want)
		}
	}
}

func TestBuildPlanWorksWithBuiltInWebProfileModules(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan("https-landing", nil, nil, "standard", parsedTargets(t, "https://example.org"), plannerScope(), registry)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, task := range plan.Tasks {
		got = append(got, task.ModuleID)
	}
	if !reflect.DeepEqual(got, []string{"dns-inventory", "http-analysis", "tls-audit", "web-template-audit"}) {
		t.Fatalf("built-in web plan = %v", got)
	}
}

func TestWebRouteDiscoveryIsOptInUntilTheAdaptivePlannerSelectsIt(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	module, ok := registry.Get("web-route-discovery")
	if !ok || !module.OptIn {
		t.Fatalf("web-route-discovery module = %#v, found=%t; want implemented opt-in module", module, ok)
	}

	currentScope := scope.Scope{
		Engagement: scope.Engagement{Name: "route discovery plan fixture", Authorized: true},
		Targets:    scope.Targets{Domains: []string{"app.example.test"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 4, MaxConcurrency: 1, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"GET", "HEAD", "TLS_HANDSHAKE", "NUCLEI_HTTP_SAFE"},
			AllowedCategories: []string{"http", "tls", "dns", "vulnerability"},
		},
	}
	targets := parsedTargets(t, "https://app.example.test")
	defaultPlan, err := BuildPlanWithPorts("web-application", nil, nil, "standard", targets, currentScope, registry, []int{443})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range defaultPlan.Tasks {
		if task.ModuleID == "web-route-discovery" {
			t.Fatal("default web profile plan included route discovery before adaptive selection")
		}
	}

	explicitPlan, err := BuildPlanWithPorts("web-application", []string{"web-route-discovery"}, nil, "standard", targets, currentScope, registry, []int{443})
	if err != nil {
		t.Fatal(err)
	}
	if len(explicitPlan.Tasks) != 1 || explicitPlan.Tasks[0].ModuleID != "web-route-discovery" || explicitPlan.Tasks[0].Method != "GET" {
		t.Fatalf("explicit route discovery plan = %#v; want one scoped GET task", explicitPlan.Tasks)
	}
}

func TestBuildPlanCreatesExplicitlyScopedNmapTask(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	authorized := scope.Scope{
		Engagement: scope.Engagement{Name: "network service audit test", Authorized: true},
		Targets:    scope.Targets{IPs: []string{"192.0.2.10"}},
		Policy: scope.Policy{
			ActiveScanning: true, MaxRate: 4, MaxConcurrency: 2, MaxHosts: 1,
			AllowedPorts: []int{443}, AllowedMethods: []string{"NETWORK_SERVICE_AUDIT"},
			AllowedCategories: []string{"network"},
		},
	}
	plan, err := BuildPlan("network-service-audit", nil, nil, "standard", parsedTargets(t, "192.0.2.10"), authorized, registry)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Tasks) != 1 || plan.Tasks[0].ModuleID != "network-service-audit" || plan.Tasks[0].InitialStatus != "" || plan.Tasks[0].Port != 443 {
		t.Fatalf("scoped Nmap task = %#v", plan.Tasks)
	}
}

func TestBuildPlanAppliesIncludeExcludeAndPreset(t *testing.T) {
	t.Run("exclude", func(t *testing.T) {
		plan, err := BuildPlan("web", nil, []string{"independent-probe"}, "standard", parsedTargets(t, "https://example.org"), plannerScope(), plannerRegistry(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range plan.Tasks {
			if task.ModuleID == "independent-probe" {
				t.Fatal("explicitly excluded module remained runnable")
			}
		}
	})
	t.Run("passive", func(t *testing.T) {
		plan, err := BuildPlan("web", nil, nil, "passive", parsedTargets(t, "https://example.org"), plannerScope(), plannerRegistry(t))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Tasks) != 1 || plan.Tasks[0].ModuleID != "dns-inventory" || plan.Tasks[0].Action != scope.ActionPassive {
			t.Fatalf("passive preset tasks = %#v", plan.Tasks)
		}
	})
	if _, err := BuildPlan("web", nil, nil, "invented", parsedTargets(t, "https://example.org"), plannerScope(), plannerRegistry(t)); err == nil {
		t.Fatal("unknown preset was accepted")
	}
}

func TestBuiltInWebPresetsSelectOnlyPassiveModulesOrTheSameActiveTaskSet(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	targets := parsedTargets(t, "https://example.org")
	passive, err := BuildPlan("https-landing", nil, nil, "passive", targets, plannerScope(), registry)
	if err != nil {
		t.Fatal(err)
	}
	standard, err := BuildPlan("https-landing", nil, nil, "standard", targets, plannerScope(), registry)
	if err != nil {
		t.Fatal(err)
	}
	deep, err := BuildPlan("https-landing", nil, nil, "deep", targets, plannerScope(), registry)
	if err != nil {
		t.Fatal(err)
	}
	passiveIDs, standardIDs, deepIDs := taskModuleIDs(passive), taskModuleIDs(standard), taskModuleIDs(deep)
	if !reflect.DeepEqual(passiveIDs, []string{"dns-inventory"}) {
		t.Fatalf("passive preset tasks = %v, want only passive DNS collection", passiveIDs)
	}
	if !reflect.DeepEqual(standardIDs, deepIDs) || len(deepIDs) <= len(passiveIDs) {
		t.Fatalf("standard/deep task modules = %v/%v, passive=%v", standardIDs, deepIDs, passiveIDs)
	}
}

func taskModuleIDs(plan Plan) []string {
	seen := make(map[string]struct{})
	ids := make([]string, 0)
	for _, task := range plan.Tasks {
		if _, exists := seen[task.ModuleID]; exists {
			continue
		}
		seen[task.ModuleID] = struct{}{}
		ids = append(ids, task.ModuleID)
	}
	sort.Strings(ids)
	return ids
}

func TestBuildPlanKeepsDependenciesBoundToFullEndpoint(t *testing.T) {
	authorized := plannerScope()
	authorized.Policy.AllowedPorts = append(authorized.Policy.AllowedPorts, 8443)
	targets := parsedTargets(t, "https://example.org:8443", "http://example.org:8443")
	plan, err := BuildPlan("web", []string{"http-analysis"}, nil, "standard", targets, authorized, plannerRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	tlsByEndpoint := make(map[string]string)
	for _, task := range plan.Tasks {
		if task.ModuleID == "tls-audit" {
			tlsByEndpoint[endpointKey(task.Target)] = task.ID
		}
	}
	for _, task := range plan.Tasks {
		if task.ModuleID != "http-analysis" {
			continue
		}
		if len(task.Dependencies) != 1 || task.Dependencies[0] != tlsByEndpoint[endpointKey(task.Target)] {
			t.Fatalf("HTTP task %s depends on another endpoint's TLS result: %#v", task.ID, task.Dependencies)
		}
	}
}

func TestBuildPlanRejectsInapplicableAndUnimplementedModules(t *testing.T) {
	for _, id := range []string{"other-profile", "planned-probe"} {
		t.Run(id, func(t *testing.T) {
			if _, err := BuildPlan("web", []string{id}, nil, "standard", parsedTargets(t, "https://example.org"), plannerScope(), plannerRegistry(t)); err == nil {
				t.Fatalf("BuildPlan accepted unsupported module %q", id)
			}
		})
	}
}

func TestBuildPlanRecordsScopeDenialAndEnforcesHostCount(t *testing.T) {
	t.Run("excluded target", func(t *testing.T) {
		authorized := plannerScope()
		authorized.Exclusions.Domains = []string{"example.org"}
		plan, err := BuildPlan("web", []string{"dns-inventory"}, nil, "standard", parsedTargets(t, "example.org"), authorized, plannerRegistry(t))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Tasks) != 1 || plan.Tasks[0].InitialStatus != report.ExecutionDeniedScope || plan.Tasks[0].InitialReason == "" {
			t.Fatalf("scope denial not recorded: %#v", plan.Tasks)
		}
	})
	t.Run("target count", func(t *testing.T) {
		authorized := plannerScope()
		authorized.Policy.MaxHosts = 1
		if _, err := BuildPlan("web", []string{"dns-inventory"}, nil, "standard", parsedTargets(t, "example.org", "www.example.org"), authorized, plannerRegistry(t)); err == nil {
			t.Fatal("BuildPlan exceeded max_hosts")
		}
	})
	t.Run("cidr estimate", func(t *testing.T) {
		authorized := plannerScope()
		authorized.Targets = scope.Targets{CIDRs: []string{"192.0.2.0/24"}}
		authorized.Policy.MaxHosts = 8
		if _, err := BuildPlan("web", []string{"dns-inventory"}, nil, "standard", parsedTargets(t, "192.0.2.0/24"), authorized, plannerRegistry(t)); err == nil {
			t.Fatal("BuildPlan did not enforce max_hosts for a CIDR")
		}
	})
	t.Run("malformed target kind", func(t *testing.T) {
		malformed := []target.Target{{Kind: target.KindDomain, Host: "local"}}
		if _, err := BuildPlan("web", []string{"dns-inventory"}, nil, "standard", malformed, plannerScope(), plannerRegistry(t)); err == nil {
			t.Fatal("BuildPlan accepted a target whose kind does not match its address")
		}
	})
}

func TestBuildPlanRejectsIPv4ZeroRouteOnNarrowIntArchitectures(t *testing.T) {
	authorized := plannerScope()
	authorized.Targets = scope.Targets{CIDRs: []string{"0.0.0.0/0"}}
	authorized.Policy.MaxHosts = 8
	targets := []string{"0.0.0.0/0"}
	for _, host := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4", "192.0.2.5", "192.0.2.6", "192.0.2.7", "192.0.2.8"} {
		targets = append(targets, host)
	}
	if _, err := BuildPlan("web", []string{"dns-inventory"}, nil, "standard", parsedTargets(t, targets...), authorized, plannerRegistry(t)); err == nil {
		t.Fatal("BuildPlan accepted a /0 route after its host count overflowed the platform int")
	}
}

func TestLinuxVPSLocalPlanIncludesContainerAuditModule(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	authorized := plannerScope()
	authorized.Targets = scope.Targets{IPs: []string{"127.0.0.1"}}
	authorized.Policy.AllowedCategories = []string{"local_inventory"}
	plan, err := BuildPlan("linux-vps", nil, nil, "standard", parsedTargets(t, "local"), authorized, registry)
	if err != nil {
		t.Fatalf("BuildPlan(): %v", err)
	}
	for _, moduleID := range []string{"container-inventory", "kubernetes-inventory"} {
		found := false
		for _, task := range plan.Tasks {
			if task.ModuleID != moduleID {
				continue
			}
			found = true
			if task.Target.Kind != target.KindLocal || task.Action != scope.ActionConfigRead || task.Category != "local_inventory" {
				t.Fatalf("%s task authorization = %#v", moduleID, task)
			}
		}
		if !found {
			t.Fatalf("linux-vps local plan omitted %s: %#v", moduleID, plan.Tasks)
		}
	}
}

func TestBuildPlanAuthorizesLocalInventoryAndAuthenticatedAuditActions(t *testing.T) {
	t.Run("local config read", func(t *testing.T) {
		authorized := plannerScope()
		authorized.Targets = scope.Targets{IPs: []string{"127.0.0.1"}}
		authorized.Policy.AllowedCategories = []string{"local_inventory"}
		plan, err := BuildPlan("linux-vps", []string{"linux-inventory"}, nil, "standard", parsedTargets(t, "local"), authorized, plannerRegistry(t))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Tasks) != 1 || plan.Tasks[0].InitialStatus != "" || plan.Tasks[0].Action != scope.ActionConfigRead || plan.Tasks[0].Category != "local_inventory" {
			t.Fatalf("local task was not authorized as a config read: %#v", plan.Tasks)
		}
	})
	t.Run("authenticated read only", func(t *testing.T) {
		authorized := plannerScope()
		authorized.Policy.AuthenticatedAudit = true
		authorized.Policy.AllowedPorts = []int{5432}
		authorized.Policy.AllowedMethods = []string{"PG_AUTH_READONLY"}
		authorized.Policy.AllowedCategories = []string{"postgresql"}
		plan, err := BuildPlan("postgresql", []string{"postgres-inventory"}, nil, "standard", parsedTargets(t, "example.org"), authorized, plannerRegistry(t))
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Tasks) != 1 || plan.Tasks[0].InitialStatus != "" || plan.Tasks[0].Action != scope.ActionAuthenticated {
			t.Fatalf("authenticated task was not authorized read-only: %#v", plan.Tasks)
		}
	})
}

func TestBuildPlanDistributesHTTPAndNmapResolvedAddressBudgets(t *testing.T) {
	registry, err := modules.LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	domains := []string{"a.example.test", "b.example.test"}
	cases := []struct {
		moduleID  string
		profileID string
		port      int
		method    string
		category  string
	}{
		{moduleID: "http-analysis", profileID: "web-application", port: 443, method: "HEAD", category: "http"},
		{moduleID: "network-service-audit", profileID: "network-service-audit", port: 443, method: "NETWORK_SERVICE_AUDIT", category: "network"},
	}
	for _, test := range cases {
		t.Run(test.moduleID, func(t *testing.T) {
			authorized := scope.Scope{
				Engagement: scope.Engagement{Name: "per-task resolved address budget", Authorized: true},
				Targets:    scope.Targets{Domains: domains},
				Policy: scope.Policy{
					ActiveScanning: true, MaxRate: 2, MaxConcurrency: 1, MaxHosts: 3,
					AllowedPorts: []int{test.port}, AllowedMethods: []string{test.method}, AllowedCategories: []string{test.category},
				},
			}
			plan, err := BuildPlanWithPorts(test.profileID, []string{test.moduleID}, nil, "standard", parsedTargets(t, domains...), authorized, registry, []int{test.port})
			if err != nil {
				t.Fatalf("BuildPlanWithPorts(): %v", err)
			}
			budgets := make(map[string]int)
			for _, task := range plan.Tasks {
				if task.ModuleID == test.moduleID {
					budgets[task.Target.Host] = task.MaxResolvedAddresses
				}
			}
			if len(budgets) != 2 || budgets[domains[0]] != 2 || budgets[domains[1]] != 1 {
				t.Fatalf("resolved address budgets = %#v, want %s:2 and %s:1", budgets, domains[0], domains[1])
			}
		})
	}
}
