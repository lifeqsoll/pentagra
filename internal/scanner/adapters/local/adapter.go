package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"penta/internal/audit"
	"penta/internal/proxyvpn"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
	"penta/internal/tools"
)

type SourceProvider interface {
	CollectModule(context.Context, string) (audit.LocalSnapshot, error)
}

type ToolStatusProvider interface {
	StatusForIDs(context.Context, []string) ([]tools.ToolStatus, error)
}

// Adapter turns one fixed local collector module into graph-ready report data.
// Local collection is allowlisted by the provider and remains read-only.
type Adapter struct {
	Collector  SourceProvider
	ToolStatus ToolStatusProvider
	Now        func() time.Time
}

// ManagedCommandRunner executes optional native local utilities only through
// Tool Manager catalog IDs, with a bounded deadline and output buffer.
type ManagedCommandRunner struct {
	Runner  *scanner.ProcessRunner
	Timeout time.Duration
}

type processOutcomeRecorderKey struct{}

type processOutcomeRecorder struct {
	mu         sync.Mutex
	executions []report.ProcessExecution
}

func (recorder *processOutcomeRecorder) record(execution report.ProcessExecution) {
	if recorder == nil {
		return
	}
	recorder.mu.Lock()
	recorder.executions = append(recorder.executions, execution)
	recorder.mu.Unlock()
}

func (recorder *processOutcomeRecorder) snapshot() []report.ProcessExecution {
	if recorder == nil {
		return nil
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return append([]report.ProcessExecution(nil), recorder.executions...)
}

func (runner ManagedCommandRunner) Run(ctx context.Context, toolID string, args []string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if runner.Runner == nil {
		return nil, managedCommandError{status: "failed", reason: "Tool Manager process runner is unavailable."}
	}
	timeout := runner.Timeout
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 3 * time.Second
	}
	result := runner.Runner.Run(ctx, toolID, args, scanner.ProcessLimits{Timeout: timeout, MaxOutputBytes: 1 << 20})
	if recorder, ok := ctx.Value(processOutcomeRecorderKey{}).(*processOutcomeRecorder); ok {
		recorder.record(result.ReportExecution(""))
	}
	if result.Status == report.ExecutionCompleted {
		return result.Stdout, nil
	}
	if ctx.Err() != nil || result.Status == report.ExecutionCancelled {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	switch result.Status {
	case report.ExecutionSkippedMissingTool:
		return nil, managedCommandError{status: "skipped", reason: "optional local utility is not installed according to Tool Manager."}
	case report.ExecutionSkippedUnverifiedTool:
		return nil, managedCommandError{status: "skipped", reason: "Tool Manager could not verify the optional local utility."}
	case report.ExecutionFailedTimeout:
		return nil, managedCommandError{status: "failed", reason: "optional local command exceeded its execution timeout."}
	case report.ExecutionFailedOutputLimit:
		return nil, managedCommandError{status: "failed", reason: "optional local command output exceeded the configured limit."}
	case report.ExecutionFailedExit:
		return nil, managedCommandError{status: "failed", reason: "optional local command exited with a non-zero status."}
	default:
		return nil, managedCommandError{status: "failed", reason: "Tool Manager could not resolve or start the optional local command."}
	}
}

type managedCommandError struct {
	status string
	reason string
}

func (failure managedCommandError) Error() string { return failure.reason }
func (failure managedCommandError) LocalCommandOutcome() (string, string) {
	return failure.status, failure.reason
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "local inventory was cancelled before collection"}
	}
	if !knownLocalModule(task.ModuleID) {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "local inventory adapter received an unsupported module"}
	}
	if task.Target.Kind != target.KindLocal || task.Target.Host != "local" || task.Action != scope.ActionConfigRead || task.Category != "local_inventory" || task.Method != "LOCAL_READ" {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "local inventory requires a planned local read-only task"}
	}
	if err := task.AuthorizedScope.Authorize(scope.Request{
		Host: "127.0.0.1", Action: scope.ActionConfigRead, Category: "local_inventory", Method: "LOCAL_READ", HostsRequested: 1,
	}); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: security.Redact(err.Error())}
	}
	if adapter.Collector == nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "local inventory source provider is unavailable"}
	}
	processOutcomes := &processOutcomeRecorder{}
	ctx = context.WithValue(ctx, processOutcomeRecorderKey{}, processOutcomes)
	snapshot, err := adapter.Collector.CollectModule(ctx, task.ModuleID)
	if err != nil {
		if ctx.Err() != nil {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "local inventory collection was cancelled", ProcessExecutions: processOutcomes.snapshot()}
		}
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error()), ProcessExecutions: processOutcomes.snapshot()}
	}
	snapshot, encoded, err := sanitizeSnapshot(snapshot)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "local inventory could not be encoded safely", ProcessExecutions: processOutcomes.snapshot()}
	}
	now := time.Now().UTC()
	if adapter.Now != nil {
		now = adapter.Now().UTC()
	}
	evidenceID := stableID("local-evidence", task.ModuleID, task.ID, task.Target.Host)
	source := "PENTAGRA local " + task.ModuleID
	evidence := report.Evidence{
		ID: evidenceID, Kind: "local_inventory", SourceTool: source,
		Summary: fmt.Sprintf("Allowlisted local observations for %s with per-source collection status.", task.ModuleID),
		Content: encoded, CollectedAt: now, SHA256: digest(encoded),
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted, Evidence: []report.Evidence{evidence}, ProcessExecutions: processOutcomes.snapshot()}
	result.Reason = sourceDegradationReason(snapshot.Sources)
	if (task.ModuleID == "container-inventory" || task.ModuleID == "kubernetes-inventory") && result.Reason != "" {
		result.Status = report.ExecutionPartial
	}
	addSnapshotGraph(&result, snapshot, task.ModuleID, source, evidenceID)
	if task.ModuleID == "core-inventory" {
		statusEvidence, statusReason, toolSnapshots := adapter.coreToolEvidence(ctx, now)
		if ctx.Err() != nil {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "local inventory collection was cancelled during Tool Manager status lookup", ProcessExecutions: processOutcomes.snapshot()}
		}
		result.Evidence = append(result.Evidence, statusEvidence)
		result.ToolSnapshots = append(result.ToolSnapshots, toolSnapshots...)
		if statusReason != "" {
			result.Reason = joinReason(result.Reason, statusReason)
		}
	}
	return result
}

func knownLocalModule(moduleID string) bool {
	switch moduleID {
	case "linux-inventory", "network-inventory", "proxy-inventory", "vpn-inventory", "core-inventory", "container-inventory", "kubernetes-inventory":
		return true
	default:
		return false
	}
}

func sanitizeSnapshot(snapshot audit.LocalSnapshot) (audit.LocalSnapshot, string, error) {
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return audit.LocalSnapshot{}, "", err
	}
	redacted, err := redactJSON(encoded)
	if err != nil {
		return audit.LocalSnapshot{}, "", err
	}
	var safe audit.LocalSnapshot
	if err := json.Unmarshal(redacted, &safe); err != nil {
		return audit.LocalSnapshot{}, "", err
	}
	return safe, string(redacted), nil
}

func redactJSON(encoded []byte) ([]byte, error) {
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, err
	}
	switch object := value.(type) {
	case map[string]any:
		value = security.RedactMap(object)
	case []any:
		value = security.RedactMap(map[string]any{"values": object})["values"]
	}
	return json.Marshal(value)
}

func sourceDegradationReason(sources []audit.LocalSourceStatus) string {
	failed := 0
	for _, source := range sources {
		if source.Status != "completed" {
			failed++
		}
	}
	if failed == 0 {
		return ""
	}
	return fmt.Sprintf("%d local source(s) were skipped, partial, or unavailable; review source_statuses in evidence", failed)
}

func (adapter Adapter) coreToolEvidence(ctx context.Context, collectedAt time.Time) (report.Evidence, string, []report.ToolSnapshot) {
	statuses := make(map[string]tools.ToolStatus, len(proxyvpn.CoreToolIDs()))
	failed := adapter.ToolStatus == nil
	if adapter.ToolStatus != nil {
		items, err := adapter.ToolStatus.StatusForIDs(ctx, proxyvpn.CoreToolIDs())
		if err != nil {
			failed = true
		} else {
			for _, item := range items {
				if item.ToolID != "" {
					statuses[item.ToolID] = item
				}
			}
		}
	}
	core := make([]proxyvpn.CoreBinaryStatus, 0, len(proxyvpn.CoreToolIDs()))
	toolSnapshots := make([]report.ToolSnapshot, 0, len(proxyvpn.CoreToolIDs()))
	missing := false
	for _, id := range proxyvpn.CoreToolIDs() {
		item, ok := statuses[id]
		if failed || !ok {
			core = append(core, proxyvpn.CoreBinaryStatus{ToolID: id, Status: "unknown"})
			toolSnapshots = append(toolSnapshots, report.ToolSnapshot{
				ToolID: id, DisplayName: id, DetectedVersion: "unknown",
				VersionDetectionStatus: report.VersionDetectionUnknown, Availability: report.ToolAvailabilityUnknown,
				DetectionError: "tool status could not be detected", UsageStatus: report.ToolUsageNotUsed,
			})
			missing = true
			continue
		}
		version := security.Redact(item.Version)
		if len(version) > 64 {
			version = version[:64]
		}
		core = append(core, proxyvpn.CoreBinaryStatus{ToolID: id, Status: string(item.Status), Version: version})
		snapshot := report.ToolSnapshot{
			ToolID: id, DisplayName: firstToolName(item.Name, id), DetectedVersion: version,
			VersionDetectionStatus: report.VersionDetectionUnknown, Availability: report.ToolAvailabilityUnknown,
			UsageStatus: report.ToolUsageNotUsed,
		}
		switch item.Status {
		case tools.StatusInstalled:
			snapshot.Availability = report.ToolAvailabilityAvailable
			if version != "" {
				snapshot.VersionDetectionStatus = report.VersionDetectionDetected
			} else {
				snapshot.DetectedVersion = "unknown"
				snapshot.VersionDetectionStatus = report.VersionDetectionFailed
				snapshot.DetectionError = "tool version could not be detected"
			}
		case tools.StatusMissing, tools.StatusUnsupported, tools.StatusIncompatible, tools.StatusFailed:
			snapshot.Availability = report.ToolAvailabilityUnavailable
			snapshot.DetectedVersion = "unknown"
			if item.Status == tools.StatusMissing || item.Status == tools.StatusUnsupported {
				snapshot.VersionDetectionStatus = report.VersionDetectionUnknown
			} else {
				snapshot.VersionDetectionStatus = report.VersionDetectionFailed
			}
			snapshot.DetectionError = "tool is unavailable or its version could not be verified"
		default:
			snapshot.DetectedVersion = "unknown"
			snapshot.DetectionError = "tool status is unknown"
		}
		toolSnapshots = append(toolSnapshots, snapshot)
	}
	encoded, _ := json.Marshal(core)
	encoded, _ = redactJSON(encoded)
	evidence := report.Evidence{
		ID: stableID("local-tool-status", "core-inventory"), Kind: "tool_status", SourceTool: "PENTAGRA Tool Manager",
		Summary: "Tool Manager status and bounded version metadata for selected Proxy/VPN core binaries; executable paths and raw output are omitted.",
		Content: string(encoded), CollectedAt: collectedAt, SHA256: digest(string(encoded)),
	}
	if failed || missing {
		return evidence, "Proxy/VPN Tool Manager status was unavailable for one or more binaries; unknown status is recorded explicitly", toolSnapshots
	}
	return evidence, "", toolSnapshots
}

func firstToolName(name, fallback string) string {
	if strings.TrimSpace(name) == "" {
		return fallback
	}
	return security.Redact(strings.TrimSpace(name))
}

func addSnapshotGraph(result *scanner.ModuleResult, snapshot audit.LocalSnapshot, moduleID, source, evidenceID string) {
	const hostID = "local-host"
	host := report.Asset{ID: hostID, Type: "host", Name: "local", Description: "local read-only inventory", Source: source, EvidenceIDs: []string{evidenceID}}
	for _, iface := range snapshot.Interfaces {
		for _, address := range iface.Addresses {
			interfaceID := stableID("local-interface", iface.Name, address)
			result.Assets = append(result.Assets, report.Asset{ID: interfaceID, Type: "network_interface", Name: security.Redact(iface.Name), Address: security.Redact(address), Description: "local interface address", Source: source, EvidenceIDs: []string{evidenceID}})
			result.Relations = append(result.Relations, localRelation(hostID, interfaceID, report.RelationConnectsTo, source, evidenceID))
		}
	}
	for _, route := range snapshot.Routes {
		routeID := stableID("local-route", route.Family, route.Destination, route.SourcePrefix, route.Gateway, route.Interface, strconv.FormatUint(uint64(route.Metric), 10))
		description := route.Family + " route via interface " + security.Redact(route.Interface)
		if route.Gateway != "" {
			description += " through " + security.Redact(route.Gateway)
		}
		result.Assets = append(result.Assets, report.Asset{
			ID: routeID, Type: "network_route", Name: security.Redact(route.Destination), Description: description,
			Source: source, EvidenceIDs: []string{evidenceID},
			Metadata: map[string]any{
				"family": route.Family, "destination": security.Redact(route.Destination), "gateway": security.Redact(route.Gateway),
				"source_prefix": security.Redact(route.SourcePrefix), "interface": security.Redact(route.Interface), "metric": route.Metric,
			},
		})
		result.Relations = append(result.Relations, localRelation(hostID, routeID, report.RelationRoutesTo, source, evidenceID))
	}
	for _, listener := range snapshot.Listeners {
		serviceID := stableID("local-listener", listener.Protocol, strconv.Itoa(listener.Port))
		host.Services = append(host.Services, report.Service{
			ID: serviceID, Port: listener.Port, Protocol: listener.Protocol, State: "listening", Name: "local listener",
			Source: source, EvidenceIDs: []string{evidenceID},
		})
		result.Relations = append(result.Relations, localRelation(hostID, serviceID, report.RelationExposes, source, evidenceID))
	}
	for _, process := range snapshot.Processes {
		processID := stableID("local-process", strconv.Itoa(process.PID), process.Name, process.Binary)
		result.Assets = append(result.Assets, report.Asset{ID: processID, Type: "process", Name: security.Redact(process.Name), Description: "PID " + strconv.Itoa(process.PID), Source: source, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"binary": security.Redact(process.Binary), "arguments": redactStrings(process.Arguments)}})
		result.Relations = append(result.Relations, localRelation(hostID, processID, report.RelationRuns, source, evidenceID))
	}
	for _, service := range snapshot.Services {
		serviceID := stableID("local-systemd", service.Name)
		result.Assets = append(result.Assets, report.Asset{ID: serviceID, Type: "service", Name: security.Redact(service.Name), Description: security.Redact(service.Active + "/" + service.State), Source: source, EvidenceIDs: []string{evidenceID}})
		result.Relations = append(result.Relations, localRelation(hostID, serviceID, report.RelationRuns, source, evidenceID))
	}
	for _, firewall := range snapshot.Firewalls {
		result.Assets = append(result.Assets, report.Asset{ID: stableID("local-firewall", firewall.Source), Type: "firewall", Name: security.Redact(firewall.Source), Description: security.Redact(firewall.Summary), Source: source, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"active": firewall.Active, "rule_count": firewall.Rules}})
	}
	for _, container := range snapshot.Containers {
		containerID := stableID("local-container", container.Runtime, container.ID, container.Name)
		mounts, _ := json.Marshal(container.Mounts)
		mounts, _ = redactJSON(mounts)
		var safeMounts any
		_ = json.Unmarshal(mounts, &safeMounts)
		result.Assets = append(result.Assets, report.Asset{ID: containerID, Type: "container", Name: security.Redact(container.Name), Description: security.Redact(container.Runtime + " container " + container.State), Source: source, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{
			"image": security.Redact(container.Image), "ports": security.Redact(container.Ports), "mounts": safeMounts,
			"inspected": container.Inspected, "privileged": container.Privileged,
			"host_pid": container.HostPID, "host_network": container.HostNetwork,
			"runs_as_root": container.RunsAsRoot, "writable_rootfs": container.WritableRootFS,
			"unconfined_security_profile": container.UnconfinedSecurityProfile,
			"dangerous_capabilities":      container.DangerousCapabilities,
			"published_on_all_interfaces": container.PublishedOnAllInterfaces,
		}})
		result.Relations = append(result.Relations, localRelation(hostID, containerID, report.RelationRuns, source, evidenceID))
		if moduleID == "container-inventory" && container.Inspected {
			addContainerFindings(result, container, containerID, evidenceID, moduleID, source)
		}
	}
	for _, config := range snapshot.Configs {
		configID := stableID("local-config", config.Path)
		result.Assets = append(result.Assets, report.Asset{ID: configID, Type: "configuration", Name: security.Redact(config.Path), Description: "allowlisted service configuration metadata; values are not retained", Source: source, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"mode": security.Redact(config.Mode), "size": config.Size}})
		for _, issue := range config.Issues {
			result.Findings = append(result.Findings, localFinding(config.Path, issue, hostID, evidenceID, moduleID, source))
		}
	}
	for _, check := range snapshot.Postgres {
		if finding, ok := postgresFinding(check, hostID, evidenceID, moduleID, source); ok {
			result.Findings = append(result.Findings, finding)
		}
	}
	if snapshot.Kubernetes {
		result.Assets = append(result.Assets, report.Asset{ID: stableID("local-orchestrator", "kubernetes"), Type: "orchestrator", Name: "Kubernetes", Description: "local Kubernetes configuration marker present", Source: source, EvidenceIDs: []string{evidenceID}})
	}
	for _, workload := range snapshot.KubernetesWorkloads {
		workloadID := stableID("local-kubernetes-workload", workload.Kind, workload.Namespace, workload.Name)
		workloadName := security.Redact(workload.Namespace + "/" + workload.Name)
		result.Assets = append(result.Assets, report.Asset{ID: workloadID, Type: "kubernetes_workload", Name: workloadName, Description: security.Redact(workload.Kind + " from local static manifests"), Source: source, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{
			"host_pid": workload.HostPID, "host_network": workload.HostNetwork, "host_ipc": workload.HostIPC,
		}})
		result.Relations = append(result.Relations, localRelation(hostID, workloadID, report.RelationRuns, source, evidenceID))
		if moduleID == "kubernetes-inventory" {
			addKubernetesWorkloadFindings(result, workload, workloadID, evidenceID, source)
		}
		for _, container := range workload.Containers {
			containerID := stableID("local-kubernetes-container", workload.Kind, workload.Namespace, workload.Name, container.Name)
			result.Assets = append(result.Assets, report.Asset{ID: containerID, Type: "kubernetes_container", Name: security.Redact(container.Name), Description: "container in " + workloadName, Source: source, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{
				"image": security.Redact(container.Image), "privileged": container.Privileged,
				"runs_as_root": container.RunsAsRoot, "allow_privilege_escalation": container.AllowPrivilegeEscalation,
				"writable_rootfs": container.WritableRootFS, "unconfined_security_profile": container.UnconfinedSecurityProfile,
				"dangerous_capabilities": container.DangerousCapabilities, "host_ports": container.HostPorts, "mounts": container.Mounts,
			}})
			result.Relations = append(result.Relations, localRelation(workloadID, containerID, report.RelationRuns, source, evidenceID))
			if moduleID == "kubernetes-inventory" {
				addKubernetesContainerFindings(result, workload, container, containerID, evidenceID, source)
			}
		}
	}
	result.Assets = append([]report.Asset{host}, result.Assets...)
}

func addKubernetesWorkloadFindings(result *scanner.ModuleResult, workload audit.LocalKubernetesWorkload, workloadID, evidenceID, source string) {
	name := security.Redact(workload.Namespace + "/" + workload.Name)
	add := func(rule, title, detail, severity, remediation string) {
		result.Findings = append(result.Findings, report.Finding{
			ID:    stableID("kubernetes-finding", workload.Kind, workload.Namespace, workload.Name, rule),
			Title: title, Description: detail, Rationale: detail, Category: "kubernetes_configuration", Severity: severity,
			Asset: workloadID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: source, Remediation: remediation,
		})
	}
	if workload.HostPID {
		add("host-pid", "Kubernetes workload shares the host PID namespace", fmt.Sprintf("The local %s manifest for %s sets hostPID=true.", workload.Kind, name), "high", "Disable hostPID unless the workload has a documented host-level monitoring requirement.")
	}
	if workload.HostNetwork {
		add("host-network", "Kubernetes workload shares the host network namespace", fmt.Sprintf("The local %s manifest for %s sets hostNetwork=true.", workload.Kind, name), "medium", "Use a dedicated pod network and expose only required service ports.")
	}
	if workload.HostIPC {
		add("host-ipc", "Kubernetes workload shares the host IPC namespace", fmt.Sprintf("The local %s manifest for %s sets hostIPC=true.", workload.Kind, name), "medium", "Disable hostIPC unless the workload has a documented host-level IPC requirement.")
	}
}

func addKubernetesContainerFindings(result *scanner.ModuleResult, workload audit.LocalKubernetesWorkload, container audit.LocalKubernetesContainer, containerID, evidenceID, source string) {
	name := security.Redact(workload.Namespace + "/" + workload.Name + ":" + container.Name)
	add := func(rule, title, detail, severity, remediation string) {
		result.Findings = append(result.Findings, report.Finding{
			ID:    stableID("kubernetes-finding", workload.Kind, workload.Namespace, workload.Name, container.Name, rule),
			Title: title, Description: detail, Rationale: detail, Category: "kubernetes_configuration", Severity: severity,
			Asset: containerID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: source, Remediation: remediation,
		})
	}
	if container.Privileged {
		add("privileged", "Kubernetes container runs privileged", fmt.Sprintf("The local manifest for %s sets privileged=true.", name), "high", "Remove privileged mode and grant only the specific capabilities and device access the workload requires.")
	}
	if container.RunsAsRoot {
		add("root-user", "Kubernetes container explicitly runs as UID 0", fmt.Sprintf("The local manifest for %s sets runAsUser=0.", name), "medium", "Configure a dedicated non-root UID when the application supports it.")
	}
	if container.AllowPrivilegeEscalation {
		add("allow-privilege-escalation", "Kubernetes container allows privilege escalation", fmt.Sprintf("The local manifest for %s sets allowPrivilegeEscalation=true.", name), "medium", "Set allowPrivilegeEscalation=false unless escalation is required and explicitly approved.")
	}
	if container.WritableRootFS != nil && *container.WritableRootFS {
		add("writable-rootfs", "Kubernetes container root filesystem is writable", fmt.Sprintf("The local manifest for %s sets readOnlyRootFilesystem=false.", name), "low", "Set readOnlyRootFilesystem=true and provide explicit writable volumes for required data.")
	}
	if container.UnconfinedSecurityProfile {
		add("unconfined-profile", "Kubernetes container uses an unconfined seccomp profile", fmt.Sprintf("The local manifest for %s sets seccompProfile.type=Unconfined.", name), "high", "Use the RuntimeDefault seccomp profile or a narrowly reviewed custom profile.")
	}
	for _, capability := range container.DangerousCapabilities {
		add("capability-"+strings.ToLower(capability), "Kubernetes container adds dangerous capability: "+capability, fmt.Sprintf("The local manifest for %s adds Linux capability %s.", name, capability), "high", "Remove the added capability unless the workload has a documented need.")
	}
	for _, port := range container.HostPorts {
		add(fmt.Sprintf("host-port-%d", port), "Kubernetes container binds a host port", fmt.Sprintf("The local manifest for %s publishes host port %d.", name, port), "medium", "Avoid hostPort where possible; expose the workload through a scoped Service or ingress policy instead.")
	}
	for index, mount := range container.Mounts {
		if mount.RuntimeSocket {
			add(fmt.Sprintf("runtime-socket-%d", index), "Kubernetes container mounts a container runtime socket", fmt.Sprintf("The local manifest for %s mounts a host runtime socket; the host path is omitted from evidence.", name), "high", "Remove the runtime socket mount or use a narrowly scoped proxy if orchestration access is required.")
			continue
		}
		severity := "medium"
		access := "read-only"
		if mount.ReadWrite {
			severity, access = "high", "writable"
		}
		if mount.Sensitive {
			add(fmt.Sprintf("sensitive-hostpath-%d", index), "Kubernetes container mounts a sensitive host path", fmt.Sprintf("The local manifest for %s has a %s sensitive hostPath mount; the host path is omitted from evidence.", name, access), severity, "Remove broad hostPath mounts and expose only the minimum required files with read-only access.")
		} else {
			add(fmt.Sprintf("hostpath-%d", index), "Kubernetes container mounts a host path", fmt.Sprintf("The local manifest for %s has a %s hostPath mount; the host path is omitted from evidence.", name, access), severity, "Prefer a managed volume. If hostPath is required, make it read-only and restrict it to a dedicated path.")
		}
	}
}

func addContainerFindings(result *scanner.ModuleResult, container audit.LocalContainer, containerID, evidenceID, moduleID, source string) {
	add := func(rule, title, observation, severity, remediation string) {
		result.Findings = append(result.Findings, report.Finding{
			ID:    stableID("container-finding", moduleID, container.Runtime, container.ID, rule),
			Title: title, Description: observation, Rationale: observation,
			Category: "container_configuration", Severity: severity, Asset: containerID,
			EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: source, Remediation: remediation,
		})
	}
	name := security.Redact(container.Name)
	if name == "" {
		name = "unnamed container"
	}
	if container.Privileged {
		add("privileged", "Container runs in privileged mode", fmt.Sprintf("%s reports privileged mode enabled for %s.", container.Runtime, name), "high", "Remove privileged mode and grant only the specific capabilities and device access the workload requires.")
	}
	if container.HostPID {
		add("host-pid", "Container shares the host PID namespace", fmt.Sprintf("%s reports host PID namespace mode for %s.", container.Runtime, name), "high", "Use a private PID namespace unless host process visibility is explicitly required and approved.")
	}
	if container.HostNetwork {
		add("host-network", "Container shares the host network namespace", fmt.Sprintf("%s reports host network namespace mode for %s.", container.Runtime, name), "medium", "Use an isolated container network and publish only the required ports.")
	}
	if container.RunsAsRoot {
		add("root-user", "Container explicitly runs as the root user", fmt.Sprintf("%s reports user root for %s.", container.Runtime, name), "medium", "Configure a dedicated non-root user in the image or runtime when the application supports it.")
	}
	if container.WritableRootFS != nil && *container.WritableRootFS {
		add("writable-rootfs", "Container root filesystem is writable", fmt.Sprintf("%s reports a writable root filesystem for %s, which can allow runtime changes to persist for the lifetime of the container.", container.Runtime, name), "low", "Use a read-only root filesystem and provide explicit writable volumes for required application data.")
	}
	for _, capability := range container.DangerousCapabilities {
		add("capability-"+strings.ToLower(capability), "Container adds dangerous capability: "+capability, fmt.Sprintf("%s adds Linux capability %s to %s, expanding the container's kernel access.", container.Runtime, capability, name), "high", "Remove the added capability unless the workload has a documented need; prefer the smallest capability set.")
	}
	if container.UnconfinedSecurityProfile {
		add("unconfined-profile", "Container uses an unconfined security profile", fmt.Sprintf("%s reports seccomp or AppArmor set to unconfined for %s.", container.Runtime, name), "high", "Use the runtime's default seccomp and AppArmor profiles or a narrowly reviewed custom profile.")
	}
	for index, mount := range container.Mounts {
		if mount.RuntimeSocket {
			title := "Container mounts a container runtime socket"
			if mount.ReadWrite {
				title = "Container has writable access to a container runtime socket"
			}
			add(fmt.Sprintf("runtime-socket-%d", index), title, fmt.Sprintf("%s reports a runtime socket mount in %s; the mounted socket may expose host-level runtime operations and host paths are omitted from evidence.", container.Runtime, name), "high", "Remove the runtime socket mount. If orchestration access is required, use a restricted API proxy with narrowly scoped permissions.")
			continue
		}
		if mount.Sensitive {
			severity := "medium"
			access := "read-only"
			if mount.ReadWrite {
				severity, access = "high", "writable"
			}
			add(fmt.Sprintf("sensitive-mount-%d", index), "Container mounts a sensitive host path", fmt.Sprintf("%s reports a %s sensitive host mount in %s; the host path is omitted from evidence.", container.Runtime, access, name), severity, "Remove broad host mounts and expose only the minimum required files or directories with read-only access.")
		}
	}
	if container.PublishedOnAllInterfaces {
		add("wildcard-publish", "Container publishes a port on all network interfaces", fmt.Sprintf("%s reports a container port published on wildcard host interfaces for %s.", container.Runtime, name), "medium", "Bind published ports to the intended interface or restrict access with host firewall rules.")
	}
}

func localFinding(path string, issue audit.LocalConfigIssue, hostID, evidenceID, moduleID, source string) report.Finding {
	description := issue.Description
	if description == "" {
		description = issue.Title
	}
	return report.Finding{
		ID: stableID("local-finding", moduleID, path, issue.ID), Title: security.Redact(issue.Title),
		Description: security.Redact(description), Rationale: security.Redact(description), Category: "local_configuration",
		Severity: issue.Severity, Asset: hostID, EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID},
		SourceTool: source, Remediation: security.Redact(issue.Remediation),
	}
}

func postgresFinding(check audit.LocalPostgresCheck, hostID, evidenceID, moduleID, source string) (report.Finding, bool) {
	severity, title, description, remediation := "", "", "", ""
	switch {
	case check.Status == "review":
		severity = "medium"
		if strings.Contains(check.Path, "server.key") {
			severity = "high"
		}
		title = "PostgreSQL local path permissions need review"
		description = fmt.Sprintf("%s has mode %s: %s.", check.Path, check.Mode, check.Reason)
		remediation = "Restrict PostgreSQL data, key, WAL, backup, and configuration paths to the database service account and authorized administrators."
	case check.Path == "environment:PGPASSWORD" && check.Status == "present":
		severity = "low"
		title = "PostgreSQL password is present in the process environment"
		description = "PGPASSWORD is set in the current process environment. Its value was not collected."
		remediation = "Prefer a protected password file or secret provider and limit environment inheritance for database client processes."
	case check.Path == "environment:PGPASSFILE" && check.Status == "present":
		severity = "informational"
		title = "PostgreSQL password-file override is configured"
		description = "PGPASSFILE is set. Its value and target path were not collected."
		remediation = "Review the configured password file separately and restrict its path and permissions."
	case check.Path == "~/.pgpass" && check.Status == "present":
		severity = "informational"
		title = "PostgreSQL password file is present"
		description = "The current user's ~/.pgpass exists. Its credential values were not collected."
		remediation = "Keep the file limited to the intended client account and ensure it uses mode 0600."
	default:
		return report.Finding{}, false
	}
	return report.Finding{
		ID: stableID("local-finding", moduleID, check.Path, check.Status), Title: title, Description: description,
		Rationale: description, Category: "local_configuration", Severity: severity, Asset: hostID,
		EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: source,
		Remediation: remediation,
	}, true
}

func localRelation(from, to string, kind report.RelationType, source, evidenceID string) report.Relation {
	return report.Relation{ID: stableID("local-relation", from, to, string(kind), evidenceID), FromID: from, ToID: to, Type: kind, Source: source, EvidenceIDs: []string{evidenceID}}
}

func redactStrings(values []string) []string {
	result := make([]string, len(values))
	for index, value := range values {
		result[index] = security.Redact(value)
	}
	return result
}

func stableID(prefix string, values ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return prefix + "-" + hex.EncodeToString(hash[:8])
}

func digest(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

func joinReason(first, second string) string {
	if first == "" {
		return second
	}
	if second == "" {
		return first
	}
	return first + "; " + second
}
