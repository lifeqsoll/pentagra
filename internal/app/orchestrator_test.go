package app

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"penta/internal/audit"
	"penta/internal/scanner"
	localadapter "penta/internal/scanner/adapters/local"
	"penta/internal/scanner/adapters/nuclei"
	"penta/internal/storage"
)

func TestBuildScanAdaptersUseWorkspaceAbsoluteNucleiTemplatePath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	workspace := t.TempDir()

	adapters, err := buildScanAdapters(scanDependencies{}, workspace)
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	adapter, ok := adapters["web-template-audit"].(nuclei.Adapter)
	if !ok {
		t.Fatalf("web-template-audit adapter has type %T", adapters["web-template-audit"])
	}
	want := filepath.Join(workspace, "templates", "nuclei-safe")
	if adapter.TemplateRoot != want {
		t.Fatalf("Nuclei template root = %q, want %q", adapter.TemplateRoot, want)
	}
}

func TestBuildScanAdaptersRegisterEveryLocalInventoryModule(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	adapters, err := buildScanAdapters(scanDependencies{}, t.TempDir())
	if err != nil {
		t.Fatalf("buildScanAdapters(): %v", err)
	}
	for _, id := range []string{"linux-inventory", "network-inventory", "proxy-inventory", "vpn-inventory", "core-inventory"} {
		adapter, ok := adapters[id].(localadapter.Adapter)
		if !ok {
			t.Errorf("%s adapter = %T, want local.Adapter", id, adapters[id])
			continue
		}
		if adapter.Collector == nil || adapter.ToolStatus == nil {
			t.Errorf("%s adapter dependencies were not registered: %#v", id, adapter)
		}
		if id == "linux-inventory" {
			collector, ok := adapter.Collector.(audit.LinuxCollector)
			if !ok {
				t.Fatalf("local collector has type %T, want audit.LinuxCollector", adapter.Collector)
			}
			if _, ok := collector.Commands.(localadapter.ManagedCommandRunner); !ok {
				t.Errorf("local command runner has type %T, want Tool Manager managed runner", collector.Commands)
			}
		}
	}
}

func TestOrchestratorRunsLocalModulesAgainstFakeReadOnlySources(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	scopePath := writeLocalPlannerScope(t, "127.0.0.1")
	var commandCalls []string
	collector := &recordingAuditLocalCollector{collector: audit.LinuxCollector{
		FS: fstest.MapFS{
			"etc/os-release":            {Data: []byte("ID=fixture\nNAME=Fixture Linux\n")},
			"proc/sys/kernel/osrelease": {Data: []byte("6.1-fixture\n")},
			"proc/net/tcp":              {Data: []byte("sl local_address rem_address st tx_queue\n0: 00000000:1F90 00000000:0000 0A 0:0\n")},
			"proc/net/tcp6":             {Data: []byte("sl local_address rem_address st tx_queue\n")},
			"proc/net/udp":              {Data: []byte("sl local_address rem_address st tx_queue\n")},
			"proc/net/udp6":             {Data: []byte("sl local_address rem_address st tx_queue\n")},
		},
		GOOS: "linux", GOARCH: "amd64",
		Interfaces: func() ([]audit.InterfaceInfo, error) {
			return []audit.InterfaceInfo{{Name: "lo", Addresses: []string{"127.0.0.1/8"}}}, nil
		},
		Commands: appLocalCommandFunc(func(_ context.Context, name string, _ []string) ([]byte, error) {
			commandCalls = append(commandCalls, name)
			return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
		}),
	}}
	local := localadapter.Adapter{Collector: collector}
	dependencies := scanDependencies{
		Adapters: func(string) (map[string]scanner.Adapter, error) {
			return map[string]scanner.Adapter{"linux-inventory": local, "network-inventory": local}, nil
		},
		OpenStore: storage.Open,
	}
	command := newScanCommandWithDependencies(audit.Runner{}, dependencies)
	var output strings.Builder
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"--profile", "linux-vps", "--local", "--scope", scopePath, "--ack-authorized", "--json"})
	if err := command.Execute(); err != nil {
		t.Fatalf("local orchestrator integration: %v; output=%s", err, output.String())
	}
	if len(collector.modules) != 2 || collector.modules[0] != "linux-inventory" || collector.modules[1] != "network-inventory" {
		t.Fatalf("collected module sequence = %#v", collector.modules)
	}
	if len(commandCalls) == 0 {
		t.Fatal("linux inventory did not query optional local command sources")
	}
	for _, name := range commandCalls {
		if strings.Contains(name, "/") {
			t.Errorf("local collector passed a binary path instead of a Tool Manager ID: %q", name)
		}
	}
	if !strings.Contains(output.String(), "source_statuses") || !strings.Contains(output.String(), "network-inventory") {
		t.Fatalf("local module evidence or executions missing: %s", output.String())
	}
}

type recordingAuditLocalCollector struct {
	collector audit.LinuxCollector
	modules   []string
}

func (collector *recordingAuditLocalCollector) CollectModule(ctx context.Context, moduleID string) (audit.LocalSnapshot, error) {
	collector.modules = append(collector.modules, moduleID)
	return collector.collector.CollectModule(ctx, moduleID)
}

type appLocalCommandFunc func(context.Context, string, []string) ([]byte, error)

func (runner appLocalCommandFunc) Run(ctx context.Context, name string, args []string) ([]byte, error) {
	return runner(ctx, name, args)
}
