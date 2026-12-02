package modules

import (
	"fmt"
	"time"
)

type Status string

const (
	StatusPlanned      Status = "planned"
	StatusMetadataOnly Status = "metadata_only"
	StatusImplemented  Status = "implemented"
)

type Activity string

const (
	ActivityPassive Activity = "passive"
	ActivityActive  Activity = "active"
)

type TargetKind string

const (
	TargetKindNetwork TargetKind = "network"
	TargetKindLocal   TargetKind = "local"
)

type RiskLevel string

const (
	RiskLow    RiskLevel = "low"
	RiskMedium RiskLevel = "medium"
	RiskHigh   RiskLevel = "high"
)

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

type Module struct {
	ID                 string         `yaml:"id"`
	Version            string         `yaml:"version"`
	Description        string         `yaml:"description"`
	Status             Status         `yaml:"status"`
	OptIn              bool           `yaml:"opt_in"`
	Dependencies       []string       `yaml:"dependencies"`
	ApplicableProfiles []string       `yaml:"applicable_profiles"`
	TargetKinds        []TargetKind   `yaml:"target_kinds"`
	RequiredTools      []string       `yaml:"required_tools"`
	Permissions        []string       `yaml:"permissions"`
	RiskLevel          RiskLevel      `yaml:"risk_level"`
	Activity           Activity       `yaml:"activity"`
	Timeout            Duration       `yaml:"timeout"`
	RateLimit          int            `yaml:"rate_limit"`
	InputSchema        map[string]any `yaml:"input_schema"`
	OutputSchema       map[string]any `yaml:"output_schema"`
}

func cloneModule(module Module) Module {
	module.Dependencies = append([]string(nil), module.Dependencies...)
	module.ApplicableProfiles = append([]string(nil), module.ApplicableProfiles...)
	module.TargetKinds = append([]TargetKind(nil), module.TargetKinds...)
	module.RequiredTools = append([]string(nil), module.RequiredTools...)
	module.Permissions = append([]string(nil), module.Permissions...)
	module.InputSchema = cloneMap(module.InputSchema)
	module.OutputSchema = cloneMap(module.OutputSchema)
	return module
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = cloneValue(value)
	}
	return out
}

func cloneValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneValue(item)
		}
		return out
	default:
		return value
	}
}
