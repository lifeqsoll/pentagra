package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/security"
)

const (
	maxLocalCommandBytes  = 1 << 20
	maxLocalConfigBytes   = 128 << 10
	maxLocalProcesses     = 512
	maxLocalContainers    = 128
	maxContainerInspects  = 32
	containerInspectBatch = 8
)

var (
	localMajorVersionRE = regexp.MustCompile(`^[0-9]{1,2}$`)
	localNumericPIDRE   = regexp.MustCompile(`^[0-9]+$`)
	localContainerIDRE  = regexp.MustCompile(`^[a-fA-F0-9]{12,64}$`)
	localConfigPaths    = map[string]struct{}{
		"etc/ssh/sshd_config": {}, "etc/nginx/nginx.conf": {}, "etc/apache2/apache2.conf": {},
		"etc/haproxy/haproxy.cfg": {}, "etc/postgresql/postgresql.conf": {},
		"etc/mysql/my.cnf": {}, "etc/my.cnf": {}, "etc/xray/config.json": {},
		"etc/sing-box/config.json": {}, "etc/hysteria/config.yaml": {},
		"etc/wireguard/wg0.conf": {}, "etc/ufw/ufw.conf": {}, "etc/nftables.conf": {},
		"etc/firewalld/firewalld.conf": {}, "etc/pgsql/postgresql.conf": {},
		"etc/openvpn/server.conf": {}, "etc/strongswan.conf": {}, "etc/ipsec.conf": {},
		"etc/ipsec.secrets": {},
	}
)

type LocalCommandRunner interface {
	Run(context.Context, string, []string) ([]byte, error)
}

type ExecLocalCommandRunner struct {
	Timeout time.Duration
}

func (runner ExecLocalCommandRunner) Run(ctx context.Context, name string, args []string) ([]byte, error) {
	timeout := runner.Timeout
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 3 * time.Second
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(commandCtx, name, args...)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "LANG=C", "LC_ALL=C"}
	stdout := &boundedLocalBuffer{limit: maxLocalCommandBytes}
	stderr := &boundedLocalBuffer{limit: 8192}
	command.Stdout = stdout
	command.Stderr = stderr
	err := command.Run()
	if stdout.exceeded || stderr.exceeded {
		return nil, errLocalOutputLimit
	}
	if commandCtx.Err() != nil {
		return nil, commandCtx.Err()
	}
	if err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

var errLocalOutputLimit = errors.New("local command output limit exceeded")

type boundedLocalBuffer struct {
	bytes.Buffer
	limit    int
	exceeded bool
}

func (buffer *boundedLocalBuffer) Write(data []byte) (int, error) {
	remaining := buffer.limit - buffer.Len()
	if remaining <= 0 {
		buffer.exceeded = true
		return len(data), nil
	}
	if len(data) > remaining {
		buffer.exceeded = true
		_, _ = buffer.Buffer.Write(data[:remaining])
		return len(data), nil
	}
	return buffer.Buffer.Write(data)
}

func localSourceStatus(snapshot *LocalSnapshot, source, status, reason string) {
	for index := range snapshot.Sources {
		if snapshot.Sources[index].Source == source {
			snapshot.Sources[index] = LocalSourceStatus{Source: source, Status: status, Reason: reason}
			if status != "completed" && reason != "" {
				snapshot.Limitations = append(snapshot.Limitations, source+": "+reason)
			}
			return
		}
	}
	snapshot.Sources = append(snapshot.Sources, LocalSourceStatus{Source: source, Status: status, Reason: reason})
	if status != "completed" && reason != "" {
		snapshot.Limitations = append(snapshot.Limitations, source+": "+reason)
	}
}

func collectLinuxExtended(ctx context.Context, source fs.FS, commands LocalCommandRunner, home string, snapshot *LocalSnapshot) error {
	if commands == nil {
		commands = ExecLocalCommandRunner{}
	}
	if err := collectLocalProcesses(ctx, source, snapshot); err != nil {
		return err
	}
	collectSystemd(ctx, commands, snapshot)
	collectFirewalls(ctx, commands, snapshot)
	collectContainers(ctx, commands, snapshot)
	collectKubernetesPresence(source, snapshot)
	if err := collectAllowlistedConfigs(ctx, source, snapshot); err != nil {
		return err
	}
	collectPostgresLocal(ctx, source, home, snapshot)
	return ctx.Err()
}

type localExtendedOptions struct {
	processes  bool
	systemd    bool
	firewalls  bool
	containers bool
	kubernetes bool
	configs    []string
	postgres   bool
}

func collectLinuxModuleSources(ctx context.Context, source fs.FS, commands LocalCommandRunner, home string, snapshot *LocalSnapshot, options localExtendedOptions) error {
	if commands == nil {
		commands = ExecLocalCommandRunner{}
	}
	if options.processes {
		if err := collectLocalProcesses(ctx, source, snapshot); err != nil {
			return err
		}
	}
	if options.systemd {
		collectSystemd(ctx, commands, snapshot)
	}
	if options.firewalls {
		collectFirewalls(ctx, commands, snapshot)
	}
	if options.containers {
		collectContainers(ctx, commands, snapshot)
	}
	if options.kubernetes {
		collectKubernetesPresence(source, snapshot)
	}
	if options.configs != nil {
		if err := collectAllowlistedConfigPaths(ctx, source, snapshot, options.configs); err != nil {
			return err
		}
	}
	if options.postgres {
		collectPostgresLocal(ctx, source, home, snapshot)
	}
	return ctx.Err()
}

func collectLocalProcesses(ctx context.Context, source fs.FS, snapshot *LocalSnapshot) error {
	entries, err := fs.ReadDir(source, "proc")
	if err != nil {
		localSourceStatus(snapshot, "processes", "skipped", "procfs process metadata was unavailable.")
		return nil
	}
	partial := false
	for _, entry := range entries {
		if len(snapshot.Processes) >= maxLocalProcesses {
			partial = true
			break
		}
		if !entry.IsDir() || !localNumericPIDRE.MatchString(entry.Name()) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		base := "proc/" + entry.Name()
		comm, commErr := readBounded(source, base+"/comm", 4096)
		cmdline, cmdErr := readBounded(source, base+"/cmdline", 64<<10)
		if commErr != nil && cmdErr != nil {
			partial = true
			continue
		}
		name := strings.TrimSpace(string(comm))
		args := splitProcessArguments(cmdline)
		if name == "" && len(args) > 0 {
			name = filepath.Base(args[0])
		}
		if name == "" {
			continue
		}
		binary := ""
		if len(args) > 0 {
			binary = security.Redact(args[0])
		}
		pid, _ := strconv.Atoi(entry.Name())
		snapshot.Processes = append(snapshot.Processes, LocalProcess{
			PID: pid, Name: boundedLocalValue(name, 128), Binary: boundedLocalValue(binary, 1024),
			Arguments: redactProcessArguments(args),
		})
	}
	sort.Slice(snapshot.Processes, func(i, j int) bool { return snapshot.Processes[i].PID < snapshot.Processes[j].PID })
	if partial {
		localSourceStatus(snapshot, "processes", "partial", "Some process entries were unreadable or the record limit was reached.")
	} else {
		localSourceStatus(snapshot, "processes", "completed", "")
	}
	return nil
}

func splitProcessArguments(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	fields := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
	result := make([]string, 0, min(len(fields), 128))
	for _, field := range fields {
		if len(result) >= 128 {
			break
		}
		result = append(result, field)
	}
	return result
}

func redactProcessArguments(args []string) []string {
	result := make([]string, 0, len(args))
	redactNext := false
	for _, arg := range args {
		if redactNext {
			result = append(result, "[REDACTED]")
			redactNext = false
			continue
		}
		if redactedArg, ok := redactAttachedProcessSecret(arg); ok {
			result = append(result, redactedArg)
			continue
		}
		if key, _, found := strings.Cut(arg, "="); found {
			if localSensitiveArg(key) {
				result = append(result, key+"=[REDACTED]")
				continue
			}
		}
		result = append(result, security.Redact(arg))
		if localSensitiveArg(arg) {
			redactNext = true
		}
	}
	return result
}

func redactAttachedProcessSecret(arg string) (string, bool) {
	if len(arg) > 2 && strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && localSensitiveArg(arg[:2]) {
		return arg[:2] + "[REDACTED]", true
	}
	return "", false
}

func localSensitiveArg(value string) bool {
	value = strings.ToLower(strings.TrimLeft(strings.TrimSpace(value), "-"))
	value = strings.NewReplacer("_", "", "-", "").Replace(value)
	if value == "p" || value == "a" || value == "w" || value == "k" || value == "key" || value == "pass" || value == "pwd" {
		return true
	}
	for _, marker := range []string{"password", "passwd", "passphrase", "secret", "token", "apikey", "privatekey", "encryptionkey", "publickey", "clientkey", "hostkey", "sshkey", "tlskey", "signingkey", "keyfile", "keymaterial", "uuid", "credential", "subscription", "authorization", "auth"} {
		if strings.Contains(value, marker) {
			return true
		}
	}
	return false
}

func collectSystemd(ctx context.Context, commands LocalCommandRunner, snapshot *LocalSnapshot) {
	output, err := commands.Run(ctx, "systemctl", []string{"list-units", "--type=service", "--all", "--no-legend", "--no-pager", "--plain"})
	if err != nil {
		localSourceStatus(snapshot, "systemd", localCommandStatus(err), localCommandReason(err))
		return
	}
	snapshot.Services = parseSystemdServices(output)
	localSourceStatus(snapshot, "systemd", "completed", "")
}

func parseSystemdServices(data []byte) []LocalService {
	services := make([]LocalService, 0)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 4 || !strings.HasSuffix(fields[0], ".service") || fields[0] == "UNIT" {
			continue
		}
		service := LocalService{Name: boundedLocalValue(fields[0], 256), Load: boundedLocalValue(fields[1], 32), Active: boundedLocalValue(fields[2], 32), State: boundedLocalValue(fields[3], 32)}
		if len(fields) > 4 {
			service.Description = boundedLocalValue(strings.Join(fields[4:], " "), 512)
		}
		services = append(services, service)
		if len(services) >= maxLocalRecords {
			break
		}
	}
	sort.Slice(services, func(i, j int) bool { return services[i].Name < services[j].Name })
	return services
}

func collectFirewalls(ctx context.Context, commands LocalCommandRunner, snapshot *LocalSnapshot) {
	checks := []struct {
		name   string
		source string
		args   []string
	}{
		{"nft", "firewall/nftables", []string{"-j", "list", "ruleset"}},
		{"iptables-save", "firewall/iptables", nil},
		{"ip6tables-save", "firewall/ip6tables", nil},
		{"ufw", "firewall/ufw", []string{"status", "verbose"}},
		{"firewall-cmd", "firewall/firewalld", []string{"--state"}},
	}
	for _, check := range checks {
		if err := ctx.Err(); err != nil {
			localSourceStatus(snapshot, check.source, "failed", "collection was cancelled.")
			continue
		}
		output, err := commands.Run(ctx, check.name, check.args)
		if err != nil {
			localSourceStatus(snapshot, check.source, localCommandStatus(err), localCommandReason(err))
			continue
		}
		state, valid := parseFirewallState(check.source, output)
		if !valid {
			localSourceStatus(snapshot, check.source, "failed", "firewall output could not be parsed.")
			continue
		}
		snapshot.Firewalls = append(snapshot.Firewalls, state)
		localSourceStatus(snapshot, check.source, "completed", "")
	}
}

func parseFirewallState(source string, data []byte) (FirewallState, bool) {
	state := FirewallState{Source: source}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return state, false
	}
	switch source {
	case "firewall/nftables":
		var value struct {
			Nftables []map[string]json.RawMessage `json:"nftables"`
		}
		if json.Unmarshal(data, &value) != nil || value.Nftables == nil {
			return state, false
		}
		tables, chains, rules := 0, 0, 0
		for _, entry := range value.Nftables {
			if _, ok := entry["table"]; ok {
				tables++
			}
			if _, ok := entry["chain"]; ok {
				chains++
			}
			if _, ok := entry["rule"]; ok {
				rules++
			}
		}
		state.Rules = rules
		state.Active = rules > 0
		state.Summary = fmt.Sprintf("%d table(s), %d chain(s), %d rule(s)", tables, chains, rules)
	case "firewall/iptables", "firewall/ip6tables":
		chains, rules, restrictivePolicy := 0, 0, false
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, ":") {
				chains++
				fields := strings.Fields(line)
				if len(fields) > 1 && !strings.EqualFold(fields[1], "ACCEPT") && !strings.EqualFold(fields[1], "-") {
					restrictivePolicy = true
				}
			}
			if strings.HasPrefix(line, "-A ") {
				rules++
			}
		}
		state.Rules = rules
		state.Active = rules > 0 || restrictivePolicy
		state.Summary = fmt.Sprintf("%d chain(s), %d rule(s), restrictive default policy: %t", chains, rules, restrictivePolicy)
	case "firewall/ufw":
		lines := strings.Split(text, "\n")
		for _, line := range lines {
			lower := strings.ToLower(strings.TrimSpace(line))
			if strings.HasPrefix(lower, "status:") {
				state.Active = strings.Contains(lower, "active")
			}
			if strings.Contains(lower, "allow") || strings.Contains(lower, "deny") || strings.Contains(lower, "reject") || strings.Contains(lower, "limit") {
				state.Rules++
			}
		}
		state.Summary = firewallSummaryLines(lines)
	case "firewall/firewalld":
		state.Active = strings.EqualFold(text, "running")
		state.Summary = "firewalld " + boundedLocalValue(text, 32)
	default:
		return state, false
	}
	return state, true
}

func firewallSummaryLines(lines []string) string {
	values := make([]string, 0, 3)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "status:") || strings.HasPrefix(lower, "default:") || strings.HasPrefix(lower, "logging:") {
			values = append(values, boundedLocalValue(trimmed, 160))
		}
	}
	return strings.Join(values, "; ")
}

func collectContainers(ctx context.Context, commands LocalCommandRunner, snapshot *LocalSnapshot) {
	collectContainerRuntime(ctx, commands, snapshot, "docker", []string{"--host", "unix:///var/run/docker.sock", "ps", "--all", "--no-trunc", "--format", "{{json .}}"})
	collectContainerRuntime(ctx, commands, snapshot, "podman", []string{"--remote=false", "ps", "--all", "--no-trunc", "--format=json"})
}

func collectContainerRuntime(ctx context.Context, commands LocalCommandRunner, snapshot *LocalSnapshot, runtimeName string, args []string) {
	sourceName := "containers/" + runtimeName
	output, err := commands.Run(ctx, runtimeName, args)
	if err != nil {
		localSourceStatus(snapshot, sourceName, localCommandStatus(err), localCommandReason(err))
		return
	}
	containers, ok := parseContainerList(output)
	if !ok {
		localSourceStatus(snapshot, sourceName, "failed", "container runtime output could not be parsed.")
		return
	}
	if len(containers) > maxLocalContainers {
		containers = containers[:maxLocalContainers]
	}
	partial := false
	for index := range containers {
		container := &containers[index]
		container.Runtime = runtimeName
		container.PublishedOnAllInterfaces = publishedPortsOnAllInterfaces(container.Ports)
		if index >= maxContainerInspects || container.ID == "" {
			partial = true
		}
	}
	inspectable := make([]int, 0, min(len(containers), maxContainerInspects))
	for index := range containers {
		if index >= maxContainerInspects {
			break
		}
		if containers[index].ID != "" {
			inspectable = append(inspectable, index)
		}
	}
	for start := 0; start < len(inspectable); start += containerInspectBatch {
		end := min(start+containerInspectBatch, len(inspectable))
		indexes := inspectable[start:end]
		inspectArgs := make([]string, 0, len(indexes)+3)
		if runtimeName == "docker" {
			inspectArgs = append(inspectArgs, "--host", "unix:///var/run/docker.sock")
		} else {
			inspectArgs = append(inspectArgs, "--remote=false")
		}
		inspectArgs = append(inspectArgs, "inspect")
		ids := make([]string, 0, len(indexes))
		for _, index := range indexes {
			ids = append(ids, containers[index].ID)
			inspectArgs = append(inspectArgs, containers[index].ID)
		}
		inspect, inspectErr := commands.Run(ctx, runtimeName, inspectArgs)
		if inspectErr != nil {
			partial = true
			continue
		}
		metadata, parsed := parseContainerInspectBatch(inspect, ids)
		if !parsed {
			partial = true
			continue
		}
		for _, index := range indexes {
			container := &containers[index]
			inspected, ok := metadata[strings.ToLower(container.ID)]
			if !ok {
				partial = true
				continue
			}
			container.Inspected = true
			container.Privileged = inspected.Privileged
			container.HostPID = inspected.HostPID
			container.HostNetwork = inspected.HostNetwork
			container.RunsAsRoot = inspected.RunsAsRoot
			container.WritableRootFS = inspected.WritableRootFS
			container.UnconfinedSecurityProfile = inspected.UnconfinedSecurityProfile
			container.DangerousCapabilities = inspected.DangerousCapabilities
			container.Mounts = inspected.Mounts
		}
	}
	snapshot.Containers = append(snapshot.Containers, containers...)
	if partial {
		localSourceStatus(snapshot, sourceName, "partial", "Container metadata was collected, but one or more bounded inspect requests were unavailable.")
	} else {
		localSourceStatus(snapshot, sourceName, "completed", "")
	}
}

func parseContainerList(data []byte) ([]LocalContainer, bool) {
	text := strings.TrimSpace(string(data))
	if text == "" || text == "[]" {
		return []LocalContainer{}, true
	}
	containers := make([]LocalContainer, 0)
	appendRecord := func(raw json.RawMessage) bool {
		var value map[string]any
		if json.Unmarshal(raw, &value) != nil {
			return false
		}
		get := func(keys ...string) string {
			for _, key := range keys {
				if v, ok := value[key]; ok {
					switch typed := v.(type) {
					case string:
						return typed
					case []any:
						parts := make([]string, 0, len(typed))
						for _, item := range typed {
							parts = append(parts, fmt.Sprint(item))
						}
						return strings.Join(parts, ",")
					default:
						return fmt.Sprint(v)
					}
				}
			}
			return ""
		}
		name := strings.TrimPrefix(get("Names", "Name", "names", "name"), "/")
		id := get("ID", "Id", "id", "ContainerID", "container_id")
		if len(id) > 128 {
			id = id[:128]
		}
		if !localContainerIDRE.MatchString(id) {
			id = ""
		}
		if name == "" && id == "" {
			return true
		}
		containers = append(containers, LocalContainer{
			ID: boundedLocalValue(id, 128), Name: boundedLocalValue(name, 256),
			Image: boundedLocalValue(get("Image", "image"), 512),
			State: boundedLocalValue(get("State", "Status", "state", "status"), 64),
			Ports: boundedLocalValue(get("Ports", "ports", "PortMappings"), 1024),
		})
		return true
	}
	if strings.HasPrefix(text, "[") {
		var rows []json.RawMessage
		if json.Unmarshal([]byte(text), &rows) != nil {
			return nil, false
		}
		for _, row := range rows {
			if !appendRecord(row) {
				return nil, false
			}
			if len(containers) >= maxLocalContainers {
				break
			}
		}
	} else {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if !appendRecord(json.RawMessage(line)) {
				return nil, false
			}
			if len(containers) >= maxLocalContainers {
				break
			}
		}
	}
	return containers, true
}

type containerInspectMetadata struct {
	Privileged                bool
	HostPID                   bool
	HostNetwork               bool
	RunsAsRoot                bool
	WritableRootFS            *bool
	UnconfinedSecurityProfile bool
	DangerousCapabilities     []string
	Mounts                    []LocalContainerMount
}

func parseContainerInspectBatch(data []byte, expectedIDs []string) (map[string]containerInspectMetadata, bool) {
	var rows []json.RawMessage
	if json.Unmarshal(data, &rows) != nil || len(rows) == 0 {
		return nil, false
	}
	wanted := make(map[string]bool, len(expectedIDs))
	for _, id := range expectedIDs {
		wanted[strings.ToLower(id)] = true
	}
	result := make(map[string]containerInspectMetadata, len(expectedIDs))
	for _, raw := range rows {
		var record struct {
			ID      string `json:"Id"`
			LowerID string `json:"id"`
			Config  struct {
				User string `json:"User"`
			} `json:"Config"`
			HostConfigRaw      json.RawMessage `json:"HostConfig"`
			LowerHostConfigRaw json.RawMessage `json:"hostconfig"`
			LowerConfig        struct {
				User string `json:"user"`
			} `json:"config"`
			Mounts      json.RawMessage `json:"Mounts"`
			LowerMounts json.RawMessage `json:"mounts"`
		}
		if json.Unmarshal(raw, &record) != nil {
			continue
		}
		id := record.ID
		if id == "" {
			id = record.LowerID
		}
		if id == "" || !wanted[strings.ToLower(id)] {
			continue
		}
		hostConfigRaw := record.HostConfigRaw
		if len(hostConfigRaw) == 0 || string(hostConfigRaw) == "null" {
			hostConfigRaw = record.LowerHostConfigRaw
		}
		if len(hostConfigRaw) == 0 || string(hostConfigRaw) == "null" {
			continue
		}
		var hostConfig struct {
			Privileged   bool     `json:"Privileged"`
			PIDMode      string   `json:"PidMode"`
			NetworkMode  string   `json:"NetworkMode"`
			ReadonlyRoot *bool    `json:"ReadonlyRootfs"`
			CapAdd       []string `json:"CapAdd"`
			SecurityOpt  []string `json:"SecurityOpt"`
		}
		var lowerHostConfig struct {
			Privileged   bool     `json:"privileged"`
			PIDMode      string   `json:"pid_mode"`
			NetworkMode  string   `json:"network_mode"`
			ReadonlyRoot *bool    `json:"read_only"`
			CapAdd       []string `json:"cap_add"`
			SecurityOpt  []string `json:"security_opt"`
		}
		if json.Unmarshal(hostConfigRaw, &hostConfig) != nil || json.Unmarshal(hostConfigRaw, &lowerHostConfig) != nil {
			continue
		}
		if hostConfig.PIDMode == "" {
			hostConfig.PIDMode = lowerHostConfig.PIDMode
		}
		if hostConfig.NetworkMode == "" {
			hostConfig.NetworkMode = lowerHostConfig.NetworkMode
		}
		if hostConfig.ReadonlyRoot == nil {
			hostConfig.ReadonlyRoot = lowerHostConfig.ReadonlyRoot
		}
		if len(hostConfig.CapAdd) == 0 {
			hostConfig.CapAdd = lowerHostConfig.CapAdd
		}
		if len(hostConfig.SecurityOpt) == 0 {
			hostConfig.SecurityOpt = lowerHostConfig.SecurityOpt
		}
		hostConfig.Privileged = hostConfig.Privileged || lowerHostConfig.Privileged
		user := record.Config.User
		mounts := record.Mounts
		if user == "" {
			user = record.LowerConfig.User
		}
		if len(mounts) == 0 {
			mounts = record.LowerMounts
		}
		var writableRootFS *bool
		if hostConfig.ReadonlyRoot != nil {
			value := !*hostConfig.ReadonlyRoot
			writableRootFS = &value
		}
		result[strings.ToLower(id)] = containerInspectMetadata{
			Privileged:                hostConfig.Privileged,
			HostPID:                   strings.EqualFold(hostConfig.PIDMode, "host"),
			HostNetwork:               strings.EqualFold(hostConfig.NetworkMode, "host"),
			RunsAsRoot:                isExplicitRootUser(user),
			WritableRootFS:            writableRootFS,
			UnconfinedSecurityProfile: hasUnconfinedSecurityProfile(hostConfig.SecurityOpt),
			DangerousCapabilities:     dangerousContainerCapabilities(hostConfig.CapAdd),
			Mounts:                    parseContainerMounts(mounts),
		}
	}
	return result, true
}

func isExplicitRootUser(user string) bool {
	user = strings.TrimSpace(strings.ToLower(user))
	if user == "" {
		return false
	}
	parts := strings.SplitN(user, ":", 2)
	return parts[0] == "root" || parts[0] == "0"
}

func dangerousContainerCapabilities(values []string) []string {
	known := map[string]bool{
		"ALL": true, "SYS_ADMIN": true, "SYS_PTRACE": true, "SYS_MODULE": true,
		"SYS_RAWIO": true, "SYS_BOOT": true, "DAC_OVERRIDE": true,
		"DAC_READ_SEARCH": true, "NET_ADMIN": true,
	}
	result := make([]string, 0, len(values))
	seen := make(map[string]bool)
	for _, value := range values {
		name := strings.ToUpper(strings.TrimSpace(value))
		name = strings.TrimPrefix(name, "CAP_")
		if known[name] && !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}
	sort.Strings(result)
	return result
}

func hasUnconfinedSecurityProfile(values []string) bool {
	for _, value := range values {
		lower := strings.ToLower(strings.TrimSpace(value))
		if lower == "seccomp=unconfined" || lower == "apparmor=unconfined" {
			return true
		}
	}
	return false
}

func publishedPortsOnAllInterfaces(ports string) bool {
	lower := strings.ToLower(ports)
	return strings.Contains(lower, "0.0.0.0:") || strings.Contains(lower, "[::]:") || strings.Contains(lower, ":::")
}

func parseContainerMounts(data []byte) []LocalContainerMount {
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	if strings.HasPrefix(text, "[") {
		var rows []json.RawMessage
		if json.Unmarshal([]byte(text), &rows) == nil {
			if len(rows) > 0 {
				var object map[string]json.RawMessage
				if json.Unmarshal(rows[0], &object) == nil {
					if raw, ok := object["Mounts"]; ok {
						text = string(raw)
					} else if raw, ok := object["mounts"]; ok {
						text = string(raw)
					}
				}
			}
		}
	}
	var rows []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
		Kind        string `json:"type"`
		Src         string `json:"source"`
		Dest        string `json:"destination"`
		ReadWrite   bool   `json:"read_write"`
	}
	if json.Unmarshal([]byte(text), &rows) != nil {
		return nil
	}
	result := make([]LocalContainerMount, 0, min(len(rows), 128))
	for _, row := range rows {
		typ, src, dest, rw := row.Type, row.Source, row.Destination, row.RW
		if typ == "" {
			typ = row.Kind
		}
		if src == "" {
			src = row.Src
		}
		if dest == "" {
			dest = row.Dest
		}
		if !rw {
			rw = row.ReadWrite
		}
		if src == "" && dest == "" {
			continue
		}
		result = append(result, LocalContainerMount{
			Type: boundedLocalValue(typ, 64), ReadWrite: rw,
			Sensitive:     isSensitiveMountPath(src) || isSensitiveMountPath(dest),
			RuntimeSocket: isContainerRuntimeSocket(src) || isContainerRuntimeSocket(dest),
		})
		if len(result) >= 128 {
			break
		}
	}
	return result
}

func isContainerRuntimeSocket(path string) bool {
	path = filepath.Clean(strings.TrimSpace(path))
	base := strings.ToLower(filepath.Base(path))
	return base == "docker.sock" || base == "podman.sock"
}

func isSensitiveMountPath(path string) bool {
	path = filepath.Clean(strings.TrimSpace(path))
	for _, sensitive := range []string{"/", "/var/run/docker.sock", "/run/docker.sock", "/run/podman/podman.sock", "/var/run", "/run", "/proc", "/sys", "/etc", "/home", "/root", "/var/lib/kubelet", "/var/lib/docker"} {
		if path == sensitive || strings.HasPrefix(path, sensitive+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func collectKubernetesPresence(source fs.FS, snapshot *LocalSnapshot) {
	for _, path := range []string{"etc/kubernetes/admin.conf", "etc/kubernetes/kubelet.conf", "etc/kubernetes/manifests", "var/lib/kubelet/config.yaml"} {
		if _, err := fs.Stat(source, path); err == nil {
			snapshot.Kubernetes = true
			localSourceStatus(snapshot, "orchestration/kubernetes", "completed", "")
			return
		}
	}
	localSourceStatus(snapshot, "orchestration/kubernetes", "skipped", "No Kubernetes node configuration marker was found in the fixed local path allowlist.")
}

func collectAllowlistedConfigs(ctx context.Context, source fs.FS, snapshot *LocalSnapshot) error {
	paths := make([]string, 0, len(localConfigPaths)+8)
	for path := range localConfigPaths {
		paths = append(paths, path)
	}
	if entries, err := fs.ReadDir(source, "etc/postgresql"); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && localMajorVersionRE.MatchString(entry.Name()) {
				for _, name := range []string{"postgresql.conf", "pg_hba.conf"} {
					paths = append(paths, "etc/postgresql/"+entry.Name()+"/main/"+name)
				}
			}
		}
	}
	return collectAllowlistedConfigPaths(ctx, source, snapshot, paths)
}

func localConfigPathsList(source fs.FS) []string {
	paths := make([]string, 0, len(localConfigPaths)+2)
	for path := range localConfigPaths {
		paths = append(paths, path)
	}
	if entries, err := fs.ReadDir(source, "etc/postgresql"); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && localMajorVersionRE.MatchString(entry.Name()) {
				for _, name := range []string{"postgresql.conf", "pg_hba.conf"} {
					paths = append(paths, "etc/postgresql/"+entry.Name()+"/main/"+name)
				}
			}
		}
	}
	return paths
}

func collectAllowlistedConfigPaths(ctx context.Context, source fs.FS, snapshot *LocalSnapshot, paths []string) error {
	paths = append([]string(nil), paths...)
	sort.Strings(paths)
	paths = uniqueLocalStrings(paths)
	partial, found := false, false
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			localSourceStatus(snapshot, "service-configs", "failed", "allowlisted service configuration collection was cancelled.")
			return err
		}
		if !localConfigAllowlisted(path) {
			continue
		}
		data, info, err := readLocalAllowlisted(source, path, maxLocalConfigBytes)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			partial = true
			continue
		}
		found = true
		config := LocalConfig{Path: path, Mode: localModeString(info.Mode()), Size: info.Size(), Issues: parseLocalConfigIssues(path, data)}
		if security.Redact(string(data)) != string(data) {
			config.Issues = append(config.Issues, LocalConfigIssue{
				ID: "secret-present", Title: "Secret-shaped values are present in an allowlisted service configuration",
				Description: "The configuration includes credential-shaped or key material. Values were not retained in the inventory.", Severity: "informational",
				Remediation: "Move credentials to a dedicated secret store or protected credential file and restrict access to the configuration.",
			})
		}
		snapshot.Configs = append(snapshot.Configs, config)
	}
	if !found && partial {
		localSourceStatus(snapshot, "service-configs", "partial", "Allowlisted service configuration paths exist but could not be read.")
	} else if !found {
		localSourceStatus(snapshot, "service-configs", "skipped", "No readable files from the fixed service configuration allowlist were found.")
	} else if partial {
		localSourceStatus(snapshot, "service-configs", "partial", "One or more allowlisted service configuration files were unreadable or exceeded the size limit.")
	} else {
		localSourceStatus(snapshot, "service-configs", "completed", "")
	}
	return nil
}

func localConfigAllowlisted(path string) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	path = strings.TrimPrefix(path, "/")
	if _, ok := localConfigPaths[path]; ok {
		return true
	}
	parts := strings.Split(path, "/")
	return len(parts) == 5 && parts[0] == "etc" && parts[1] == "postgresql" && localMajorVersionRE.MatchString(parts[2]) && parts[3] == "main" && (parts[4] == "postgresql.conf" || parts[4] == "pg_hba.conf")
}

func readLocalAllowlisted(source fs.FS, path string, limit int64) ([]byte, fs.FileInfo, error) {
	if !localConfigAllowlisted(path) {
		return nil, nil, fs.ErrPermission
	}
	clean := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(path, "/")))
	return readLocalNoSymlinkPath(source, clean, limit)
}

func readLocalNoSymlinkPath(source fs.FS, clean string, limit int64) ([]byte, fs.FileInfo, error) {
	info, err := localStatNoSymlinkPath(source, clean)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, nil, fmt.Errorf("local allowlisted file is not regular or exceeds its size limit")
	}
	data, err := readBounded(source, clean, limit)
	if err != nil {
		return nil, nil, err
	}
	return data, info, nil
}

func localStatNoSymlinkPath(source fs.FS, clean string) (fs.FileInfo, error) {
	if !fs.ValidPath(clean) {
		return nil, fs.ErrInvalid
	}
	if _, isOS := source.(osRootFS); isOS {
		current := string(filepath.Separator)
		for _, part := range strings.Split(clean, "/") {
			current = filepath.Join(current, part)
			info, err := os.Lstat(current)
			if err != nil {
				return nil, err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, fs.ErrPermission
			}
		}
	} else if err := rejectLocalSymlinkComponents(source, clean); err != nil {
		return nil, err
	}
	return fs.Stat(source, clean)
}

func rejectLocalSymlinkComponents(source fs.FS, clean string) error {
	parts := strings.Split(clean, "/")
	parent := "."
	for index, part := range parts {
		entries, err := fs.ReadDir(source, parent)
		if err != nil {
			return err
		}
		found := false
		for _, entry := range entries {
			if entry.Name() != part {
				continue
			}
			found = true
			if entry.Type()&os.ModeSymlink != 0 {
				return fs.ErrPermission
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fs.ErrPermission
			}
			if index < len(parts)-1 && !info.IsDir() {
				return fs.ErrNotExist
			}
			break
		}
		if !found {
			return fs.ErrNotExist
		}
		parent = strings.Join(parts[:index+1], "/")
	}
	return nil
}

func localModeString(mode fs.FileMode) string { return fmt.Sprintf("%04o", mode.Perm()) }

func localEntityID(kind string, values ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return kind + "-" + hex.EncodeToString(hash[:8])
}

func parseLocalConfigIssues(path string, data []byte) []LocalConfigIssue {
	issues := make([]LocalConfigIssue, 0)
	add := func(id, title, description, severity, remediation string) {
		issues = append(issues, LocalConfigIssue{ID: id, Title: title, Description: description, Severity: severity, Remediation: remediation})
	}
	values := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if line == "" {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				key, value, found = fields[0], strings.Join(fields[1:], " "), true
			}
		}
		if !found {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), ";"))
		value = strings.Trim(strings.TrimSpace(value), "\"'")
		if key != "" {
			values[key] = value
		}
	}
	switch {
	case path == "etc/ssh/sshd_config":
		if strings.EqualFold(values["permitrootlogin"], "yes") {
			add("root-login", "SSH permits direct root login", "The effective configuration line sets PermitRootLogin yes.", "medium", "Disable direct root login and use named administrative accounts with audited privilege escalation.")
		}
		if strings.EqualFold(values["passwordauthentication"], "yes") {
			add("password-auth", "SSH password authentication is enabled", "The effective configuration line enables password-based SSH authentication.", "low", "Prefer key-based authentication and apply account lockout and MFA policy where supported.")
		}
	case strings.HasSuffix(path, "postgresql.conf"):
		if values["listen_addresses"] == "*" {
			add("listen-all", "PostgreSQL listens on all interfaces", "The local PostgreSQL configuration sets listen_addresses to a wildcard.", "informational", "Bind the database only to required interfaces and restrict network access.")
		}
		if strings.EqualFold(values["ssl"], "off") {
			add("tls-disabled", "PostgreSQL TLS is disabled", "The local PostgreSQL configuration disables TLS.", "medium", "Enable TLS and require encrypted connections where appropriate.")
		}
		if strings.EqualFold(values["password_encryption"], "md5") {
			add("md5-passwords", "PostgreSQL uses MD5 for new password verifiers", "password_encryption is set to md5.", "medium", "Use scram-sha-256 for new password verifiers and rotate credentials under the database change process.")
		}
	case strings.HasSuffix(path, "pg_hba.conf"):
		for lineNumber, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(strings.SplitN(line, "#", 2)[0])
			if len(fields) < 5 || (fields[0] != "host" && fields[0] != "hostssl" && fields[0] != "hostnossl") {
				continue
			}
			prefix, err := netip.ParsePrefix(fields[3])
			if err == nil && prefix.Bits() == 0 && strings.EqualFold(fields[4], "trust") {
				add(fmt.Sprintf("global-trust-%d", lineNumber+1), "PostgreSQL allows trust authentication from every address", "A local pg_hba.conf rule applies trust authentication to a global IPv4 or IPv6 range.", "high", "Restrict the client network and require password or certificate authentication.")
			}
		}
	case path == "etc/nginx/nginx.conf":
		if strings.EqualFold(values["server_tokens"], "on") {
			add("server-tokens", "Nginx version disclosure is enabled", "server_tokens is enabled in the allowlisted Nginx configuration.", "low", "Disable server_tokens unless version disclosure is needed for operations.")
		}
	}
	return issues
}

func collectPostgresLocal(ctx context.Context, source fs.FS, home string, snapshot *LocalSnapshot) {
	if err := ctx.Err(); err != nil {
		localSourceStatus(snapshot, "postgres/local-permissions", "failed", "collection was cancelled.")
		localSourceStatus(snapshot, "postgres/secret-indicators", "failed", "collection was cancelled.")
		return
	}
	dataDirs, partial := discoverPostgresDataDirs(source)
	for _, dataDir := range dataDirs {
		partial = checkPostgresPath(source, snapshot, dataDir, "data_directory", true) || partial
		partial = checkPostgresPath(source, snapshot, dataDir+"/server.key", "server_key", false) || partial
		for _, child := range []string{"pg_wal", "pg_xlog"} {
			partial = checkPostgresPath(source, snapshot, dataDir+"/"+child, "wal_directory", true) || partial
		}
	}
	for _, path := range []string{"var/backups/postgresql", "var/lib/postgresql/backups", "var/lib/pgsql/backups", "var/lib/postgres/backups"} {
		partial = checkPostgresPath(source, snapshot, path, "backup_directory", true) || partial
	}
	for _, config := range snapshot.Configs {
		if !strings.HasSuffix(config.Path, "postgresql.conf") && !strings.HasSuffix(config.Path, "pg_hba.conf") && config.Path != "etc/pgsql/postgresql.conf" {
			continue
		}
		mode, parseErr := strconv.ParseUint(config.Mode, 8, 32)
		if parseErr == nil && fs.FileMode(mode)&0o022 != 0 {
			snapshot.Postgres = append(snapshot.Postgres, LocalPostgresCheck{Path: config.Path, Mode: config.Mode, Status: "review", Reason: "configuration is group or world writable"})
		}
	}
	hasPostgresConfig := false
	for _, config := range snapshot.Configs {
		if strings.Contains(config.Path, "postgresql") || config.Path == "etc/pgsql/postgresql.conf" {
			hasPostgresConfig = true
			break
		}
	}
	if len(dataDirs) == 0 && !hasPostgresConfig && !partial {
		localSourceStatus(snapshot, "postgres/local-permissions", "skipped", "No known PostgreSQL data directory or allowlisted configuration was found.")
	} else if len(dataDirs) == 0 {
		localSourceStatus(snapshot, "postgres/local-permissions", "partial", "PostgreSQL configuration or a known installation marker exists, but no known data directory was found.")
	} else if partial {
		localSourceStatus(snapshot, "postgres/local-permissions", "partial", "One or more known PostgreSQL paths were unavailable or unreadable; unknown configured data paths were not followed.")
	} else {
		localSourceStatus(snapshot, "postgres/local-permissions", "completed", "")
	}

	secretPartial := false
	if value, ok := os.LookupEnv("PGPASSWORD"); ok && value != "" {
		snapshot.Postgres = append(snapshot.Postgres, LocalPostgresCheck{Path: "environment:PGPASSWORD", Status: "present", Reason: "environment variable is set; value was not collected"})
	}
	if value, ok := os.LookupEnv("PGPASSFILE"); ok && value != "" {
		snapshot.Postgres = append(snapshot.Postgres, LocalPostgresCheck{Path: "environment:PGPASSFILE", Status: "present", Reason: "custom password file is configured; its path and contents were not collected"})
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if homePath := localHomePath(home, ".pgpass"); homePath != "" {
		if info, err := localStatNoSymlinkPath(source, homePath); err == nil {
			check := LocalPostgresCheck{Path: "~/.pgpass", Mode: localModeString(info.Mode()), Status: "present", Reason: "password file exists; contents were not collected"}
			if info.Mode().Perm() != 0o600 {
				check.Reason += "; permissions differ from 0600"
			}
			snapshot.Postgres = append(snapshot.Postgres, check)
		} else if !errors.Is(err, fs.ErrNotExist) {
			secretPartial = true
		}
	}
	if secretPartial {
		localSourceStatus(snapshot, "postgres/secret-indicators", "partial", "The current user's PostgreSQL password file path was present but its metadata could not be read.")
	} else {
		localSourceStatus(snapshot, "postgres/secret-indicators", "completed", "")
	}
}

func discoverPostgresDataDirs(source fs.FS) ([]string, bool) {
	result := make([]string, 0)
	partial := false
	if root, err := localStatNoSymlinkPath(source, "var/lib/postgresql"); err == nil && root.IsDir() {
		entries, readErr := fs.ReadDir(source, "var/lib/postgresql")
		if readErr != nil {
			partial = true
		} else {
			for _, entry := range entries {
				if entry.Type()&os.ModeSymlink != 0 {
					partial = true
					continue
				}
				if entry.IsDir() && localMajorVersionRE.MatchString(entry.Name()) {
					path := "var/lib/postgresql/" + entry.Name() + "/main"
					if info, err := localStatNoSymlinkPath(source, path); err == nil && info.IsDir() {
						result = append(result, path)
					} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
						partial = true
					}
				}
			}
		}
	} else if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			partial = true
		}
	} else if !root.IsDir() {
		partial = true
	}
	for _, path := range []string{"var/lib/pgsql/data", "var/lib/postgres/data"} {
		if info, err := localStatNoSymlinkPath(source, path); err == nil && info.IsDir() {
			result = append(result, path)
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			partial = true
		}
	}
	sort.Strings(result)
	return result, partial
}

func checkPostgresPath(source fs.FS, snapshot *LocalSnapshot, path, kind string, directory bool) bool {
	info, err := localStatNoSymlinkPath(source, path)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	mode := info.Mode().Perm()
	check := LocalPostgresCheck{Path: path, Mode: localModeString(info.Mode()), Status: "ok"}
	switch kind {
	case "data_directory":
		if mode != 0o700 && mode != 0o750 {
			check.Status = "review"
			check.Reason = "PGDATA permissions are outside 0700 or 0750"
		}
	case "server_key":
		if mode != 0o600 {
			check.Status = "review"
			check.Reason = "server.key permissions differ from 0600"
		}
	case "wal_directory":
		if mode&0o007 != 0 {
			check.Status = "review"
			check.Reason = "WAL directory is accessible to other users"
		}
	case "backup_directory":
		if mode&0o007 != 0 {
			check.Status = "review"
			check.Reason = "backup directory is accessible to other users"
		}
	}
	if directory && !info.IsDir() {
		check.Status = "review"
		check.Reason = "expected directory path is not a directory"
	}
	snapshot.Postgres = append(snapshot.Postgres, check)
	return false
}

func localHomePath(home, leaf string) string {
	if !filepath.IsAbs(home) {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(home))
	if clean == "/" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return ""
	}
	return strings.TrimPrefix(filepath.Join(clean, leaf), "/")
}

func localCommandStatus(err error) string {
	var outcome interface{ LocalCommandOutcome() (string, string) }
	if errors.As(err, &outcome) {
		status, _ := outcome.LocalCommandOutcome()
		return status
	}
	var execError *exec.Error
	if errors.As(err, &execError) && errors.Is(execError.Err, exec.ErrNotFound) {
		return "skipped"
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return "skipped"
	}
	return "failed"
}

func localCommandReason(err error) string {
	if err == nil {
		return ""
	}
	var outcome interface{ LocalCommandOutcome() (string, string) }
	if errors.As(err, &outcome) {
		_, reason := outcome.LocalCommandOutcome()
		return reason
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return "optional local command is not installed."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "local command exceeded its execution timeout."
	}
	if errors.Is(err, errLocalOutputLimit) {
		return "local command output exceeded the configured size limit."
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return "local command exited with a non-zero status."
	}
	return "local command could not be executed."
}

var _ io.Writer = (*boundedLocalBuffer)(nil)
