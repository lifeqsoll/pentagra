package app

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
)

const maxAdaptiveFunctionAccessTasks = 128

type functionRoleObservation struct {
	actor  scanner.AuthActor
	status int
}

func buildAdaptiveFunctionAccessTasks(plan scanner.Plan, results map[string]scanner.TaskResult) ([]scanner.Task, []string) {
	if plan.ProfileID != "blackbox-full" || plan.AuthProfileID == "" || len(plan.AuthFunctionAccess) == 0 {
		return nil, nil
	}
	actorsByRole := make(map[string][]scanner.AuthActor)
	for _, actor := range plan.AuthActors {
		if actor.Type == "bearer-env" || actor.Type == "cookie-env" {
			actorsByRole[actor.Role] = append(actorsByRole[actor.Role], actor)
		}
	}
	for role := range actorsByRole {
		sort.Slice(actorsByRole[role], func(i, j int) bool { return actorsByRole[role][i].ID < actorsByRole[role][j].ID })
	}

	routeTasks := make([]scanner.Task, 0)
	for _, task := range plan.Tasks {
		if task.ModuleID != "web-route-discovery" || task.Action != scope.ActionActive || task.Category != "http" || !strings.EqualFold(task.Method, "GET") || !task.Target.Networkable() {
			continue
		}
		result, ok := results[task.ID]
		if !ok || result.TaskID != task.ID || result.ModuleID != task.ModuleID || result.Target != task.Target.Host || (result.Port > 0 && result.Port != task.Port) || (result.Status != report.ExecutionCompleted && result.Status != report.ExecutionPartial) {
			continue
		}
		routeTasks = append(routeTasks, task)
	}
	if len(routeTasks) == 0 {
		return nil, []string{"No completed scoped web route inventory was available; expected function-access rules were not tested."}
	}

	tasks := make([]scanner.Task, 0)
	warnings := make([]string, 0)
	for _, source := range routeTasks {
		routeResult := results[source.ID]
		for _, expectation := range plan.AuthFunctionAccess {
			path := strings.TrimSpace(expectation.Path)
			if !strings.EqualFold(expectation.Method, "GET") || !safeAuthenticatedFunctionPath(path) {
				warnings = append(warnings, fmt.Sprintf("Expected function-access mapping for %s was not tested because it is not a safe exact GET route.", path))
				continue
			}
			routeEvidenceSource := functionRouteEvidenceSource(routeResult.Assets, path)
			if routeEvidenceSource == "" {
				warnings = append(warnings, fmt.Sprintf("Expected function-access mapping for GET %s was not tested because discovery did not find that exact OpenAPI operation or safe crawler route.", path))
				continue
			}
			for _, allowedRole := range expectation.AllowRoles {
				allowed := functionRoleObservations(plan, results, source, actorsByRole[allowedRole], path)
				allowedObservation, allowedFound := firstSuccessfulFunctionObservation(allowed)
				if !allowedFound {
					warnings = append(warnings, fmt.Sprintf("Expected function-access mapping for GET %s was not tested because no allowed-role actor completed that exact route successfully.", path))
					continue
				}
				for _, deniedRole := range expectation.DenyRoles {
					denied := functionRoleObservations(plan, results, source, actorsByRole[deniedRole], path)
					deniedObservation, deniedFound := firstSuccessfulFunctionObservation(denied)
					if !deniedFound {
						if actor, status, observed := firstExplicitFunctionDenial(denied); observed {
							deniedObservation = functionRoleObservation{actor: actor, status: status}
							deniedFound = true
						}
					}
					if !deniedFound {
						warnings = append(warnings, fmt.Sprintf("Expected function-access mapping for GET %s was not tested because no denied-role actor fetched that exact route successfully or with an authorization denial.", path))
						continue
					}
					if len(tasks) >= maxAdaptiveFunctionAccessTasks {
						warnings = append(warnings, "Authenticated function-access task limit reached; remaining role comparisons were not tested.")
						return tasks, appendUniqueStrings(nil, warnings...)
					}
					probe := scanner.AuthFunctionProbe{
						Path: path, RouteEvidenceSource: routeEvidenceSource, AllowedActorID: allowedObservation.actor.ID, DeniedActorID: deniedObservation.actor.ID,
						AllowedRole: allowedRole, DeniedRole: deniedRole,
						AllowedObservedStatus: allowedObservation.status, DeniedObservedStatus: deniedObservation.status,
					}
					task := scanner.Task{
						ID:       adaptiveTaskID("authenticated-function-access", source.ID, plan.AuthProfileID, path, allowedObservation.actor.ID, deniedObservation.actor.ID),
						ModuleID: "authenticated-function-access", ModuleVersion: "0.2.0", ProfileID: plan.ProfileID,
						Target: source.Target, Port: source.Port, Action: scope.ActionAuthenticated, Method: "GET", Category: "http",
						Rate: source.Rate, Concurrency: source.Concurrency, HostsRequested: source.HostsRequested,
						MaxDiscoveredHosts: source.MaxDiscoveredHosts, MaxResolvedAddresses: source.MaxResolvedAddresses,
						AuthProfileID: plan.AuthProfileID, AuthActorID: allowedObservation.actor.ID,
						AuthActorRole: allowedObservation.actor.Role, AuthActorType: allowedObservation.actor.Type,
						AuthFunctionProbes: []scanner.AuthFunctionProbe{probe},
						Preset:             source.Preset, Timeout: source.Timeout, AuthorizedScope: source.AuthorizedScope,
					}
					if err := task.AuthorizedScope.Authorize(scope.Request{Host: task.Target.Host, Port: task.Port, Action: task.Action, Category: task.Category, Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, task.HostsRequested), At: time.Now()}); err != nil {
						task.InitialStatus = report.ExecutionDeniedScope
						task.InitialReason = "authenticated function comparison is outside the explicitly authorized scope"
					}
					tasks = append(tasks, task)
				}
			}
		}
	}
	return tasks, appendUniqueStrings(nil, warnings...)
}

func safeAuthenticatedFunctionPath(path string) bool {
	return path == "/" || safeAuthenticatedObjectPath(path, false)
}

func functionRoleObservations(plan scanner.Plan, results map[string]scanner.TaskResult, source scanner.Task, actors []scanner.AuthActor, path string) []functionRoleObservation {
	observations := make([]functionRoleObservation, 0, len(actors))
	for _, actor := range actors {
		for _, task := range plan.Tasks {
			if task.ModuleID != "authenticated-web-observation" || task.Target.Host != source.Target.Host || task.Port != source.Port || task.AuthActorID != actor.ID {
				continue
			}
			result, ok := results[task.ID]
			if !ok || result.TaskID != task.ID || result.ModuleID != task.ModuleID || result.Target != source.Target.Host || (result.Port > 0 && result.Port != source.Port) || (result.Status != report.ExecutionCompleted && result.Status != report.ExecutionPartial) {
				continue
			}
			for _, asset := range result.Assets {
				if asset.Type != "web_endpoint" || functionMetadataString(asset.Metadata["method"]) != "GET" || functionMetadataString(asset.Metadata["path"]) != path || functionMetadataString(asset.Metadata["actor_id"]) != actor.ID {
					continue
				}
				if status, ok := functionMetadataStatus(asset.Metadata["status"]); ok {
					observations = append(observations, functionRoleObservation{actor: actor, status: status})
					break
				}
			}
		}
	}
	return observations
}

func firstSuccessfulFunctionObservation(observations []functionRoleObservation) (functionRoleObservation, bool) {
	for _, observation := range observations {
		if observation.status >= 200 && observation.status < 300 {
			return observation, true
		}
	}
	return functionRoleObservation{}, false
}

func firstExplicitFunctionDenial(observations []functionRoleObservation) (scanner.AuthActor, int, bool) {
	for _, observation := range observations {
		if observation.status == 401 || observation.status == 403 || observation.status == 404 {
			return observation.actor, observation.status, true
		}
	}
	return scanner.AuthActor{}, 0, false
}

func functionMetadataString(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func functionMetadataStatus(value any) (int, bool) {
	switch number := value.(type) {
	case int:
		return number, number >= 100 && number <= 599
	case int64:
		return int(number), number >= 100 && number <= 599
	case float64:
		if number >= 100 && number <= 599 && number == float64(int(number)) {
			return int(number), true
		}
	}
	return 0, false
}

func functionRouteEvidenceSource(assets []report.Asset, path string) string {
	for _, asset := range assets {
		if asset.Type != "api_operation" || functionMetadataString(asset.Metadata["source"]) != "openapi" || functionMetadataString(asset.Metadata["method"]) != "GET" {
			continue
		}
		if functionMetadataString(asset.Metadata["path"]) == path {
			return scanner.AuthFunctionRouteSourceOpenAPI
		}
	}
	for _, asset := range assets {
		if asset.Type != "web_endpoint" || functionMetadataString(asset.Metadata["method"]) != "GET" || functionMetadataString(asset.Metadata["path"]) != path {
			continue
		}
		source := functionMetadataString(asset.Metadata["source"])
		if source == "bounded-get-crawl" || source == "same-origin-link" {
			return scanner.AuthFunctionRouteSourceSafeCrawler
		}
	}
	return ""
}
