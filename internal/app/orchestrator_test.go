package app

import (
	"path/filepath"
	"testing"

	"penta/internal/scanner/adapters/nuclei"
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
