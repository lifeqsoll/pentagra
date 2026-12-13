package scanner

import (
	"fmt"
	"sort"
	"strings"

	"penta/internal/report"
	"penta/internal/target"
)

// ReportCompareContext maps a saved execution plan to the shared report
// comparison context. Scan metadata is supplied separately because legacy
// plans may not contain the profile and module fields recorded by storage.
func (plan Plan) ReportCompareContext(profileID, preset string, modules []string) report.ScanContext {
	targets := make([]string, 0, len(plan.Targets))
	for _, endpoint := range plan.Targets {
		targets = append(targets, reportTargetLabel(endpoint))
	}
	tasks := make([]string, 0, len(plan.Tasks))
	for _, task := range plan.Tasks {
		tasks = append(tasks, fmt.Sprintf("%s|%s|%d", task.ModuleID, reportTargetLabel(task.Target), task.Port))
	}
	sort.Strings(tasks)
	return report.ScanContext{
		ProfileID: profileID, Preset: preset, Modules: append([]string(nil), modules...),
		IncludeModules: append([]string(nil), plan.IncludeModules...), ExcludeModules: append([]string(nil), plan.ExcludeModules...),
		Targets: targets, Ports: append([]int(nil), plan.Ports...), TaskSelection: tasks,
	}
}

func reportTargetLabel(endpoint target.Target) string {
	label := endpoint.Host
	if endpoint.Port != 0 {
		host := endpoint.Host
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			host = "[" + host + "]"
		}
		label = fmt.Sprintf("%s:%d", host, endpoint.Port)
	}
	if endpoint.Scheme != "" {
		label = endpoint.Scheme + "://" + label
	}
	return label
}
