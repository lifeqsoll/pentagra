package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

// Load reads a strict YAML file. An omitted path reads the standard user
// configuration file and returns conservative defaults if that file is absent.
func Load(path string) (Config, error) {
	useDefaultPath := path == ""
	if useDefaultPath {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return Config{}, fmt.Errorf("locate user config directory: %w", err)
		}
		path = filepath.Join(configDir, "penta", "config.yaml")
	}

	contents, err := os.ReadFile(path)
	if err != nil {
		if useDefaultPath && errors.Is(err, os.ErrNotExist) {
			cfg := Default()
			return cfg, cfg.Validate()
		}
		return Config{}, fmt.Errorf("read config %q: %w", path, err)
	}

	cfg := Default()
	decoder := yaml.NewDecoder(bytes.NewReader(contents))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode config %q: %w", path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Config{}, fmt.Errorf("decode config %q: multiple YAML documents are not supported", path)
		}
		return Config{}, fmt.Errorf("decode config %q: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("validate config %q: %w", path, err)
	}
	return cfg, nil
}
