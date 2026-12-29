package modules

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	builtinmodules "penta/modules"
)

func TestModuleResolveOrdersDependencies(t *testing.T) {
	files := fstest.MapFS{
		"dns.yaml":  {Data: []byte(moduleYAML("dns-inventory", "passive", "", "low"))},
		"tls.yaml":  {Data: []byte(moduleYAML("tls-audit", "active", "dns-inventory", "low"))},
		"http.yaml": {Data: []byte(moduleYAML("http-analysis", "active", "tls-audit", "medium"))},
	}
	registry, err := LoadFS(files)
	if err != nil {
		t.Fatalf("LoadFS() error = %v", err)
	}
	resolved, err := registry.Resolve([]string{"http-analysis"})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	var got []string
	for _, module := range resolved {
		got = append(got, module.ID)
	}
	want := []string{"dns-inventory", "tls-audit", "http-analysis"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Resolve() IDs = %v, want %v", got, want)
	}
}

func TestModuleResolveRejectsMissingDependency(t *testing.T) {
	files := fstest.MapFS{"tls.yaml": {Data: []byte(moduleYAML("tls-audit", "active", "missing-module", "low"))}}
	registry, err := LoadFS(files)
	if err != nil {
		t.Fatalf("LoadFS() error = %v", err)
	}
	if _, err := registry.Resolve([]string{"tls-audit"}); err == nil {
		t.Fatal("Resolve() accepted a missing dependency")
	}
}

func TestModuleResolveRejectsCycle(t *testing.T) {
	files := fstest.MapFS{
		"a.yaml": {Data: []byte(moduleYAML("module-a", "active", "module-b", "low"))},
		"b.yaml": {Data: []byte(moduleYAML("module-b", "active", "module-a", "low"))},
	}
	registry, err := LoadFS(files)
	if err != nil {
		t.Fatalf("LoadFS() error = %v", err)
	}
	if _, err := registry.Resolve([]string{"module-a"}); err == nil {
		t.Fatal("Resolve() accepted a dependency cycle")
	}
}

func TestModuleTargetKindsAreValidated(t *testing.T) {
	valid := moduleYAML("local-probe", "passive", "", "low") + "target_kinds: [local]\n"
	registry, err := LoadFS(fstest.MapFS{"local.yaml": {Data: []byte(valid)}})
	if err != nil {
		t.Fatalf("LoadFS() rejected supported target_kinds: %v", err)
	}
	if _, ok := registry.Get("local-probe"); !ok {
		t.Fatal("local-probe was not registered")
	}
	invalid := strings.Replace(valid, "target_kinds: [local]", "target_kinds: [remote]", 1)
	if _, err := LoadFS(fstest.MapFS{"local.yaml": {Data: []byte(invalid)}}); err == nil || !strings.Contains(err.Error(), "target_kinds") {
		t.Fatalf("LoadFS() invalid target kind error = %v, want target_kinds validation error", err)
	}
}

func TestModuleRegistryRejectsOversizedFile(t *testing.T) {
	data := moduleYAML("bounded-module", "passive", "", "low") + "\n#" + strings.Repeat("x", 1<<20)
	files := fstest.MapFS{"module.yaml": {Data: []byte(data)}}
	if _, err := LoadFS(files); err == nil || !strings.Contains(err.Error(), "exceeds 1048576 bytes") {
		t.Fatalf("LoadFS() error = %v, want oversized-module rejection", err)
	}
}

func TestBuiltInModuleMetadataLoadsAndResolves(t *testing.T) {
	registry, err := LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatalf("LoadFS(builtins) error = %v", err)
	}
	resolved, err := registry.Resolve([]string{"http-analysis"})
	if err != nil {
		t.Fatalf("Resolve(builtins) error = %v", err)
	}
	var ids []string
	for _, module := range resolved {
		ids = append(ids, module.ID)
		if module.Status != StatusImplemented {
			t.Errorf("built-in module %q status = %q, want implemented", module.ID, module.Status)
		}
	}
	want := []string{"http-analysis"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("Resolve(builtins) IDs = %v, want %v", ids, want)
	}
}

func TestHTTPAnalysisBudgetCoversItsBoundedCheckSequence(t *testing.T) {
	registry, err := LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	module, ok := registry.Get("http-analysis")
	if !ok {
		t.Fatal("http-analysis module is missing")
	}
	if timeout := time.Duration(module.Timeout); timeout < 60*time.Second {
		t.Fatalf("http-analysis timeout = %s, want at least 60s for bounded HEAD, OPTIONS, and diagnostic GET checks at the module rate", timeout)
	}
}

func TestHistoricalBuiltInModuleIDsRemainAvailable(t *testing.T) {
	registry, err := LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatalf("LoadFS(builtins) error = %v", err)
	}
	legacyIDs := []string{
		"container-inventory", "core-inventory", "dns-inventory", "dns-zone-transfer", "dnssec-audit",
		"docker-api-audit", "email-dns-audit", "http-analysis", "kubernetes-api-audit", "kubernetes-inventory",
		"linux-inventory", "mail-starttls-audit", "mongodb-capability", "mysql-capability", "network-inventory",
		"network-service-audit", "panel-fingerprint", "passive-subdomain-discovery", "postgres-capability",
		"postgres-inventory", "proxy-inventory", "search-api-audit", "tls-audit", "vpn-inventory", "web-template-audit",
	}
	for _, id := range legacyIDs {
		if _, ok := registry.Get(id); !ok {
			t.Errorf("historical module ID %q is no longer available", id)
		}
	}
}

func TestLocalAndDatabaseModulesAreCatalogued(t *testing.T) {
	registry, err := LoadFS(builtinmodules.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus := map[string]Status{
		"linux-inventory": StatusImplemented, "container-inventory": StatusImplemented, "kubernetes-inventory": StatusImplemented, "network-inventory": StatusImplemented,
		"postgres-capability": StatusImplemented, "postgres-inventory": StatusImplemented, "vpn-inventory": StatusImplemented,
		"mysql-capability": StatusImplemented, "mongodb-capability": StatusImplemented,
		"search-api-audit": StatusImplemented, "docker-api-audit": StatusImplemented, "kubernetes-api-audit": StatusImplemented,
		"proxy-inventory": StatusImplemented, "authenticated-function-access": StatusImplemented,
	}
	for id, status := range wantStatus {
		module, ok := registry.Get(id)
		if !ok {
			t.Errorf("module %q is missing", id)
			continue
		}
		if module.Status != status {
			t.Errorf("module %q status = %q, want %q", id, module.Status, status)
		}
	}
}

func moduleYAML(id, activity, dependency, risk string) string {
	deps := "[]"
	if dependency != "" {
		deps = "[" + dependency + "]"
	}
	return "id: " + id + "\nversion: 0.1.0\ndescription: Example module.\nstatus: metadata_only\ndependencies: " + deps + "\napplicable_profiles: [https-landing]\nrequired_tools: []\npermissions: [network:passive]\nrisk_level: " + risk + "\nactivity: " + activity + "\ntimeout: 10s\nrate_limit: 5\ninput_schema: {type: object}\noutput_schema: {type: object}\n"
}
