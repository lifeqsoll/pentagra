package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/modules"
	"penta/internal/report"
	"penta/internal/scope"
	"penta/internal/target"
)

const maxPlanTasks = 25_000

var profileIdentifier = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// BuildPlan resolves profile modules and their dependency closure, estimates
// CIDR host counts before scheduling, and marks each action denied when it
// does not fit the supplied authorization scope.
func BuildPlan(profileID string, include, exclude []string, preset string, targets []target.Target, authorized scope.Scope, registry *modules.Registry) (Plan, error) {
	return BuildPlanWithPorts(profileID, include, exclude, preset, targets, authorized, registry, nil)
}

// BuildPlanWithPorts optionally narrows active task ports to an explicit user
// selection. The authorization scope remains authoritative and denied ports
// retain a task-level scope denial.
func BuildPlanWithPorts(profileID string, include, exclude []string, preset string, targets []target.Target, authorized scope.Scope, registry *modules.Registry, requestedPorts []int) (Plan, error) {
	return BuildPlanWithPortsAndConsent(profileID, include, exclude, preset, targets, authorized, registry, requestedPorts, false)
}

// BuildPlanWithPortsAndConsent marks the current run's explicit POST
// confirmation on the in-memory tasks. The plan records the confirmation for
// audit history, while Task.PostConsent is deliberately not serialized and
// must be supplied again when a saved scan is resumed.
func BuildPlanWithPortsAndConsent(profileID string, include, exclude []string, preset string, targets []target.Target, authorized scope.Scope, registry *modules.Registry, requestedPorts []int, postConsent bool) (Plan, error) {
	profileID = strings.TrimSpace(profileID)
	if !profileIdentifier.MatchString(profileID) {
		return Plan{}, fmt.Errorf("invalid profile ID")
	}
	if registry == nil {
		return Plan{}, fmt.Errorf("module registry is unavailable")
	}
	if err := authorized.Validate(); err != nil {
		return Plan{}, fmt.Errorf("invalid authorization scope: %w", err)
	}
	selectedTargets, totalHosts, err := normalizePlanTargets(targets, authorized.Policy.MaxHosts)
	if err != nil {
		return Plan{}, err
	}
	preset = strings.ToLower(strings.TrimSpace(preset))
	if preset == "" {
		preset = "standard"
	}
	if preset != "passive" && preset != "standard" && preset != "deep" {
		return Plan{}, fmt.Errorf("unknown preset %q", preset)
	}
	selectedPorts, err := normalizeRequestedPorts(requestedPorts)
	if err != nil {
		return Plan{}, err
	}
	excluded, err := moduleIDSet(exclude, registry)
	if err != nil {
		return Plan{}, fmt.Errorf("exclude modules: %w", err)
	}
	requested, err := moduleIDSet(include, registry)
	if err != nil {
		return Plan{}, fmt.Errorf("include modules: %w", err)
	}
	for id := range requested {
		if _, isExcluded := excluded[id]; isExcluded {
			return Plan{}, fmt.Errorf("module %q is both included and excluded", id)
		}
	}

	roots := make([]string, 0)
	if len(include) > 0 {
		for _, id := range include {
			module, _ := registry.Get(id)
			if !applicableTo(module, profileID) {
				return Plan{}, fmt.Errorf("module %q is not applicable to profile %q", id, profileID)
			}
			if module.Status != modules.StatusImplemented {
				return Plan{}, fmt.Errorf("module %q is not implemented", id)
			}
			if !supportsAnySelectedTarget(module, selectedTargets) {
				return Plan{}, fmt.Errorf("module %q target kind does not match selected targets", id)
			}
			if preset == "passive" && module.Activity != modules.ActivityPassive {
				return Plan{}, fmt.Errorf("active module %q cannot run with the passive preset", id)
			}
			if _, skip := excluded[id]; !skip {
				roots = append(roots, id)
			}
		}
	} else {
		for _, module := range registry.List() {
			if module.Status != modules.StatusImplemented || module.OptIn || !applicableTo(module, profileID) {
				continue
			}
			if preset == "passive" && module.Activity != modules.ActivityPassive {
				continue
			}
			if _, skip := excluded[module.ID]; skip {
				continue
			}
			roots = append(roots, module.ID)
		}
	}
	if len(roots) == 0 {
		return Plan{}, fmt.Errorf("profile %q has no selected implemented modules", profileID)
	}
	resolved, err := registry.Resolve(roots)
	if err != nil {
		return Plan{}, fmt.Errorf("resolve module dependencies: %w", err)
	}
	moduleList := make([]modules.Module, 0, len(resolved))
	for _, module := range resolved {
		if module.Status != modules.StatusImplemented {
			return Plan{}, fmt.Errorf("module dependency %q is not implemented", module.ID)
		}
		if module.OptIn {
			if _, selected := requested[module.ID]; !selected {
				return Plan{}, fmt.Errorf("opt-in module dependency %q must be explicitly selected", module.ID)
			}
		}
		moduleList = append(moduleList, module)
	}
	if err := validateTargetDependencies(moduleList, selectedTargets, registry); err != nil {
		return Plan{}, err
	}

	plan := Plan{
		ProfileID: profileID, EngagementName: strings.TrimSpace(authorized.Engagement.Name), Preset: preset, Targets: selectedTargets, TotalHosts: totalHosts,
		PostConsentGranted: postConsent,
		MaxRate:            authorized.Policy.MaxRate, MaxConcurrency: authorized.Policy.MaxConcurrency,
		IncludeModules: append([]string(nil), include...), ExcludeModules: append([]string(nil), exclude...), Ports: append([]int(nil), selectedPorts...),
		ScopeExclusions: scopeExclusionLabels(authorized.Exclusions), ModuleVersions: make(map[string]string, len(moduleList)),
		ScopeRestrictions: report.ScopeRestrictionsFromPolicy(authorized.Policy),
		ScopeGrants:       report.ScopeGrantsFromDocument(authorized),
	}
	discoveryBudgets := discoveredHostBudgets(selectedTargets, max(0, authorized.Policy.MaxHosts-totalHosts))
	addressBudgets := resolvedAddressBudgets(selectedTargets, totalHosts, authorized.Policy.MaxHosts)
	for _, module := range moduleList {
		version := strings.TrimSpace(module.Version)
		if version == "" {
			version = "unknown"
		}
		plan.ModuleVersions[module.ID] = version
		action, ok := actionForModule(module)
		if !ok {
			return Plan{}, fmt.Errorf("module %q has no supported permission type", module.ID)
		}
		category, method := categoryAndMethod(module)
		for _, endpoint := range selectedTargets {
			if !supportsTargetKind(module, endpoint.Kind) {
				continue
			}
			ports := portsFor(action, endpoint, authorized.Policy.AllowedPorts)
			if (action == scope.ActionActive || action == scope.ActionAuthenticated) && len(selectedPorts) > 0 {
				ports = selectedPorts
			}
			if module.ID == "dns-zone-transfer" {
				if len(selectedPorts) > 0 && !hasPort(selectedPorts, 53) {
					return Plan{}, fmt.Errorf("dns-zone-transfer requires TCP port 53 in --ports")
				}
				ports = []int{53}
			}
			if module.ID == "mail-starttls-audit" {
				ports = filterMailPorts(ports)
			}
			for _, port := range ports {
				if len(plan.Tasks) >= maxPlanTasks {
					return Plan{}, fmt.Errorf("scan plan exceeds the task limit of %d; reduce targets, ports, or modules", maxPlanTasks)
				}
				task := Task{
					ModuleID: module.ID, ModuleVersion: version, ProfileID: profileID, Target: endpoint, Port: port, Action: action,
					Category: category, Method: method, PostConsent: postConsent,
					Rate:        minInt(module.RateLimit, authorized.Policy.MaxRate),
					Concurrency: authorized.Policy.MaxConcurrency, HostsRequested: totalHosts,
					Preset: preset, Timeout: time.Duration(module.Timeout), AuthorizedScope: authorized,
				}
				if module.ID == "passive-subdomain-discovery" {
					task.MaxDiscoveredHosts = discoveryBudgets[endpointKey(endpoint)]
				}
				if (module.ID == "postgres-capability" || module.ID == "postgres-inventory" || module.ID == "mysql-capability" || module.ID == "mongodb-capability" || module.ID == "panel-fingerprint" || module.ID == "http-analysis" || module.ID == "web-route-discovery" || module.ID == "network-service-audit" || isServiceAPIAdapter(module.ID)) && endpoint.Kind == target.KindDomain {
					task.MaxResolvedAddresses = addressBudgets[endpointKey(endpoint)]
				}
				task.ID = taskID(module.ID, endpoint, port)
				if _, skip := excluded[module.ID]; skip {
					task.InitialStatus = report.ExecutionBlockedDependency
					task.InitialReason = "module was explicitly excluded"
				} else if preset == "passive" && module.Activity == modules.ActivityActive {
					task.InitialStatus = report.ExecutionBlockedDependency
					task.InitialReason = "active dependency is omitted by the passive preset"
				} else if module.ID == "passive-subdomain-discovery" && task.MaxDiscoveredHosts == 0 {
					task.InitialStatus = report.ExecutionDeniedScope
					task.InitialReason = "scope max_hosts leaves no budget for discovered subdomains"
				} else if module.ID == "email-dns-audit" && endpoint.Kind != target.KindDomain {
					task.InitialStatus = report.ExecutionDeniedScope
					task.InitialReason = "email DNS policy checks require a domain target"
				} else if isServiceAPIAdapter(module.ID) && endpoint.Kind == target.KindNetwork {
					task.InitialStatus = report.ExecutionDeniedScope
					task.InitialReason = "service API checks require one explicitly selected domain or IP address"
				} else if err := authorizeTask(authorized, task); err != nil {
					task.InitialStatus = report.ExecutionDeniedScope
					task.InitialReason = err.Error()
				}
				task.Checks = plannedTaskChecks(task)
				plan.Tasks = append(plan.Tasks, task)
			}
		}
	}
	if len(plan.Tasks) == 0 {
		return Plan{}, fmt.Errorf("profile %q has no modules for the selected target kind", profileID)
	}
	attachTaskDependencies(plan.Tasks, moduleList)
	return plan, nil
}

func scopeExclusionLabels(exclusions scope.Exclusions) []string {
	result := make([]string, 0, len(exclusions.Domains)+len(exclusions.IPs)+len(exclusions.CIDRs)+len(exclusions.Ports))
	for _, domain := range exclusions.Domains {
		result = append(result, "domain:"+domain)
	}
	for _, address := range exclusions.IPs {
		result = append(result, "ip:"+address)
	}
	for _, network := range exclusions.CIDRs {
		result = append(result, "cidr:"+network)
	}
	for _, port := range exclusions.Ports {
		result = append(result, "port:"+strconv.Itoa(port))
	}
	sort.Strings(result)
	return result
}

func supportsAnySelectedTarget(module modules.Module, targets []target.Target) bool {
	for _, endpoint := range targets {
		if supportsTargetKind(module, endpoint.Kind) {
			return true
		}
	}
	return false
}

func supportsTargetKind(module modules.Module, kind target.Kind) bool {
	wanted := modules.TargetKindNetwork
	if kind == target.KindLocal {
		wanted = modules.TargetKindLocal
	}
	for _, allowed := range module.TargetKinds {
		if allowed == wanted {
			return true
		}
	}
	return false
}

func validateTargetDependencies(moduleList []modules.Module, targets []target.Target, registry *modules.Registry) error {
	for _, module := range moduleList {
		for _, endpoint := range targets {
			if !supportsTargetKind(module, endpoint.Kind) {
				continue
			}
			for _, dependencyID := range module.Dependencies {
				dependency, ok := registry.Get(dependencyID)
				if !ok || !supportsTargetKind(dependency, endpoint.Kind) {
					return fmt.Errorf("module %q dependency %q does not support target kind %q", module.ID, dependencyID, endpoint.Kind)
				}
			}
		}
	}
	return nil
}

func normalizeRequestedPorts(ports []int) ([]int, error) {
	if len(ports) == 0 {
		return nil, nil
	}
	seen := make(map[int]struct{}, len(ports))
	result := make([]int, 0, len(ports))
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return nil, fmt.Errorf("requested port must be between 1 and 65535")
		}
		if _, exists := seen[port]; exists {
			continue
		}
		seen[port] = struct{}{}
		result = append(result, port)
	}
	sort.Ints(result)
	return result, nil
}

func discoveredHostBudgets(targets []target.Target, budget int) map[string]int {
	domainTargets := make([]target.Target, 0, len(targets))
	for _, endpoint := range targets {
		if endpoint.Kind == target.KindDomain {
			domainTargets = append(domainTargets, endpoint)
		}
	}
	result := make(map[string]int, len(domainTargets))
	if len(domainTargets) == 0 || budget <= 0 {
		return result
	}
	perDomain, remainder := budget/len(domainTargets), budget%len(domainTargets)
	for i, endpoint := range domainTargets {
		share := perDomain
		if i < remainder {
			share++
		}
		result[endpointKey(endpoint)] = share
	}
	return result
}

func resolvedAddressBudgets(targets []target.Target, totalHosts, maxHosts int) map[string]int {
	domainTargets := make([]target.Target, 0, len(targets))
	for _, endpoint := range targets {
		if endpoint.Kind == target.KindDomain {
			domainTargets = append(domainTargets, endpoint)
		}
	}
	result := make(map[string]int, len(domainTargets))
	if len(domainTargets) == 0 {
		return result
	}
	extraBudget := max(0, maxHosts-totalHosts)
	perDomain, remainder := extraBudget/len(domainTargets), extraBudget%len(domainTargets)
	for index, endpoint := range domainTargets {
		share := perDomain
		if index < remainder {
			share++
		}
		result[endpointKey(endpoint)] = 1 + share
	}
	return result
}

func moduleIDSet(ids []string, registry *modules.Registry) (map[string]struct{}, error) {
	result := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, exists := result[id]; exists {
			return nil, fmt.Errorf("duplicate module ID %q", id)
		}
		if _, ok := registry.Get(id); !ok {
			return nil, fmt.Errorf("unknown module ID %q", id)
		}
		result[id] = struct{}{}
	}
	return result, nil
}

func applicableTo(module modules.Module, profileID string) bool {
	for _, profile := range module.ApplicableProfiles {
		if profile == profileID {
			return true
		}
	}
	return false
}

func normalizePlanTargets(targets []target.Target, maxHosts int) ([]target.Target, int, error) {
	if len(targets) == 0 {
		return nil, 0, fmt.Errorf("at least one target is required")
	}
	seen := make(map[string]struct{}, len(targets))
	result := make([]target.Target, 0, len(targets))
	total := 0
	for _, rawEndpoint := range targets {
		endpoint, err := canonicalizePlanTarget(rawEndpoint)
		if err != nil {
			return nil, 0, err
		}
		if strings.TrimSpace(endpoint.Host) == "" {
			return nil, 0, fmt.Errorf("target host is empty")
		}
		key := endpointKey(endpoint)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		count, err := estimatedHostCount(endpoint)
		if err != nil {
			return nil, 0, err
		}
		if count > maxHosts-total {
			return nil, 0, fmt.Errorf("target set exceeds scope max_hosts of %d", maxHosts)
		}
		total += count
		result = append(result, endpoint)
	}
	if len(result) == 0 {
		return nil, 0, fmt.Errorf("at least one target is required")
	}
	return result, total, nil
}

func canonicalizePlanTarget(endpoint target.Target) (target.Target, error) {
	if endpoint.Kind == target.KindLocal {
		if !strings.EqualFold(endpoint.Host, "local") || endpoint.Scheme != "" || endpoint.Port != 0 {
			return target.Target{}, fmt.Errorf("invalid local target")
		}
		return target.Target{Kind: target.KindLocal, Host: "local"}, nil
	}
	if endpoint.Kind != target.KindDomain && endpoint.Kind != target.KindAddress && endpoint.Kind != target.KindNetwork {
		return target.Target{}, fmt.Errorf("unsupported target kind %q", endpoint.Kind)
	}
	authority := endpoint.Host
	if endpoint.Port != 0 {
		authority = net.JoinHostPort(endpoint.Host, strconv.Itoa(endpoint.Port))
	} else if endpoint.Scheme != "" {
		if address, err := netip.ParseAddr(endpoint.Host); err == nil && address.Is6() {
			authority = "[" + endpoint.Host + "]"
		}
	}
	raw := authority
	if endpoint.Scheme != "" {
		raw = endpoint.Scheme + "://" + authority
	}
	parsed, err := target.Parse(raw)
	if err != nil || len(parsed) != 1 {
		return target.Target{}, fmt.Errorf("invalid target endpoint")
	}
	canonical := parsed[0]
	if canonical.Kind != endpoint.Kind {
		return target.Target{}, fmt.Errorf("target kind does not match its address")
	}
	return canonical, nil
}

func estimatedHostCount(endpoint target.Target) (int, error) {
	if endpoint.Kind != target.KindNetwork {
		return 1, nil
	}
	prefix, err := netip.ParsePrefix(endpoint.Host)
	if err != nil || !prefix.IsValid() {
		return 0, fmt.Errorf("invalid CIDR target %q", endpoint.Host)
	}
	count := new(big.Int).Lsh(big.NewInt(1), uint(prefix.Addr().BitLen()-prefix.Bits()))
	maxInt := int(^uint(0) >> 1)
	if !count.IsInt64() || count.Int64() > int64(maxInt) {
		return maxInt, nil
	}
	return int(count.Int64()), nil
}

func actionForModule(module modules.Module) (scope.Action, bool) {
	for _, permission := range module.Permissions {
		switch strings.ToLower(strings.TrimSpace(permission)) {
		case "database:read-only", "network:authenticated":
			return scope.ActionAuthenticated, true
		case "filesystem:read", "local:inventory":
			return scope.ActionConfigRead, true
		}
	}
	for _, permission := range module.Permissions {
		switch strings.ToLower(strings.TrimSpace(permission)) {
		case "network:passive":
			return scope.ActionPassive, true
		case "network:connect":
			return scope.ActionActive, true
		}
	}
	return "", false
}

func categoryAndMethod(module modules.Module) (string, string) {
	for _, permission := range module.Permissions {
		if permission == "filesystem:read" || permission == "local:inventory" {
			return "local_inventory", "LOCAL_READ"
		}
	}
	switch module.ID {
	case "passive-subdomain-discovery":
		return "dns", "SUBDOMAIN_DISCOVERY"
	case "dns-inventory":
		return "dns", "DNS_QUERY"
	case "dnssec-audit":
		return "dns", "DNSSEC_CHECK"
	case "dns-zone-transfer":
		return "dns", "DNS_AXFR"
	case "email-dns-audit":
		return "email", "EMAIL_DNS"
	case "mail-starttls-audit":
		return "email", "MAIL_STARTTLS_METADATA"
	case "tls-audit":
		return "tls", "TLS_HANDSHAKE"
	case "http-analysis", "panel-fingerprint":
		return "http", "HEAD"
	case "web-route-discovery", "web-parameter-validation", "authenticated-web-observation", "authenticated-object-access", "authenticated-function-access":
		return "http", "GET"
	case "web-template-audit":
		return "vulnerability", "NUCLEI_HTTP_SAFE"
	case "postgres-capability":
		return "postgresql", "PG_SSL_REQUEST"
	case "postgres-inventory":
		return "postgresql", "PG_AUTH_READONLY"
	case "mysql-capability":
		return "mysql", "MYSQL_CAPABILITY"
	case "mongodb-capability":
		return "mongodb", "MONGODB_CAPABILITY"
	case "search-api-audit":
		return "search", "SEARCH_API_GET"
	case "docker-api-audit":
		return "docker_api", "DOCKER_API_GET"
	case "kubernetes-api-audit":
		return "kubernetes_api", "KUBERNETES_API_GET"
	default:
		category := strings.SplitN(module.ID, "-", 2)[0]
		return category, strings.ToUpper(strings.ReplaceAll(module.ID, "-", "_"))
	}
}

func isServiceAPIAdapter(moduleID string) bool {
	switch moduleID {
	case "search-api-audit", "docker-api-audit", "kubernetes-api-audit":
		return true
	default:
		return false
	}
}

func portsFor(action scope.Action, endpoint target.Target, allowed []int) []int {
	if action == scope.ActionPassive || action == scope.ActionConfigRead {
		return []int{0}
	}
	port := endpoint.EffectivePort()
	if endpoint.Port != 0 {
		port = endpoint.Port
	}
	if port != 0 {
		return []int{port}
	}
	ports := append([]int(nil), allowed...)
	if len(ports) == 0 {
		ports = []int{0}
	}
	sort.Ints(ports)
	return ports
}

func filterMailPorts(ports []int) []int {
	allowed := map[int]bool{25: true, 465: true, 587: true, 110: true, 995: true, 143: true, 993: true}
	filtered := make([]int, 0, len(ports))
	for _, port := range ports {
		if allowed[port] {
			filtered = append(filtered, port)
		}
	}
	return filtered
}

func hasPort(ports []int, wanted int) bool {
	for _, port := range ports {
		if port == wanted {
			return true
		}
	}
	return false
}

func authorizeTask(authorized scope.Scope, task Task) error {
	host := task.Target.Host
	if task.Target.Kind == target.KindLocal {
		host = "127.0.0.1"
	}
	return authorized.Authorize(scope.Request{
		Host: host, Port: task.Port, Action: task.Action, Category: task.Category,
		Method: task.Method, ConfirmPost: task.PostConsent, Rate: task.Rate, Concurrency: task.Concurrency,
		HostsRequested: task.HostsRequested, At: time.Now(),
	})
}

func taskID(moduleID string, endpoint target.Target, port int) string {
	key := fmt.Sprintf("%s|%s|%s|%s|%d|%d", moduleID, endpoint.Kind, endpoint.Host, endpoint.Scheme, endpoint.Port, port)
	digest := sha256.Sum256([]byte(key))
	return moduleID + "-" + hex.EncodeToString(digest[:6])
}

func attachTaskDependencies(tasks []Task, resolved []modules.Module) {
	moduleByID := make(map[string]modules.Module, len(resolved))
	for _, module := range resolved {
		moduleByID[module.ID] = module
	}
	byModuleTarget := make(map[string][]int)
	for index, task := range tasks {
		byModuleTarget[task.ModuleID+"|"+endpointKey(task.Target)] = append(byModuleTarget[task.ModuleID+"|"+endpointKey(task.Target)], index)
	}
	for index := range tasks {
		module := moduleByID[tasks[index].ModuleID]
		for _, dependency := range module.Dependencies {
			candidates := byModuleTarget[dependency+"|"+endpointKey(tasks[index].Target)]
			matched := false
			for _, candidate := range candidates {
				if tasks[candidate].Port == 0 || tasks[candidate].Port == tasks[index].Port {
					tasks[index].Dependencies = append(tasks[index].Dependencies, tasks[candidate].ID)
					matched = true
				}
			}
			if !matched {
				for _, candidate := range candidates {
					tasks[index].Dependencies = append(tasks[index].Dependencies, tasks[candidate].ID)
				}
			}
		}
		sort.Strings(tasks[index].Dependencies)
	}
}

func endpointKey(endpoint target.Target) string {
	port := endpoint.Port
	if port == 0 {
		port = endpoint.EffectivePort()
	}
	return fmt.Sprintf("%s|%s|%s|%d", endpoint.Kind, endpoint.Host, endpoint.Scheme, port)
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}
