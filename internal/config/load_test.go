package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadMissingDefaultUsesDefaults(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(%q): %v", "", err)
	}
	if cfg.Scanner.Concurrency != 3 || cfg.Dashboard.Bind != "127.0.0.1" {
		t.Fatalf("Load(%q) defaults = %+v", "", cfg)
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	path := writeConfig(t, "general:\n  language: ru\n  unknown_key: true\n")
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "unknown_key") {
		t.Fatalf("Load() error = %v, want unknown field error", err)
	}
}

func TestLoadRejectsInvalidConcurrency(t *testing.T) {
	path := writeConfig(t, "scanner:\n  concurrency: 0\n")
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("Load() error = %v, want concurrency validation error", err)
	}
}

func TestLoadRejectsOversizedConfig(t *testing.T) {
	path := writeConfig(t, strings.Repeat(" ", (1<<20)+1))
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "exceeds the maximum config size") {
		t.Fatalf("Load() error = %v, want maximum config size error", err)
	}
}

func TestLoadRejectsPublicDashboardBind(t *testing.T) {
	path := writeConfig(t, "dashboard:\n  bind: 0.0.0.0\n")
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "dashboard.bind") {
		t.Fatalf("Load() error = %v, want dashboard.bind validation error", err)
	}
}

func TestLoadRejectsUnsafeSafetyOverrides(t *testing.T) {
	path := writeConfig(t, "safety:\n  allow_dos: true\n")
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "allow_dos") {
		t.Fatalf("Load() error = %v, want allow_dos validation error", err)
	}
}

func TestLoadAcceptsExampleConfig(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join("..", "..", "configs", "config.example.yaml"))
	if err != nil {
		t.Fatalf("read example config: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load(example): %v", err)
	}
	if cfg.General.Language != "ru" || cfg.Reports.DefaultFormat != "markdown" {
		t.Fatalf("loaded example config = %+v", cfg)
	}
}

func writeConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}
