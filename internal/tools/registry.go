package tools

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

const maxCatalogFileBytes = 1 << 20

var (
	toolIDPattern        = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	categoryPattern      = regexp.MustCompile(`^[a-z0-9]+(?:_[a-z0-9]+)*$`)
	goModulePattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*(?:/[A-Za-z0-9._-]+)+$`)
	semverPattern        = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$`)
	goVersionPattern     = regexp.MustCompile(`^[0-9]+\.[0-9]+(?:\.[0-9]+)?$`)
	allowedOS            = map[string]bool{"linux": true, "windows": true, "darwin": true, "freebsd": true}
	allowedArchitectures = map[string]bool{"amd64": true, "arm64": true, "386": true, "arm": true}
)

type Registry struct {
	byID map[string]Tool
	ids  []string
}

type catalogFile struct {
	Tools []Tool `yaml:"tools"`
}

func LoadFS(source fs.FS) (*Registry, error) {
	registry := &Registry{byID: make(map[string]Tool)}
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !isYAML(name) {
			return nil
		}
		data, err := fs.ReadFile(source, name)
		if err != nil {
			return fmt.Errorf("read tool catalog %q: %w", name, err)
		}
		if len(data) > maxCatalogFileBytes {
			return fmt.Errorf("tool catalog %q exceeds 1 MiB", name)
		}
		var decoded catalogFile
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		decoder.KnownFields(true)
		if err := decoder.Decode(&decoded); err != nil {
			return fmt.Errorf("decode tool catalog %q: %w", name, err)
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			if err == nil {
				return fmt.Errorf("tool catalog %q contains multiple YAML documents", name)
			}
			return fmt.Errorf("decode tool catalog %q trailing data: %w", name, err)
		}
		for _, tool := range decoded.Tools {
			if err := validateTool(tool); err != nil {
				return fmt.Errorf("tool catalog %q entry %q: %w", name, tool.ID, err)
			}
			if _, exists := registry.byID[tool.ID]; exists {
				return fmt.Errorf("duplicate tool ID %q in %q", tool.ID, name)
			}
			registry.byID[tool.ID] = cloneTool(tool)
			registry.ids = append(registry.ids, tool.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(registry.ids) == 0 {
		return nil, fmt.Errorf("tool catalog contains no entries")
	}
	if err := registry.validateDependencies(); err != nil {
		return nil, err
	}
	sort.Strings(registry.ids)
	return registry, nil
}

func (r *Registry) Get(id string) (Tool, bool) {
	if r == nil {
		return Tool{}, false
	}
	tool, ok := r.byID[id]
	return cloneTool(tool), ok
}

func (r *Registry) List() []Tool {
	if r == nil {
		return nil
	}
	result := make([]Tool, 0, len(r.ids))
	for _, id := range r.ids {
		result = append(result, cloneTool(r.byID[id]))
	}
	return result
}

// Select resolves one preset or profile and returns dependencies before their
// dependents, with stable ordering and no duplicates.
func (r *Registry) Select(name string) ([]Tool, error) {
	if r == nil || !toolIDPattern.MatchString(name) {
		return nil, fmt.Errorf("invalid tool preset or profile %q", name)
	}
	var selected []string
	for _, tool := range r.List() {
		if containsFold(tool.Presets, name) || containsFold(tool.Profiles, name) {
			selected = append(selected, tool.ID)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("unknown tool preset or profile %q", name)
	}
	return r.Resolve(selected)
}

func (r *Registry) Resolve(ids []string) ([]Tool, error) {
	if r == nil {
		return nil, fmt.Errorf("tool registry is unavailable")
	}
	roots := append([]string(nil), ids...)
	sort.Strings(roots)
	state := make(map[string]uint8)
	var stack []string
	var result []Tool
	var visit func(string) error
	visit = func(id string) error {
		tool, ok := r.byID[id]
		if !ok {
			return fmt.Errorf("unknown or missing tool dependency %q", id)
		}
		if state[id] == 2 {
			return nil
		}
		if state[id] == 1 {
			return fmt.Errorf("tool dependency cycle: %s -> %s", strings.Join(stack, " -> "), id)
		}
		state[id] = 1
		stack = append(stack, id)
		dependencies := append([]string(nil), tool.Dependencies...)
		sort.Strings(dependencies)
		for _, dependency := range dependencies {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		state[id] = 2
		result = append(result, cloneTool(tool))
		return nil
	}
	for _, id := range roots {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (r *Registry) validateDependencies() error {
	for _, tool := range r.byID {
		for _, dependency := range tool.Dependencies {
			if _, ok := r.byID[dependency]; !ok {
				return fmt.Errorf("tool %q has missing dependency %q", tool.ID, dependency)
			}
		}
		if _, err := r.Resolve([]string{tool.ID}); err != nil {
			return err
		}
	}
	return nil
}

func validateTool(tool Tool) error {
	if !toolIDPattern.MatchString(tool.ID) {
		return fmt.Errorf("id must be a lowercase hyphenated identifier")
	}
	if strings.TrimSpace(tool.Name) == "" || strings.TrimSpace(tool.Description) == "" || !categoryPattern.MatchString(tool.Category) {
		return fmt.Errorf("name, description, and a lowercase category are required")
	}
	if tool.Executable == "" || tool.Executable == "." || tool.Executable == ".." || path.Base(tool.Executable) != tool.Executable || strings.ContainsAny(tool.Executable, `/\\`) {
		return fmt.Errorf("executable must be one safe filename")
	}
	if len(tool.VersionArgs) > 8 || len(tool.VersionMarker) > 128 {
		return fmt.Errorf("version check metadata exceeds its limit")
	}
	for index, argument := range tool.VersionArgs {
		if strings.TrimSpace(argument) == "" || len(argument) > 128 || strings.ContainsRune(argument, 0) {
			return fmt.Errorf("version_args[%d] is invalid", index)
		}
	}
	if len(tool.VersionArgs) == 0 && tool.VersionMarker != "" || len(tool.VersionArgs) > 0 && strings.TrimSpace(tool.VersionMarker) == "" {
		return fmt.Errorf("version_args and version_marker must either both be set or both be empty")
	}
	if err := validateSet("supported_os", tool.SupportedOS, allowedOS); err != nil {
		return err
	}
	if err := validateSet("supported_arch", tool.SupportedArch, allowedArchitectures); err != nil {
		return err
	}
	if err := validateIdentifiers("dependencies", tool.Dependencies); err != nil {
		return err
	}
	if err := validateIdentifiers("presets", tool.Presets); err != nil {
		return err
	}
	if err := validateIdentifiers("profiles", tool.Profiles); err != nil {
		return err
	}
	if len(tool.Presets) == 0 || len(tool.Profiles) == 0 {
		return fmt.Errorf("presets and profiles must not be empty")
	}
	if tool.EstimatedSizeBytes < 1 || tool.EstimatedSizeBytes > 4<<30 {
		return fmt.Errorf("estimated_size_bytes must be between 1 and 4 GiB")
	}
	parsedURL, err := url.Parse(tool.ProjectURL)
	if err != nil || parsedURL.Scheme != "https" || parsedURL.Host == "" {
		return fmt.Errorf("project_url must be an HTTPS URL")
	}
	if len(tool.Warning) > 512 {
		return fmt.Errorf("warning exceeds 512 bytes")
	}
	if tool.GoSource != nil {
		if !goModulePattern.MatchString(tool.GoSource.Module) || strings.Contains(tool.GoSource.Module, "..") {
			return fmt.Errorf("go_source.module is invalid")
		}
		if !semverPattern.MatchString(tool.GoSource.Version) {
			return fmt.Errorf("go_source.version must be a pinned semantic version")
		}
		if !goVersionPattern.MatchString(tool.GoSource.MinimumGo) {
			return fmt.Errorf("go_source.minimum_go must be a Go version")
		}
		if len(tool.VersionArgs) == 0 || tool.VersionMarker == "" {
			return fmt.Errorf("managed Go tools require a version check")
		}
	}
	return nil
}

func validateSet(field string, values []string, allowed map[string]bool) error {
	if len(values) == 0 {
		return fmt.Errorf("%s must not be empty", field)
	}
	seen := make(map[string]struct{}, len(values))
	for index, value := range values {
		if !allowed[value] {
			return fmt.Errorf("%s[%d] has unsupported value %q", field, index, value)
		}
		if _, exists := seen[value]; exists {
			return fmt.Errorf("%s contains duplicate value %q", field, value)
		}
		seen[value] = struct{}{}
	}
	return nil
}

func validateIdentifiers(field string, values []string) error {
	seen := make(map[string]struct{}, len(values))
	for index, value := range values {
		if !toolIDPattern.MatchString(value) {
			return fmt.Errorf("%s[%d] contains invalid identifier %q", field, index, value)
		}
		if _, exists := seen[value]; exists {
			return fmt.Errorf("%s contains duplicate identifier %q", field, value)
		}
		seen[value] = struct{}{}
	}
	return nil
}

func isYAML(name string) bool {
	extension := strings.ToLower(path.Ext(name))
	return extension == ".yaml" || extension == ".yml"
}
