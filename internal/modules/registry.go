package modules

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"penta/internal/fsutil"

	"go.yaml.in/yaml/v3"
)

const maxModuleFileBytes int64 = 1 << 20

var moduleIDPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type Registry struct {
	byID map[string]Module
	ids  []string
}

func LoadFS(source fs.FS) (*Registry, error) {
	registry := &Registry{byID: make(map[string]Module)}
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !isYAML(name) {
			return nil
		}
		data, err := fsutil.ReadFileBounded(source, name, maxModuleFileBytes)
		if err != nil {
			return fmt.Errorf("read module %q: %w", name, err)
		}
		module, err := decodeModule(data)
		if err != nil {
			return fmt.Errorf("module %q: %w", name, err)
		}
		if _, exists := registry.byID[module.ID]; exists {
			return fmt.Errorf("duplicate module ID %q in %q", module.ID, name)
		}
		registry.byID[module.ID] = module
		registry.ids = append(registry.ids, module.ID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(registry.ids)
	return registry, nil
}

func (r *Registry) Get(id string) (Module, bool) {
	module, ok := r.byID[id]
	return cloneModule(module), ok
}

func (r *Registry) List() []Module {
	modules := make([]Module, 0, len(r.ids))
	for _, id := range r.ids {
		modules = append(modules, cloneModule(r.byID[id]))
	}
	return modules
}

// Resolve returns the requested modules and their dependency closure in a
// stable dependency-first order. A module is included only once.
func (r *Registry) Resolve(ids []string) ([]Module, error) {
	roots := append([]string(nil), ids...)
	sort.Strings(roots)
	for i := 1; i < len(roots); i++ {
		if roots[i] == roots[i-1] {
			return nil, fmt.Errorf("duplicate requested module ID %q", roots[i])
		}
	}
	state := make(map[string]uint8)
	ordered := make([]Module, 0, len(roots))
	var stack []string
	var visit func(string) error
	visit = func(id string) error {
		module, ok := r.byID[id]
		if !ok {
			return fmt.Errorf("unknown or missing module dependency %q", id)
		}
		if state[id] == 2 {
			return nil
		}
		if state[id] == 1 {
			return fmt.Errorf("module dependency cycle: %s -> %s", strings.Join(stack, " -> "), id)
		}
		state[id] = 1
		stack = append(stack, id)
		dependencies := append([]string(nil), module.Dependencies...)
		sort.Strings(dependencies)
		for _, dependency := range dependencies {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		state[id] = 2
		ordered = append(ordered, cloneModule(module))
		return nil
	}
	for _, id := range roots {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

func decodeModule(data []byte) (Module, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var module Module
	if err := decoder.Decode(&module); err != nil {
		return Module{}, err
	}
	if len(module.TargetKinds) == 0 {
		module.TargetKinds = []TargetKind{TargetKindNetwork}
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Module{}, fmt.Errorf("multiple YAML documents are not supported")
		}
		return Module{}, err
	}
	if err := validateModule(module); err != nil {
		return Module{}, err
	}
	return module, nil
}

func validateModule(module Module) error {
	if !moduleIDPattern.MatchString(module.ID) {
		return fmt.Errorf("id must be a lowercase hyphenated identifier")
	}
	if strings.TrimSpace(module.Version) == "" || strings.TrimSpace(module.Description) == "" {
		return fmt.Errorf("version and description are required")
	}
	if module.Status != StatusPlanned && module.Status != StatusMetadataOnly && module.Status != StatusImplemented {
		return fmt.Errorf("status must be planned, metadata_only, or implemented")
	}
	if module.RiskLevel != RiskLow && module.RiskLevel != RiskMedium && module.RiskLevel != RiskHigh {
		return fmt.Errorf("risk_level must be low, medium, or high")
	}
	if module.Activity != ActivityPassive && module.Activity != ActivityActive {
		return fmt.Errorf("activity must be passive or active")
	}
	if time.Duration(module.Timeout) <= 0 || time.Duration(module.Timeout) > 5*time.Minute {
		return fmt.Errorf("timeout must be greater than 0 and no more than 5m")
	}
	if module.RateLimit < 1 || module.RateLimit > 1000 {
		return fmt.Errorf("rate_limit must be between 1 and 1000")
	}
	if len(module.ApplicableProfiles) == 0 || len(module.Permissions) == 0 {
		return fmt.Errorf("applicable_profiles and permissions are required")
	}
	if err := validateIdentifiers("dependencies", module.Dependencies); err != nil {
		return err
	}
	if err := validateIdentifiers("applicable_profiles", module.ApplicableProfiles); err != nil {
		return err
	}
	if len(module.TargetKinds) == 0 {
		return fmt.Errorf("target_kinds are required")
	}
	seenTargetKinds := make(map[TargetKind]struct{}, len(module.TargetKinds))
	for _, kind := range module.TargetKinds {
		if kind != TargetKindNetwork && kind != TargetKindLocal {
			return fmt.Errorf("target_kinds must contain only network or local")
		}
		if _, exists := seenTargetKinds[kind]; exists {
			return fmt.Errorf("target_kinds must not contain duplicates")
		}
		seenTargetKinds[kind] = struct{}{}
	}
	if err := validateStrings("required_tools", module.RequiredTools); err != nil {
		return err
	}
	if err := validateStrings("permissions", module.Permissions); err != nil {
		return err
	}
	return nil
}

func validateIdentifiers(field string, values []string) error {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if !moduleIDPattern.MatchString(value) {
			return fmt.Errorf("%s contains invalid identifier %q", field, value)
		}
		if _, exists := seen[value]; exists {
			return fmt.Errorf("%s contains duplicate identifier %q", field, value)
		}
		seen[value] = struct{}{}
	}
	return nil
}

func validateStrings(field string, values []string) error {
	for i, value := range values {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s[%d] must not be empty", field, i)
		}
	}
	return nil
}

func isYAML(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".yaml" || ext == ".yml"
}
