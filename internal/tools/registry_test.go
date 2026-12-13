package tools

import (
	"strings"
	"testing"
	"testing/fstest"
)

const validToolYAML = `tools:
  - id: sample-tool
    name: Sample Tool
    category: web
    description: A test-only catalog entry.
    executable: sample
    version_args: [--version]
    version_marker: Sample Tool
    supported_os: [linux]
    supported_arch: [amd64, arm64]
    presets: [core, full]
    profiles: [web]
    estimated_size_bytes: 1048576
    project_url: https://example.org/sample
    go_source:
      module: example.org/sample/cmd/sample
      version: v1.2.3
      minimum_go: "1.26.0"
`

func TestRegistryLoadsCatalog(t *testing.T) {
	registry, err := LoadFS(Builtins)
	if err != nil {
		t.Fatal(err)
	}
	if len(registry.List()) < 30 {
		t.Fatalf("catalog has only %d entries", len(registry.List()))
	}
	for _, id := range []string{"nmap", "httpx", "subfinder", "nuclei", "wireguard-tools", "postgres-client", "prowler", "kismet", "systemctl", "docker", "podman", "firewall-cmd"} {
		if _, ok := registry.Get(id); !ok {
			t.Errorf("catalog is missing %q", id)
		}
	}
}

func TestRegistryRejectsMalformedAndDuplicateTools(t *testing.T) {
	for name, source := range map[string]fstest.MapFS{
		"unknown field": {"one.yaml": {Data: []byte(strings.Replace(validToolYAML, "category: web", "unknown_field: true\ncategory: web", 1))}},
		"duplicate id": {
			"one.yaml": {Data: []byte(validToolYAML)},
			"two.yaml": {Data: []byte(validToolYAML)},
		},
		"invalid executable": {"one.yaml": {Data: []byte(strings.Replace(validToolYAML, "executable: sample", "executable: ../sample", 1))}},
		"invalid go source":  {"one.yaml": {Data: []byte(strings.Replace(validToolYAML, "version: v1.2.3", "version: latest", 1))}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFS(source); err == nil {
				t.Fatal("malformed catalog was accepted")
			}
		})
	}
}

func TestRegistryRejectsOversizedCatalog(t *testing.T) {
	largeCatalog := validToolYAML + "\n#" + strings.Repeat("x", maxCatalogFileBytes+64)
	source := fstest.MapFS{
		"tool.yaml": {Data: []byte(largeCatalog)},
	}
	if _, err := LoadFS(source); err == nil || !strings.Contains(err.Error(), "exceeds 1048576 bytes") {
		t.Fatalf("LoadFS() error = %v, want oversized-catalog rejection", err)
	}
}

func TestRegistryAllowsVersionParsingWithoutOutputMarker(t *testing.T) {
	yaml := strings.Replace(validToolYAML, "version_marker: Sample Tool", `version_marker: ""`, 1)
	yaml = strings.Replace(yaml, "    go_source:\n      module: example.org/sample/cmd/sample\n      version: v1.2.3\n      minimum_go: \"1.26.0\"\n", "", 1)
	registry, err := LoadFS(fstest.MapFS{"tool.yaml": {Data: []byte(yaml)}})
	if err != nil {
		t.Fatalf("LoadFS() with unmarked version output: %v", err)
	}
	if _, ok := registry.Get("sample-tool"); !ok {
		t.Fatal("sample tool missing after loading unmarked version check")
	}
}

func TestRegistrySelectsPresetAndProfile(t *testing.T) {
	registry, err := LoadFS(Builtins)
	if err != nil {
		t.Fatal(err)
	}
	core, err := registry.Select("core")
	if err != nil {
		t.Fatal(err)
	}
	if !hasTool(core, "httpx") || !hasTool(core, "subfinder") {
		t.Fatalf("core selection = %#v", ids(core))
	}
	web, err := registry.Select("web")
	if err != nil {
		t.Fatal(err)
	}
	if !hasTool(web, "httpx") || !hasTool(web, "nuclei") {
		t.Fatalf("web profile selection = %#v", ids(web))
	}
	if _, err := registry.Select("not-a-preset"); err == nil {
		t.Fatal("unknown selection was accepted")
	}
}

func TestToolCompatibilityChecksOSAndArchitecture(t *testing.T) {
	registry, err := LoadFS(fstest.MapFS{"tool.yaml": {Data: []byte(validToolYAML)}})
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Get("sample-tool")
	if !tool.Supports(Platform{OS: "linux", Arch: "amd64"}) {
		t.Fatal("supported Linux amd64 tool was rejected")
	}
	for _, platform := range []Platform{{OS: "windows", Arch: "amd64"}, {OS: "linux", Arch: "386"}} {
		if tool.Supports(platform) {
			t.Errorf("unsupported platform %#v was accepted", platform)
		}
	}
}

func ids(values []Tool) []string {
	result := make([]string, len(values))
	for index, value := range values {
		result[index] = value.ID
	}
	return result
}

func hasTool(values []Tool, id string) bool {
	for _, value := range values {
		if value.ID == id {
			return true
		}
	}
	return false
}
