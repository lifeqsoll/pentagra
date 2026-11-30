package config

import (
	"path/filepath"
	"testing"
)

func TestDefaultConfigIsSafe(t *testing.T) {
	cfg := Default()
	if cfg.General.Language != "ru" || cfg.General.Color != true || !cfg.General.AutoDetect {
		t.Fatalf("unexpected general defaults: %+v", cfg.General)
	}
	if cfg.Scanner.Concurrency != 3 || cfg.Scanner.Rate != 5 || cfg.Scanner.Timeout.String() != "10s" {
		t.Fatalf("unexpected scanner defaults: %+v", cfg.Scanner)
	}
	if cfg.Dashboard.Bind != "127.0.0.1" || cfg.Dashboard.Port != 0 {
		t.Fatalf("dashboard is not local by default: %+v", cfg.Dashboard)
	}
	if cfg.Tools.AutoInstall {
		t.Fatal("tools.auto_install must default to false")
	}
	if !cfg.Safety.RequireScope || !cfg.Safety.RequireConfirmation || cfg.Safety.AllowExploitation || cfg.Safety.AllowDoS || cfg.Safety.AllowCredentialAttacks {
		t.Fatalf("unsafe safety defaults: %+v", cfg.Safety)
	}
}

func TestDefaultToolsDirectoryUsesProjectRoot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PENTA_ROOT", root)
	got := Default().Tools.ManagedDirectory
	want := filepath.Join(root, ".local", "share", "penta", "tools")
	if got != want {
		t.Fatalf("managed directory = %q, want %q", got, want)
	}
}
