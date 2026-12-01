package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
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
	snapshot, err := adapter.Collector.CollectModule(ctx, task.ModuleID)
	if err != nil {
		if ctx.Err() != nil {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "local inventory collection was cancelled"}
		}
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	snapshot, encoded, err := sanitizeSnapshot(snapshot)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedParse, Reason: "local inventory could not be encoded safely"}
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
	result := scanner.ModuleResult{Status: report.ExecutionCompleted, Evidence: []report.Evidence{evidence}}
	result.Reason = sourceDegradationReason(snapshot.Sources)
	addSnapshotGraph(&result, snapshot, task.ModuleID, source, evidenceID)
	if task.ModuleID == "core-inventory" {
		statusEvidence, statusReason := adapter.coreToolEvidence(ctx, now)
		if ctx.Err() != nil {
			return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "local inventory collection was cancelled during Tool Manager status lookup"}
		}
		result.Evidence = append(result.Evidence, statusEvidence)
		if statusReason != "" {
			result.Reason = joinReason(result.Reason, statusReason)
		}
	}
	return result
}

func knownLocalModule(moduleID string) bool {
	switch moduleID {
	case "linux-inventory", "network-inventory", "proxy-inventory", "vpn-inventory", "core-inventory":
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

func (adapter Adapter) coreToolEvidence(ctx context.Context, collectedAt time.Time) (report.Evidence, string) {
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
	missing := false
	for _, id := range proxyvpn.CoreToolIDs() {
		item, ok := statuses[id]
		if failed || !ok {
			core = append(core, proxyvpn.CoreBinaryStatus{ToolID: id, Status: "unknown"})
			missing = true
			continue
		}
		version := security.Redact(item.Version)
		if len(version) > 64 {
			version = version[:64]
		}
		core = append(core, proxyvpn.CoreBinaryStatus{ToolID: id, Status: string(item.Status), Version: version})
	}
	encoded, _ := json.Marshal(core)
	encoded, _ = redactJSON(encoded)
	evidence := report.Evidence{
		ID: stableID("local-tool-status", "core-inventory"), Kind: "tool_status", SourceTool: "PENTAGRA Tool Manager",
		Summary: "Tool Manager status and bounded version metadata for selected Proxy/VPN core binaries; executable paths and raw output are omitted.",
		Content: string(encoded), CollectedAt: collectedAt, SHA256: digest(string(encoded)),
	}
	if failed || missing {
		return evidence, "Proxy/VPN Tool Manager status was unavailable for one or more binaries; unknown status is recorded explicitly"
	}
	return evidence, ""
}

func addSnapshotGraph(result *scanner.ModuleResult, snapshot audit.LocalSnapshot, moduleID, source, evidenceID string) {
	const hostID = "local-host"
	host := report.Asset{ID: hostID, Type: "host", Name: "local", Description: "local read-only inventory", Source: source, Confidence: 1, EvidenceIDs: []string{evidenceID}}
	for _, iface := range snapshot.Interfaces {
		for _, address := range iface.Addresses {
			interfaceID := stableID("local-interface", iface.Name, address)
			result.Assets = append(result.Assets, report.Asset{ID: interfaceID, Type: "network_interface", Name: security.Redact(iface.Name), Address: security.Redact(address), Description: "local interface address", Source: source, Confidence: 0.99, EvidenceIDs: []string{evidenceID}})
			result.Relations = append(result.Relations, localRelation(hostID, interfaceID, report.RelationConnectsTo, source, evidenceID, 0.99))
		}
	}
	for _, listener := range snapshot.Listeners {
		serviceID := stableID("local-listener", listener.Protocol, strconv.Itoa(listener.Port))
		host.Services = append(host.Services, report.Service{
			ID: serviceID, Port: listener.Port, Protocol: listener.Protocol, State: "listening", Name: "local listener",
			Source: source, Confidence: 0.99, EvidenceIDs: []string{evidenceID},
		})
		result.Relations = append(result.Relations, localRelation(hostID, serviceID, report.RelationExposes, source, evidenceID, 0.99))
	}
	for _, process := range snapshot.Processes {
		processID := stableID("local-process", strconv.Itoa(process.PID), process.Name, process.Binary)
		result.Assets = append(result.Assets, report.Asset{ID: processID, Type: "process", Name: security.Redact(process.Name), Description: "PID " + strconv.Itoa(process.PID), Source: source, Confidence: 0.95, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"binary": security.Redact(process.Binary), "arguments": redactStrings(process.Arguments)}})
		result.Relations = append(result.Relations, localRelation(hostID, processID, report.RelationRuns, source, evidenceID, 0.95))
	}
	for _, service := range snapshot.Services {
		serviceID := stableID("local-systemd", service.Name)
		result.Assets = append(result.Assets, report.Asset{ID: serviceID, Type: "service", Name: security.Redact(service.Name), Description: security.Redact(service.Active + "/" + service.State), Source: source, Confidence: 0.99, EvidenceIDs: []string{evidenceID}})
		result.Relations = append(result.Relations, localRelation(hostID, serviceID, report.RelationRuns, source, evidenceID, 0.99))
	}
	for _, firewall := range snapshot.Firewalls {
		result.Assets = append(result.Assets, report.Asset{ID: stableID("local-firewall", firewall.Source), Type: "firewall", Name: security.Redact(firewall.Source), Description: security.Redact(firewall.Summary), Source: source, Confidence: 0.95, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"active": firewall.Active, "rule_count": firewall.Rules}})
	}
	for _, container := range snapshot.Containers {
		containerID := stableID("local-container", container.Runtime, container.ID, container.Name)
		mounts, _ := json.Marshal(container.Mounts)
		mounts, _ = redactJSON(mounts)
		var safeMounts any
		_ = json.Unmarshal(mounts, &safeMounts)
		result.Assets = append(result.Assets, report.Asset{ID: containerID, Type: "container", Name: security.Redact(container.Name), Description: security.Redact(container.Runtime + " container " + container.State), Source: source, Confidence: 0.99, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"image": security.Redact(container.Image), "ports": security.Redact(container.Ports), "mounts": safeMounts}})
		result.Relations = append(result.Relations, localRelation(hostID, containerID, report.RelationRuns, source, evidenceID, 0.99))
	}
	for _, config := range snapshot.Configs {
		configID := stableID("local-config", config.Path)
		result.Assets = append(result.Assets, report.Asset{ID: configID, Type: "configuration", Name: security.Redact(config.Path), Description: "allowlisted service configuration metadata; values are not retained", Source: source, Confidence: 0.95, EvidenceIDs: []string{evidenceID}, Metadata: map[string]any{"mode": security.Redact(config.Mode), "size": config.Size}})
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
		result.Assets = append(result.Assets, report.Asset{ID: stableID("local-orchestrator", "kubernetes"), Type: "orchestrator", Name: "Kubernetes", Description: "local Kubernetes configuration marker present", Source: source, Confidence: 0.8, EvidenceIDs: []string{evidenceID}})
	}
	result.Assets = append([]report.Asset{host}, result.Assets...)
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
		SourceTool: source, Confidence: 0.9, Remediation: security.Redact(issue.Remediation),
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
		EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: source, Confidence: 0.9,
		Remediation: remediation,
	}, true
}

func localRelation(from, to string, kind report.RelationType, source, evidenceID string, confidence float64) report.Relation {
	return report.Relation{ID: stableID("local-relation", from, to, string(kind), evidenceID), FromID: from, ToID: to, Type: kind, Source: source, Confidence: confidence, EvidenceIDs: []string{evidenceID}}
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
