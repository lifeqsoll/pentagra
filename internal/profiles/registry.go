package profiles

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"penta/internal/fsutil"

	"go.yaml.in/yaml/v3"
)

const maxProfileFileBytes int64 = 1 << 20

var profileIDPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type Registry struct {
	byID map[string]Profile
	ids  []string
}

func LoadFS(source fs.FS) (*Registry, error) {
	registry := &Registry{byID: make(map[string]Profile)}
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !isYAML(name) {
			return nil
		}
		data, err := fsutil.ReadFileBounded(source, name, maxProfileFileBytes)
		if err != nil {
			return fmt.Errorf("read profile %q: %w", name, err)
		}
		profile, err := decodeProfile(data)
		if err != nil {
			return fmt.Errorf("profile %q: %w", name, err)
		}
		if _, exists := registry.byID[profile.ID]; exists {
			return fmt.Errorf("duplicate profile ID %q in %q", profile.ID, name)
		}
		registry.byID[profile.ID] = profile
		registry.ids = append(registry.ids, profile.ID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(registry.ids)
	return registry, nil
}

func (r *Registry) Get(id string) (Profile, bool) {
	profile, ok := r.byID[id]
	return cloneProfile(profile), ok
}

func (r *Registry) List() []Profile {
	profiles := make([]Profile, 0, len(r.ids))
	for _, id := range r.ids {
		profiles = append(profiles, cloneProfile(r.byID[id]))
	}
	return profiles
}

func decodeProfile(data []byte) (Profile, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var profile Profile
	if err := decoder.Decode(&profile); err != nil {
		return Profile{}, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Profile{}, fmt.Errorf("multiple YAML documents are not supported")
		}
		return Profile{}, err
	}
	if err := validateProfile(profile); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

func validateProfile(profile Profile) error {
	if !profileIDPattern.MatchString(profile.ID) {
		return fmt.Errorf("id must be a lowercase hyphenated identifier")
	}
	if strings.TrimSpace(profile.Name) == "" || strings.TrimSpace(profile.Description) == "" || strings.TrimSpace(profile.Category) == "" {
		return fmt.Errorf("name, description, and category are required")
	}
	if profile.Status != StatusPlanned && profile.Status != StatusImplemented {
		return fmt.Errorf("status must be planned or implemented")
	}
	if len(profile.Modules) == 0 {
		return fmt.Errorf("at least one module is required")
	}
	seen := make(map[string]struct{}, len(profile.Modules))
	for _, module := range profile.Modules {
		if !profileIDPattern.MatchString(module) {
			return fmt.Errorf("invalid module ID %q", module)
		}
		if _, exists := seen[module]; exists {
			return fmt.Errorf("duplicate module ID %q", module)
		}
		seen[module] = struct{}{}
	}
	return nil
}

func isYAML(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".yaml" || ext == ".yml"
}
