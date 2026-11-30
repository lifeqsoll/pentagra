package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Duration is a time.Duration encoded as a human-readable YAML value such as 10s.
type Duration time.Duration

func (d *Duration) UnmarshalText(text []byte) error {
	parsed, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", string(text), err)
	}
	*d = Duration(parsed)
	return nil
}

func (d Duration) String() string { return time.Duration(d).String() }

func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

type Config struct {
	General   General   `yaml:"general"`
	Scanner   Scanner   `yaml:"scanner"`
	Tools     Tools     `yaml:"tools"`
	Dashboard Dashboard `yaml:"dashboard"`
	Graph     Graph     `yaml:"graph"`
	Reports   Reports   `yaml:"reports"`
	Safety    Safety    `yaml:"safety"`
}

type General struct {
	Language   string `yaml:"language"`
	Color      bool   `yaml:"color"`
	AutoDetect bool   `yaml:"auto_detect"`
}

type Scanner struct {
	Concurrency int      `yaml:"concurrency"`
	Rate        int      `yaml:"rate"`
	Timeout     Duration `yaml:"timeout"`
}

type Tools struct {
	AutoInstall      bool   `yaml:"auto_install"`
	ManagedDirectory string `yaml:"managed_directory"`
}

type Dashboard struct {
	Enabled bool   `yaml:"enabled"`
	Bind    string `yaml:"bind"`
	Port    int    `yaml:"port"`
}

type Graph struct {
	Enabled           bool `yaml:"enabled"`
	AutoSave          bool `yaml:"autosave"`
	AutoRelationships bool `yaml:"auto_relationships"`
}

type Reports struct {
	DefaultFormat string `yaml:"default_format"`
}

type Safety struct {
	RequireScope           bool `yaml:"require_scope"`
	RequireConfirmation    bool `yaml:"require_confirmation"`
	AllowExploitation      bool `yaml:"allow_exploitation"`
	AllowDoS               bool `yaml:"allow_dos"`
	AllowCredentialAttacks bool `yaml:"allow_credential_attacks"`
}

// Default returns the conservative configuration used when no user file exists.
func Default() Config {
	return Config{
		General: General{Language: "ru", Color: true, AutoDetect: true},
		Scanner: Scanner{Concurrency: 3, Rate: 5, Timeout: Duration(10 * time.Second)},
		Tools: Tools{
			AutoInstall:      false,
			ManagedDirectory: filepath.Join(projectRoot(), ".local", "share", "penta", "tools"),
		},
		Dashboard: Dashboard{Enabled: true, Bind: "127.0.0.1", Port: 0},
		Graph:     Graph{Enabled: true, AutoSave: true, AutoRelationships: true},
		Reports:   Reports{DefaultFormat: "markdown"},
		Safety: Safety{
			RequireScope:           true,
			RequireConfirmation:    true,
			AllowExploitation:      false,
			AllowDoS:               false,
			AllowCredentialAttacks: false,
		},
	}
}

// Validate rejects invalid limits and any configuration that weakens mandatory
// safety controls. A dashboard may only bind to loopback in this release.
func (c Config) Validate() error {
	if c.General.Language != "ru" && c.General.Language != "en" {
		return fmt.Errorf("general.language must be ru or en")
	}
	if c.Scanner.Concurrency < 1 || c.Scanner.Concurrency > 64 {
		return fmt.Errorf("scanner.concurrency must be between 1 and 64")
	}
	if c.Scanner.Rate < 1 || c.Scanner.Rate > 1000 {
		return fmt.Errorf("scanner.rate must be between 1 and 1000")
	}
	if time.Duration(c.Scanner.Timeout) <= 0 || time.Duration(c.Scanner.Timeout) > 5*time.Minute {
		return fmt.Errorf("scanner.timeout must be greater than 0 and no more than 5m")
	}
	if c.Tools.ManagedDirectory == "" {
		return fmt.Errorf("tools.managed_directory must not be empty")
	}
	if c.Dashboard.Bind != "127.0.0.1" {
		return fmt.Errorf("dashboard.bind must be 127.0.0.1")
	}
	if c.Dashboard.Port < 0 || c.Dashboard.Port > 65535 {
		return fmt.Errorf("dashboard.port must be between 0 and 65535")
	}
	if !c.Safety.RequireScope {
		return fmt.Errorf("safety.require_scope must remain enabled")
	}
	if !c.Safety.RequireConfirmation {
		return fmt.Errorf("safety.require_confirmation must remain enabled")
	}
	if c.Safety.AllowExploitation {
		return fmt.Errorf("safety.allow_exploitation is unsupported and must remain false")
	}
	if c.Safety.AllowDoS {
		return fmt.Errorf("safety.allow_dos is unsupported and must remain false")
	}
	if c.Safety.AllowCredentialAttacks {
		return fmt.Errorf("safety.allow_credential_attacks is unsupported and must remain false")
	}
	switch c.Reports.DefaultFormat {
	case "markdown", "html", "json", "sarif":
	default:
		return fmt.Errorf("reports.default_format must be markdown, html, json, or sarif")
	}
	return nil
}

func projectRoot() string {
	if root := os.Getenv("PENTA_ROOT"); root != "" {
		if absolute, err := filepath.Abs(root); err == nil {
			return absolute
		}
		return filepath.Clean(root)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return cwd
		}
	}
}
