package scanner

import (
	"reflect"
	"testing"

	"penta/internal/target"
)

func TestPlanReportCompareContextPreservesEffectiveTargetsAndTasks(t *testing.T) {
	plan := Plan{
		Targets: []target.Target{
			{Kind: target.KindAddress, Host: "::1", Scheme: "https", Port: 8443},
			{Kind: target.KindAddress, Host: "127.0.0.1"},
		},
		Ports:          []int{8443, 53},
		IncludeModules: []string{"http-analysis"},
		ExcludeModules: []string{"nmap"},
		Tasks: []Task{
			{ModuleID: "http-analysis", Target: target.Target{Host: "::1", Scheme: "https", Port: 8443}, Port: 8443},
			{ModuleID: "dns-inventory", Target: target.Target{Host: "127.0.0.1"}, Port: 53},
		},
	}
	context := plan.ReportCompareContext("web-application", "passive", []string{"http-analysis"})
	if context.ProfileID != "web-application" || context.Preset != "passive" || !reflect.DeepEqual(context.Modules, []string{"http-analysis"}) {
		t.Fatalf("report comparison context lost saved scan metadata: %#v", context)
	}
	if !reflect.DeepEqual(context.Targets, []string{"https://[::1]:8443", "127.0.0.1"}) || !reflect.DeepEqual(context.Ports, plan.Ports) {
		t.Fatalf("report comparison context lost normalized scope: %#v", context)
	}
	if !reflect.DeepEqual(context.IncludeModules, plan.IncludeModules) || !reflect.DeepEqual(context.ExcludeModules, plan.ExcludeModules) || !reflect.DeepEqual(context.TaskSelection, []string{"dns-inventory|127.0.0.1|53", "http-analysis|https://[::1]:8443|8443"}) {
		t.Fatalf("report comparison context lost plan selection: %#v", context)
	}
}
