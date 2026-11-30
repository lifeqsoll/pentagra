package tools

import (
	"runtime"
	"strings"
)

type Platform struct {
	OS   string `json:"os"`
	Arch string `json:"architecture"`
}

func CurrentPlatform() Platform {
	return Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}
}

type GoSource struct {
	Module    string `yaml:"module" json:"module"`
	Version   string `yaml:"version" json:"version"`
	MinimumGo string `yaml:"minimum_go" json:"minimum_go"`
}

type Tool struct {
	ID                 string    `yaml:"id" json:"id"`
	Name               string    `yaml:"name" json:"name"`
	Category           string    `yaml:"category" json:"category"`
	Description        string    `yaml:"description" json:"description"`
	Executable         string    `yaml:"executable" json:"executable"`
	VersionArgs        []string  `yaml:"version_args" json:"version_args"`
	VersionMarker      string    `yaml:"version_marker" json:"version_marker"`
	SupportedOS        []string  `yaml:"supported_os" json:"supported_os"`
	SupportedArch      []string  `yaml:"supported_arch" json:"supported_arch"`
	Dependencies       []string  `yaml:"dependencies" json:"dependencies"`
	Presets            []string  `yaml:"presets" json:"presets"`
	Profiles           []string  `yaml:"profiles" json:"profiles"`
	EstimatedSizeBytes int64     `yaml:"estimated_size_bytes" json:"estimated_size_bytes"`
	ProjectURL         string    `yaml:"project_url" json:"project_url"`
	Warning            string    `yaml:"warning" json:"warning,omitempty"`
	GoSource           *GoSource `yaml:"go_source" json:"go_source,omitempty"`
}

func (tool Tool) Supports(platform Platform) bool {
	return containsFold(tool.SupportedOS, platform.OS) && containsFold(tool.SupportedArch, platform.Arch)
}

func (tool Tool) ManagedInstallSupported() bool { return tool.GoSource != nil }

func cloneTool(tool Tool) Tool {
	tool.VersionArgs = append([]string(nil), tool.VersionArgs...)
	tool.SupportedOS = append([]string(nil), tool.SupportedOS...)
	tool.SupportedArch = append([]string(nil), tool.SupportedArch...)
	tool.Dependencies = append([]string(nil), tool.Dependencies...)
	tool.Presets = append([]string(nil), tool.Presets...)
	tool.Profiles = append([]string(nil), tool.Profiles...)
	if tool.GoSource != nil {
		copy := *tool.GoSource
		tool.GoSource = &copy
	}
	return tool
}

func containsFold(values []string, wanted string) bool {
	for _, value := range values {
		if strings.EqualFold(value, wanted) {
			return true
		}
	}
	return false
}
