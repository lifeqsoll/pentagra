package nmap

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"penta/internal/netutil"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Adapter struct {
	Runner   *scanner.ProcessRunner
	Resolver Resolver
}

const nmapScriptTimeout = "10s"
const maxRedisResponseBytes = 256
const maxRedisProbeTimeout = 5 * time.Second
const maxFTPProbeTimeout = 5 * time.Second
const maxFTPReplyLineBytes = 512
const maxFTPReplyBytes = 2048
const maxFTPMultilineLines = 8

type redisProbeStatus string

const (
	redisProbeAccepted      redisProbeStatus = "accepted"
	redisProbeAuthRequired  redisProbeStatus = "authentication_required"
	redisProbeCommandDenied redisProbeStatus = "command_denied"
	redisProbeIndeterminate redisProbeStatus = "indeterminate"
	redisProbeSkippedTLS    redisProbeStatus = "skipped_tls"
	redisProbeTimedOut      redisProbeStatus = "timed_out"
)

type ftpTLSStatus string

const (
	ftpTLSAvailable     ftpTLSStatus = "available"
	ftpTLSUnavailable   ftpTLSStatus = "unavailable"
	ftpTLSAuthRequired  ftpTLSStatus = "authentication_required"
	ftpTLSIndeterminate ftpTLSStatus = "indeterminate"
	ftpTLSSkippedTLS    ftpTLSStatus = "skipped_tls"
	ftpTLSTimedOut      ftpTLSStatus = "timed_out"
)

const nmapStandardScripts = "smb-protocols,smb2-security-mode,ssh2-enum-algos"
const nmapDeepScripts = "rdp-enum-encryption,smb-protocols,smb-security-mode,smb2-security-mode,ssh2-enum-algos"

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if task.Action != scope.ActionActive || task.Category != "network" || task.Method != "NETWORK_SERVICE_AUDIT" {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "Nmap requires an explicitly authorized network service audit action"}
	}
	if adapter.Runner == nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "Nmap process runner is unavailable"}
	}
	if err := ctx.Err(); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionCancelled, Reason: "execution cancelled before Nmap target resolution"}
	}
	targets, omitted, status, reason := adapter.authorizedTargets(ctx, task)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	targetGroups, err := splitTargetsByFamily(targets)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(err.Error())}
	}
	var hosts []Host
	type groupFailure struct {
		family string
		status report.ExecutionStatus
		reason string
	}
	failures := make([]groupFailure, 0)
	processExecutions := make([]report.ProcessExecution, 0, len(targetGroups))
	completedGroups := 0
	var parsingDuration time.Duration
	for groupIndex, group := range targetGroups {
		if err := ctx.Err(); err != nil {
			failures = append(failures, groupFailure{family: group.name(), status: report.ExecutionCancelled, reason: "execution cancelled before the address-family scan started"})
			break
		}
		if groupIndex > 0 {
			if err := waitForNmapProbeRate(ctx, task.Rate); err != nil {
				status := report.ExecutionCancelled
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					status = report.ExecutionFailedTimeout
				}
				failures = append(failures, groupFailure{family: group.name(), status: status, reason: "execution stopped while waiting for the shared request rate gate"})
				break
			}
		}
		args, _, argsErr := BuildArgs(task, group.targets)
		if argsErr != nil {
			return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: security.Redact(argsErr.Error())}
		}
		process := adapter.Runner.Run(ctx, "nmap", args, scanner.ProcessLimits{Timeout: task.Timeout, MaxOutputBytes: 32 << 20})
		parseStarted := time.Now()
		groupHosts, parseErr := ParseXML(process.Stdout)
		parsingDuration += time.Since(parseStarted)
		processExecutions = append(processExecutions, process.ReportExecution(scanner.ProcessParseStatus(parseErr, len(groupHosts))))
		hosts = append(hosts, groupHosts...)
		if process.Status != report.ExecutionCompleted {
			failureReason := process.Reason
			if parseErr != nil {
				failureReason = strings.TrimSpace(failureReason + "; Nmap returned malformed or incomplete XML output")
			}
			failures = append(failures, groupFailure{family: group.name(), status: process.Status, reason: failureReason})
			if process.Status == report.ExecutionCancelled || process.Status == report.ExecutionFailedTimeout ||
				process.Status == report.ExecutionSkippedMissingTool || process.Status == report.ExecutionSkippedUnverifiedTool ||
				process.Status == report.ExecutionFailedStart {
				break
			}
			continue
		}
		if parseErr != nil {
			failures = append(failures, groupFailure{family: group.name(), status: report.ExecutionFailedParse, reason: "Nmap returned malformed or incomplete XML output"})
			continue
		}
		completedGroups++
	}
	allTargets := make([]string, 0)
	for _, group := range targetGroups {
		allTargets = append(allTargets, group.targets...)
	}
	normalizationStarted := time.Now()
	scopedHosts, unexpectedHosts, unexpectedPorts := filterHostsToTargets(hosts, allTargets, task.Port)
	result := Normalize(task, scopedHosts)
	result.ParsingDuration = parsingDuration
	result.NormalizationDuration = time.Since(normalizationStarted)
	result.ProcessExecutions = processExecutions
	if unexpectedHosts > 0 {
		appendNmapReason(&result, fmt.Sprintf("discarded %d Nmap host record(s) outside the requested target set", unexpectedHosts))
		if result.Status == report.ExecutionCompleted {
			result.Status = report.ExecutionPartial
		}
	}
	if unexpectedPorts > 0 {
		appendNmapReason(&result, fmt.Sprintf("discarded %d Nmap service record(s) outside the selected TCP port", unexpectedPorts))
		if result.Status == report.ExecutionCompleted {
			result.Status = report.ExecutionPartial
		}
	}
	if len(failures) > 0 {
		for _, failure := range failures {
			appendNmapReason(&result, fmt.Sprintf("Nmap %s batch %s: %s", failure.family, failure.status, security.Redact(failure.reason)))
		}
		firstFailure := failures[0]
		if firstFailure.status == report.ExecutionCancelled || firstFailure.status == report.ExecutionFailedTimeout {
			result.Status = firstFailure.status
		} else if len(targetGroups) == 1 || completedGroups == 0 && len(scopedHosts) == 0 {
			result.Status = firstFailure.status
		} else {
			result.Status = report.ExecutionPartial
		}
		if len(scopedHosts) > 0 {
			appendNmapReason(&result, "valid records parsed before or between address-family failures were retained")
		}
		return result
	}
	if ctx.Err() != nil {
		result.Status = report.ExecutionCancelled
		appendNmapReason(&result, "execution cancelled before protocol metadata checks")
		return result
	}
	collectRedisProbeResults(ctx, task, scopedHosts, &result)
	collectFTPProbeResults(ctx, task, scopedHosts, &result)
	if omitted > 0 {
		appendNmapReason(&result, fmt.Sprintf("scanned %d explicitly scoped DNS addresses and omitted %d out-of-scope or over-budget answers", len(targets), omitted))
	}
	return result
}

func filterHostsToTargets(hosts []Host, targets []string, selectedPort int) ([]Host, int, int) {
	filtered := make([]Host, 0, len(hosts))
	seenTargets := make([]netip.Prefix, 0, len(targets))
	for _, raw := range targets {
		if address, err := netip.ParseAddr(raw); err == nil {
			seenTargets = append(seenTargets, netip.PrefixFrom(address.Unmap(), address.Unmap().BitLen()))
			continue
		}
		if prefix, err := netip.ParsePrefix(raw); err == nil {
			seenTargets = append(seenTargets, prefix.Masked())
		}
	}
	unexpected := 0
	unselectedPorts := 0
	for _, host := range hosts {
		address, err := netip.ParseAddr(host.Address)
		if err != nil {
			unexpected++
			continue
		}
		address = address.Unmap()
		matched := false
		for _, prefix := range seenTargets {
			if prefix.Contains(address) {
				matched = true
				break
			}
		}
		if matched {
			selectedPorts := make([]Port, 0, len(host.Ports))
			for _, port := range host.Ports {
				if port.Protocol == "tcp" && port.Port == selectedPort {
					selectedPorts = append(selectedPorts, port)
				} else {
					unselectedPorts++
				}
			}
			host.Ports = selectedPorts
			filtered = append(filtered, host)
		} else {
			unexpected++
		}
	}
	return filtered, unexpected, unselectedPorts
}

func collectRedisProbeResults(ctx context.Context, task scanner.Task, hosts []Host, result *scanner.ModuleResult) {
	lastProbe := time.Time{}
	for _, host := range hosts {
		for _, port := range host.Ports {
			if port.Port != task.Port || port.Protocol != "tcp" || port.State != "open" || !isRedisService(port) {
				continue
			}
			if isTLSTunnel(port.Tunnel) {
				addRedisProbeObservation(result, host.Address, port.Port, redisProbeSkippedTLS)
				markNmapPartial(result, fmt.Sprintf("Redis PING skipped for TLS-wrapped service %s:%d; TLS application probing is not implemented", host.Address, port.Port))
				continue
			}
			if err := authorizeNmapHost(task, host.Address, max(1, task.HostsRequested)); err != nil {
				markNmapPartial(result, "Redis protocol check skipped because the resolved address is no longer authorized")
				continue
			}
			if !lastProbe.IsZero() {
				if err := waitForNmapProbeRate(ctx, task.Rate); err != nil {
					result.Status = report.ExecutionCancelled
					appendNmapReason(result, "execution cancelled while pacing Redis protocol checks")
					return
				}
			}
			lastProbe = time.Now()
			probeStatus, err := probeRedisPING(ctx, host.Address, port.Port, task.Timeout)
			if err != nil {
				if ctx.Err() != nil {
					result.Status = report.ExecutionCancelled
					appendNmapReason(result, "Redis protocol check cancelled")
					return
				}
				var networkError net.Error
				if errors.As(err, &networkError) && networkError.Timeout() {
					addRedisProbeObservation(result, host.Address, port.Port, redisProbeTimedOut)
					markNmapPartial(result, fmt.Sprintf("Redis PING check timed out for authorized endpoint %s:%d", host.Address, port.Port))
					continue
				}
				addRedisProbeObservation(result, host.Address, port.Port, redisProbeIndeterminate)
				markNmapPartial(result, fmt.Sprintf("Redis PING check failed for authorized endpoint %s:%d", host.Address, port.Port))
				continue
			}
			addRedisProbeObservation(result, host.Address, port.Port, probeStatus)
			if probeStatus == redisProbeIndeterminate {
				markNmapPartial(result, fmt.Sprintf("Redis PING response from %s:%d could not be classified", host.Address, port.Port))
			}
		}
	}
}

func isRedisService(port Port) bool {
	return strings.Contains(strings.ToLower(port.Service), "redis") || strings.Contains(strings.ToLower(port.Product), "redis")
}

func isTLSTunnel(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), "ssl") || strings.EqualFold(strings.TrimSpace(value), "tls")
}

func probeRedisPING(ctx context.Context, address string, port int, timeout time.Duration) (redisProbeStatus, error) {
	parsed, err := netip.ParseAddr(address)
	if err != nil || port < 1 || port > 65535 {
		return redisProbeIndeterminate, fmt.Errorf("invalid Redis endpoint")
	}
	if ctx == nil {
		return redisProbeIndeterminate, fmt.Errorf("probe context is unavailable")
	}
	if timeout <= 0 || timeout > maxRedisProbeTimeout {
		timeout = maxRedisProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(probeCtx, "tcp", net.JoinHostPort(parsed.Unmap().String(), strconv.Itoa(port)))
	if err != nil {
		return redisProbeIndeterminate, classifyProbeIOError(probeCtx, err)
	}
	stopClose := netutil.CloseOnContextDone(probeCtx, connection)
	defer stopClose()
	defer connection.Close()
	if deadline, ok := probeCtx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	}
	if _, err := io.WriteString(connection, "*1\r\n$4\r\nPING\r\n"); err != nil {
		return redisProbeIndeterminate, classifyProbeIOError(probeCtx, err)
	}
	reader := bufio.NewReaderSize(connection, maxRedisResponseBytes)
	line, err := reader.ReadSlice('\n')
	if err != nil || len(line) > maxRedisResponseBytes || len(line) < 2 || line[len(line)-2] != '\r' {
		if err == nil {
			err = fmt.Errorf("invalid or oversized Redis response line")
		}
		return redisProbeIndeterminate, classifyProbeIOError(probeCtx, err)
	}
	if string(line) == "+PONG\r\n" {
		return redisProbeAccepted, nil
	}
	upper := strings.ToUpper(string(line))
	if strings.HasPrefix(upper, "-NOAUTH ") || upper == "-NOAUTH\r\n" {
		return redisProbeAuthRequired, nil
	}
	if strings.HasPrefix(upper, "-NOPERM ") || upper == "-NOPERM\r\n" {
		return redisProbeCommandDenied, nil
	}
	return redisProbeIndeterminate, nil
}

func collectFTPProbeResults(ctx context.Context, task scanner.Task, hosts []Host, result *scanner.ModuleResult) {
	lastProbe := time.Time{}
	for _, host := range hosts {
		for _, port := range host.Ports {
			if port.Port != task.Port || port.Protocol != "tcp" || port.State != "open" || !isFTPService(port) {
				continue
			}
			if isTLSTunnel(port.Tunnel) {
				addFTPProbeObservation(result, host.Address, port.Port, ftpTLSSkippedTLS)
				markNmapPartial(result, fmt.Sprintf("FTP AUTH TLS check skipped for TLS-wrapped service %s:%d; the adapter does not send FTP commands inside TLS", host.Address, port.Port))
				continue
			}
			if err := authorizeNmapHost(task, host.Address, max(1, task.HostsRequested)); err != nil {
				markNmapPartial(result, "FTP protocol check skipped because the resolved address is no longer authorized")
				continue
			}
			if !lastProbe.IsZero() {
				if err := waitForNmapProbeRate(ctx, task.Rate); err != nil {
					result.Status = report.ExecutionCancelled
					appendNmapReason(result, "execution cancelled while pacing FTP protocol checks")
					return
				}
			}
			lastProbe = time.Now()
			probeStatus, err := probeFTPAuthTLS(ctx, host.Address, port.Port, task.Timeout)
			if err != nil {
				if ctx.Err() != nil {
					result.Status = report.ExecutionCancelled
					appendNmapReason(result, "FTP protocol check cancelled")
					return
				}
				var networkError net.Error
				if errors.As(err, &networkError) && networkError.Timeout() {
					probeStatus = ftpTLSTimedOut
				} else {
					probeStatus = ftpTLSIndeterminate
				}
				markNmapPartial(result, fmt.Sprintf("FTP AUTH TLS check failed for authorized endpoint %s:%d", host.Address, port.Port))
			}
			addFTPProbeObservation(result, host.Address, port.Port, probeStatus)
		}
	}
}

func isFTPService(port Port) bool {
	service := strings.ToLower(strings.TrimSpace(port.Service))
	if service == "ftp" || service == "ftps" {
		return true
	}
	product := strings.ToLower(strings.TrimSpace(port.Product))
	for _, signature := range []string{"ftpd", "ftp server", "proftpd", "vsftpd", "pure-ftpd", "wu-ftpd"} {
		if strings.Contains(product, signature) {
			return true
		}
	}
	return false
}

func probeFTPAuthTLS(ctx context.Context, address string, port int, timeout time.Duration) (ftpTLSStatus, error) {
	parsed, err := netip.ParseAddr(address)
	if err != nil || port < 1 || port > 65535 {
		return ftpTLSIndeterminate, fmt.Errorf("invalid FTP endpoint")
	}
	if ctx == nil {
		return ftpTLSIndeterminate, fmt.Errorf("probe context is unavailable")
	}
	if timeout <= 0 || timeout > maxFTPProbeTimeout {
		timeout = maxFTPProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(probeCtx, "tcp", net.JoinHostPort(parsed.Unmap().String(), strconv.Itoa(port)))
	if err != nil {
		return ftpTLSIndeterminate, classifyProbeIOError(probeCtx, err)
	}
	stopClose := netutil.CloseOnContextDone(probeCtx, connection)
	defer stopClose()
	defer connection.Close()
	if deadline, ok := probeCtx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	}
	reader := bufio.NewReaderSize(connection, maxFTPReplyLineBytes)
	greeting, err := readFTPReply(reader)
	if err != nil {
		return ftpTLSIndeterminate, classifyProbeIOError(probeCtx, err)
	}
	if greeting == 120 {
		greeting, err = readFTPReply(reader)
		if err != nil {
			return ftpTLSIndeterminate, classifyProbeIOError(probeCtx, err)
		}
	}
	if greeting != 220 {
		return ftpTLSIndeterminate, fmt.Errorf("FTP greeting was not ready")
	}
	if _, err := io.WriteString(connection, "AUTH TLS\r\n"); err != nil {
		return ftpTLSIndeterminate, classifyProbeIOError(probeCtx, err)
	}
	response, err := readFTPReply(reader)
	if err != nil {
		return ftpTLSIndeterminate, classifyProbeIOError(probeCtx, err)
	}
	switch response {
	case 234:
		return ftpTLSAvailable, nil
	case 500, 502, 504:
		return ftpTLSUnavailable, nil
	case 530:
		return ftpTLSAuthRequired, nil
	default:
		return ftpTLSIndeterminate, nil
	}
}

func classifyProbeIOError(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func readFTPReply(reader *bufio.Reader) (int, error) {
	code := ""
	totalBytes := 0
	for lineNumber := 0; lineNumber < maxFTPMultilineLines; lineNumber++ {
		line, err := reader.ReadSlice('\n')
		totalBytes += len(line)
		if err != nil {
			return 0, err
		}
		if len(line) > maxFTPReplyLineBytes || totalBytes > maxFTPReplyBytes || !strings.HasSuffix(string(line), "\r\n") || len(line) < 2 {
			return 0, fmt.Errorf("FTP reply exceeded protocol limits")
		}
		if lineNumber == 0 {
			if len(line) < 5 {
				return 0, fmt.Errorf("FTP reply had an invalid response code")
			}
			code = string(line[:3])
			parsed, err := strconv.Atoi(code)
			if err != nil {
				return 0, fmt.Errorf("FTP reply had an invalid response code")
			}
			if line[3] == ' ' || line[3] == '\r' {
				return parsed, nil
			}
			if line[3] != '-' {
				return 0, fmt.Errorf("FTP reply had an invalid multiline marker")
			}
			continue
		}
		if len(line) >= 5 && (strings.HasPrefix(string(line), code+" ") || strings.HasPrefix(string(line), code+"\r")) {
			parsed, _ := strconv.Atoi(code)
			return parsed, nil
		}
	}
	return 0, fmt.Errorf("FTP multiline reply exceeded protocol limits")
}

func addFTPProbeObservation(result *scanner.ModuleResult, address string, port int, status ftpTLSStatus) {
	hostID := stableID("asset", "host|"+address)
	serviceID := stableID("service", fmt.Sprintf("%s|tcp|%d", address, port))
	evidenceID := stableID("evidence", fmt.Sprintf("ftp-auth-tls|%s|%d|%s", address, port, status))
	sourceTool := report.EvidenceCollectorFTPProbe
	if status == ftpTLSSkippedTLS {
		sourceTool = "nmap"
	}
	interpretation := fmt.Sprintf("FTP AUTH TLS negotiation at %s:%d returned %s", address, port, status)
	verified := status == ftpTLSAvailable || status == ftpTLSUnavailable
	confidenceClass, verificationStatus, confidenceRationale := protocolProbeAssessment(sourceTool, interpretation, verified)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "ftp_tls_probe", SourceTool: sourceTool,
		CollectorID: sourceTool, SubjectID: serviceID, SourceType: confidenceSourceType(verified), ObservationType: "ftp_auth_tls_result",
		ObservedValue: string(status), Interpretation: interpretation, ConfidenceClass: confidenceClass,
		ConfidenceRationale: confidenceRationale, VerificationStatus: verificationStatus,
		Summary: fmt.Sprintf("FTP explicit TLS negotiation result for %s:%d", address, port),
		Content: fmt.Sprintf("address=%s; port=%d; ftp_auth_tls=%s", address, port, status), CollectedAt: time.Now().UTC(),
	})
	if status != ftpTLSUnavailable {
		return
	}
	findingID := stableID("ftp-finding", fmt.Sprintf("%s|%d|explicit-tls-unavailable", address, port))
	result.Findings = append(result.Findings, report.Finding{
		ID: findingID, Title: "FTP endpoint does not offer explicit TLS",
		Description: fmt.Sprintf("The authorized FTP endpoint %s:%d refused the unauthenticated AUTH TLS command. FTP control and data sent through this endpoint may be exposed if clients use it without another protected channel; no credentials or file operations were attempted.", address, port),
		Rationale:   "AUTH TLS is the FTP mechanism for upgrading the control connection to TLS. The endpoint rejected it, so clients cannot use explicit FTPS on this connection.",
		Category:    "network_service_configuration", Severity: "medium", Asset: hostID, Service: serviceID,
		EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-ftp-probe",
		ConfidenceClass: confidenceClass, ConfidenceRationale: confidenceRationale, VerificationStatus: verificationStatus,
		Impact:      "FTP credentials and content can be exposed when sent over an unencrypted control or data channel.",
		Remediation: "Disable FTP or require clients to use a protected file-transfer service. If FTP is retained, configure explicit FTPS and require TLS before authentication and data transfer.",
	})
	result.Relations = append(result.Relations, report.Relation{
		ID:     stableID("relation", fmt.Sprintf("%s|%s|%s", serviceID, report.RelationExposes, findingID)),
		FromID: serviceID, ToID: findingID, Type: report.RelationExposes,
		Source: "penta-ftp-probe", ConfidenceClass: confidenceClass, ConfidenceRationale: confidenceRationale,
		VerificationStatus: verificationStatus, EvidenceIDs: []string{evidenceID},
	})
}

func waitForNmapProbeRate(ctx context.Context, rate int) error {
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced || err != nil {
		return err
	}
	if rate < 1 || rate > 1000 {
		return fmt.Errorf("invalid rate")
	}
	timer := time.NewTimer(time.Second / time.Duration(rate))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func addRedisProbeObservation(result *scanner.ModuleResult, address string, port int, status redisProbeStatus) {
	hostID := stableID("asset", "host|"+address)
	serviceID := stableID("service", fmt.Sprintf("%s|tcp|%d", address, port))
	evidenceID := stableID("evidence", fmt.Sprintf("redis-ping|%s|%d|%s", address, port, status))
	sourceTool := report.EvidenceCollectorRedisProbe
	if status == redisProbeSkippedTLS {
		sourceTool = "nmap"
	}
	interpretation := fmt.Sprintf("Redis PING at %s:%d returned %s", address, port, status)
	verified := status == redisProbeAccepted || status == redisProbeAuthRequired || status == redisProbeCommandDenied
	confidenceClass, verificationStatus, confidenceRationale := protocolProbeAssessment(sourceTool, interpretation, verified)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "redis_protocol_probe", SourceTool: sourceTool,
		CollectorID: sourceTool, SubjectID: serviceID, SourceType: confidenceSourceType(verified), ObservationType: "redis_ping_result",
		ObservedValue: string(status), Interpretation: interpretation, ConfidenceClass: confidenceClass,
		ConfidenceRationale: confidenceRationale, VerificationStatus: verificationStatus,
		Summary: fmt.Sprintf("Redis PING result for %s:%d", address, port),
		Content: fmt.Sprintf("address=%s; port=%d; redis_ping=%s", address, port, status), CollectedAt: time.Now().UTC(),
	})
	if status != redisProbeAccepted {
		return
	}
	findingID := stableID("redis-finding", fmt.Sprintf("%s|%d|unauthenticated-ping", address, port))
	result.Findings = append(result.Findings, report.Finding{
		ID: findingID, Title: "Redis accepts unauthenticated PING",
		Description: "The Redis endpoint returned PONG to a single unauthenticated PING command. This confirms that PING is available without credentials; it does not establish access to stored data or other commands.",
		Rationale:   "An unauthenticated client can interact with at least the Redis PING command on this scoped endpoint.",
		Category:    "network_service_configuration", Severity: "low", Asset: hostID, Service: serviceID,
		EvidenceID: evidenceID, EvidenceIDs: []string{evidenceID}, SourceTool: "penta-redis-probe",
		ConfidenceClass: confidenceClass, ConfidenceRationale: confidenceRationale, VerificationStatus: verificationStatus,
		Impact:      "Unauthenticated command access is confirmed for PING only; broader data access was not tested.",
		Remediation: "Restrict Redis to trusted network peers and configure ACLs that require authentication for every command that should not be public.",
	})
	result.Relations = append(result.Relations, report.Relation{
		ID:     stableID("relation", fmt.Sprintf("%s|%s|%s", serviceID, report.RelationExposes, findingID)),
		FromID: serviceID, ToID: findingID, Type: report.RelationExposes,
		Source: "penta-redis-probe", ConfidenceClass: confidenceClass, ConfidenceRationale: confidenceRationale,
		VerificationStatus: verificationStatus, EvidenceIDs: []string{evidenceID},
	})
}

func confidenceSourceType(verified bool) string {
	if verified {
		return "verification"
	}
	return "protocol_observation"
}

func protocolProbeAssessment(collectorID, interpretation string, verified bool) (report.ConfidenceClass, report.VerificationStatus, string) {
	verificationStatus := report.VerificationUnverified
	if verified {
		verificationStatus = report.VerificationVerified
	}
	evidence := report.Evidence{
		ID: "protocol-probe-assessment", CollectorID: collectorID, SubjectID: "protocol-probe-subject",
		SourceType: confidenceSourceType(verified), ObservationType: "protocol_probe",
		ObservedValue: interpretation, Interpretation: interpretation, VerificationStatus: verificationStatus,
	}
	class := report.ClassifyConfidence([]report.Evidence{evidence}, interpretation)
	return class, verificationStatus, report.ConfidenceRationale(class)
}

func appendNmapReason(result *scanner.ModuleResult, reason string) {
	reason = security.Redact(strings.TrimSpace(reason))
	if reason == "" {
		return
	}
	if result.Reason == "" {
		result.Reason = reason
		return
	}
	result.Reason += "; " + reason
}

func markNmapPartial(result *scanner.ModuleResult, reason string) {
	if result.Status == "" || result.Status == report.ExecutionCompleted || result.Status == report.ExecutionPartial {
		result.Status = report.ExecutionPartial
	}
	appendNmapReason(result, reason)
}

func (adapter Adapter) authorizedTargets(ctx context.Context, task scanner.Task) ([]string, int, report.ExecutionStatus, string) {
	if err := authorizeNmapHost(task, task.Target.Host, task.HostsRequested); err != nil {
		return nil, 0, report.ExecutionDeniedScope, "Nmap target is outside the authorized scope"
	}
	switch task.Target.Kind {
	case target.KindAddress:
		address, err := netip.ParseAddr(task.Target.Host)
		if err != nil {
			return nil, 0, report.ExecutionFailedStart, "Nmap target is not a valid IP address"
		}
		return []string{address.Unmap().String()}, 0, "", ""
	case target.KindNetwork:
		prefix, err := netip.ParsePrefix(task.Target.Host)
		if err != nil {
			return nil, 0, report.ExecutionFailedStart, "Nmap target is not a valid CIDR"
		}
		return []string{prefix.Masked().String()}, 0, "", ""
	case target.KindDomain:
		resolver := adapter.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		addresses, err := resolver.LookupNetIP(ctx, "ip", task.Target.Host)
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, report.ExecutionCancelled, "execution cancelled during DNS resolution"
			}
			return nil, 0, report.ExecutionFailedStart, "could not resolve the scoped domain to IP addresses"
		}
		allowed := filterAuthorizedAddresses(task, addresses)
		uniqueCount := len(uniqueAddresses(addresses))
		omitted := uniqueCount - len(allowed)
		if len(allowed) == 0 {
			return nil, omitted, report.ExecutionDeniedScope, "domain answers do not contain an explicitly scoped IP address"
		}
		baseCount := task.HostsRequested
		if baseCount < 1 {
			baseCount = 1
		}
		addressBudget := task.MaxResolvedAddresses
		if addressBudget < 1 {
			addressBudget = max(1, task.AuthorizedScope.Policy.MaxHosts-baseCount+1)
		}
		if len(allowed) > addressBudget {
			omitted += len(allowed) - addressBudget
			allowed = allowed[:addressBudget]
		}
		actualCount := baseCount - 1 + len(allowed)
		if actualCount > task.AuthorizedScope.Policy.MaxHosts {
			return nil, omitted, report.ExecutionDeniedScope, "resolved address count exceeds scope max_hosts"
		}
		for _, address := range allowed {
			if err := authorizeNmapHost(task, address, actualCount); err != nil {
				return nil, omitted, report.ExecutionDeniedScope, "resolved target set exceeds the authorized scope"
			}
		}
		return allowed, omitted, "", ""
	default:
		return nil, 0, report.ExecutionDeniedScope, "Nmap accepts only scoped IP, CIDR, or domain targets"
	}
}

func authorizeNmapHost(task scanner.Task, host string, hostsRequested int) error {
	if hostsRequested < 1 {
		hostsRequested = 1
	}
	return task.AuthorizedScope.Authorize(scope.Request{
		Host: host, Port: task.Port, Action: scope.ActionActive, Category: task.Category,
		Method: task.Method, Rate: task.Rate, Concurrency: task.Concurrency,
		HostsRequested: hostsRequested, At: time.Now(),
	})
}

func filterAuthorizedAddresses(task scanner.Task, addresses []netip.Addr) []string {
	unique := uniqueAddresses(addresses)
	allowed := make([]string, 0, len(unique))
	for _, address := range unique {
		if authorizeNmapHost(task, address.String(), 1) == nil {
			allowed = append(allowed, address.String())
		}
	}
	sort.Strings(allowed)
	return allowed
}

func uniqueAddresses(addresses []netip.Addr) []netip.Addr {
	seen := make(map[netip.Addr]struct{}, len(addresses))
	result := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		if !address.IsValid() {
			continue
		}
		address = address.Unmap()
		if _, exists := seen[address]; exists {
			continue
		}
		seen[address] = struct{}{}
		result = append(result, address)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Less(result[j]) })
	return result
}

func BuildArgs(task scanner.Task, requestedTargets []string) ([]string, []string, error) {
	if task.Port < 1 || task.Port > 65535 {
		return nil, nil, fmt.Errorf("authorized Nmap port is required")
	}
	if task.Rate < 1 || task.Rate > 1000 || task.Concurrency < 1 || task.Concurrency > 64 {
		return nil, nil, fmt.Errorf("Nmap rate and concurrency limits are invalid")
	}
	if task.Preset != "standard" && task.Preset != "deep" {
		return nil, nil, fmt.Errorf("Nmap preset is unsupported")
	}
	if len(requestedTargets) == 0 {
		return nil, nil, fmt.Errorf("at least one authorized Nmap target is required")
	}
	targets := make([]string, 0, len(requestedTargets))
	seen := make(map[string]struct{}, len(requestedTargets))
	var addressFamilySet, ipv6 bool
	for _, value := range requestedTargets {
		parsed, err := target.Parse(value)
		if err != nil || len(parsed) != 1 || (parsed[0].Kind != target.KindAddress && parsed[0].Kind != target.KindNetwork) || parsed[0].Port != 0 || parsed[0].Scheme != "" {
			return nil, nil, fmt.Errorf("Nmap target must be an IP address or CIDR")
		}
		if _, duplicate := seen[parsed[0].Host]; duplicate {
			continue
		}
		isIPv6 := targetIsIPv6(parsed[0])
		if addressFamilySet && ipv6 != isIPv6 {
			return nil, nil, fmt.Errorf("Nmap requires IPv4 and IPv6 address families to be scanned separately")
		}
		addressFamilySet, ipv6 = true, isIPv6
		seen[parsed[0].Host] = struct{}{}
		targets = append(targets, parsed[0].Host)
	}
	sort.Strings(targets)
	args := []string{"-n", "-Pn", "--disable-arp-ping", "-sT", "-sV"}
	if ipv6 {
		args = append(args, "-6")
	}
	if task.Preset == "deep" {
		args = append(args, "--version-intensity", "7")
	} else {
		args = append(args, "--version-light")
	}
	scripts := nmapStandardScripts
	if task.Preset == "deep" {
		scripts = nmapDeepScripts
	}
	args = append(args,
		"--script", scripts, "--script-timeout", nmapScriptTimeout,
		"--max-rate", strconv.Itoa(task.Rate),
		"--max-parallelism", strconv.Itoa(task.Concurrency),
		"-p", strconv.Itoa(task.Port), "--reason", "-oX", "-", "--",
	)
	args = append(args, targets...)
	return args, targets, nil
}

type nmapTargetGroup struct {
	ipv6    bool
	targets []string
}

func (group nmapTargetGroup) name() string {
	if group.ipv6 {
		return "IPv6"
	}
	return "IPv4"
}

func splitTargetsByFamily(requestedTargets []string) ([]nmapTargetGroup, error) {
	groups := []nmapTargetGroup{{targets: make([]string, 0)}, {ipv6: true, targets: make([]string, 0)}}
	for _, value := range requestedTargets {
		parsed, err := target.Parse(value)
		if err != nil || len(parsed) != 1 || (parsed[0].Kind != target.KindAddress && parsed[0].Kind != target.KindNetwork) || parsed[0].Port != 0 || parsed[0].Scheme != "" {
			return nil, fmt.Errorf("Nmap target must be an IP address or CIDR")
		}
		index := 0
		if targetIsIPv6(parsed[0]) {
			index = 1
		}
		groups[index].targets = append(groups[index].targets, parsed[0].Host)
	}
	result := make([]nmapTargetGroup, 0, len(groups))
	for _, group := range groups {
		if len(group.targets) > 0 {
			result = append(result, group)
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("at least one authorized Nmap target is required")
	}
	return result, nil
}

func targetIsIPv6(endpoint target.Target) bool {
	if endpoint.Kind == target.KindNetwork {
		prefix, err := netip.ParsePrefix(endpoint.Host)
		return err == nil && prefix.Addr().Is6()
	}
	address, err := netip.ParseAddr(endpoint.Host)
	return err == nil && address.Is6()
}

func Normalize(task scanner.Task, hosts []Host) scanner.ModuleResult {
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	collectedAt := time.Now().UTC()
	evidenceByID := make(map[string]report.Evidence)
	appendEvidence := func(evidence report.Evidence) {
		if evidence.ID == "" {
			result.Evidence = append(result.Evidence, evidence)
			return
		}
		if previous, exists := evidenceByID[evidence.ID]; exists {
			if !reflect.DeepEqual(previous, evidence) {
				result.Status = report.ExecutionFailedParse
				result.Reason = "Nmap produced conflicting observations with the same stable evidence ID"
			}
			return
		}
		evidenceByID[evidence.ID] = evidence
		result.Evidence = append(result.Evidence, evidence)
	}
	assetIndex := make(map[string]int)
	domainAssetID := ""
	if task.Target.Kind == target.KindDomain {
		domainAssetID = stableID("asset", "domain|"+task.Target.Host)
	}
	normalizedHosts := mergeAndSortHosts(hosts)
	if domainAssetID != "" && len(normalizedHosts) > 0 {
		result.Assets = append(result.Assets, report.Asset{
			ID: domainAssetID, Type: "domain", Name: task.Target.Host, Address: task.Target.Host,
			Source: "nmap", ConfidenceClass: report.ConfidenceInferred,
			ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceInferred), VerificationStatus: report.VerificationUnverified,
		})
		assetIndex[domainAssetID] = 0
	}
	for _, host := range normalizedHosts {
		hostID := stableID("asset", "host|"+host.Address)
		hostEvidenceID := stableID("evidence", "host|"+host.Address+"|"+host.State)
		hostInterpretation := "host " + host.Address + " is " + host.State
		hostConfidence := report.ClassifyConfidence([]report.Evidence{{
			CollectorID: "nmap", SourceType: "nmap_scan_result", Interpretation: hostInterpretation,
		}}, hostInterpretation)
		hostEvidence := report.Evidence{
			ID: hostEvidenceID, Kind: "nmap_host", SourceTool: "nmap", CollectorID: "nmap",
			SourceType: "nmap_scan_result", ObservationType: "host_state", ObservedValue: host.State,
			Interpretation: security.Redact(hostInterpretation), ConfidenceClass: hostConfidence,
			ConfidenceRationale: report.ConfidenceRationale(hostConfidence), VerificationStatus: report.VerificationUnverified,
			Summary: "Nmap observed host " + host.Address + " state " + host.State,
			Content: security.Redact(fmt.Sprintf("address=%s; state=%s", host.Address, host.State)), CollectedAt: collectedAt,
		}
		appendEvidence(hostEvidence)
		hostAsset := report.Asset{
			ID: hostID, Type: "host", Address: host.Address, Source: "nmap", ConfidenceClass: hostConfidence,
			ConfidenceRationale: report.ConfidenceRationale(hostConfidence), VerificationStatus: report.VerificationUnverified,
			EvidenceIDs: []string{hostEvidenceID}, Metadata: map[string]any{"state": host.State},
		}
		if len(host.Hostnames) > 0 {
			hostAsset.Name = host.Hostnames[0]
		}
		for _, script := range host.Scripts {
			if evidence, ok := nmapScriptEvidence(host.Address, 0, script, collectedAt); ok {
				appendEvidence(evidence)
				hostAsset.EvidenceIDs = append(hostAsset.EvidenceIDs, evidence.ID)
				addNmapScriptFindings(&result, hostID, host.Address, 0, script, evidence.ID)
			}
		}
		for _, port := range host.Ports {
			claims := serviceClaimsForPort(port)
			serviceName, _ := uniqueServiceClaimValue(claims, func(claim ServiceClaim) string { return claim.Service })
			if serviceName == "" {
				serviceName, _ = uniqueServiceClaimValue(claims, func(claim ServiceClaim) string { return claim.Product })
			}
			version, versionKnown := uniqueServiceClaimValue(claims, serviceClaimVersion)
			if !versionKnown {
				version = ""
			}
			version = security.Redact(version)
			stateContent := fmt.Sprintf("%s/%d state=%s", port.Protocol, port.Port, port.State)
			if port.Reason != "" {
				stateContent += " reason=" + port.Reason
			}
			stateEvidenceID := stableID("evidence", fmt.Sprintf("port-state|%s|%s|%d|%s|%s", host.Address, port.Protocol, port.Port, port.State, port.Reason))
			stateInterpretation := fmt.Sprintf("port %d/%s state is %s", port.Port, port.Protocol, port.State)
			stateConfidence := report.ClassifyConfidence([]report.Evidence{{
				CollectorID: "nmap", SourceType: "nmap_port_scan", Interpretation: stateInterpretation,
			}}, stateInterpretation)
			stateRationale := report.ConfidenceRationale(stateConfidence)
			stateEvidence := report.Evidence{
				ID: stateEvidenceID, Kind: "nmap_port", SourceTool: "nmap", CollectorID: "nmap",
				SourceType: "nmap_port_scan", ObservationType: "port_state", ObservedValue: port.State,
				Interpretation: security.Redact(stateInterpretation), ConfidenceClass: stateConfidence,
				ConfidenceRationale: stateRationale, VerificationStatus: report.VerificationUnverified,
				Summary: fmt.Sprintf("Nmap reported %s/%d %s", port.Protocol, port.Port, port.State),
				Content: security.Redact(stateContent), CollectedAt: collectedAt,
			}
			appendEvidence(stateEvidence)
			hostAsset.EvidenceIDs = append(hostAsset.EvidenceIDs, stateEvidenceID)

			serviceID := stableID("service", fmt.Sprintf("%s|%s|%d", host.Address, port.Protocol, port.Port))
			serviceEvidenceIDs := make([]string, 0, len(claims)*2)
			identificationEvidenceID, bannerEvidenceID := "", ""
			for _, claim := range claims {
				if claim.Tunnel != "" {
					interpretation := "Nmap identified a service tunnel as " + claim.Tunnel
					evidenceID := stableID("evidence", "service-tunnel|"+serviceID+"|"+claim.Tunnel)
					appendEvidence(report.Evidence{
						ID: evidenceID, Kind: "nmap_service_tunnel", SourceTool: "nmap", CollectorID: "nmap", SubjectID: serviceID,
						SourceType: "nmap_service_probe", ObservationType: "service_tunnel", ObservedValue: security.Redact(claim.Tunnel),
						Interpretation: security.Redact(interpretation), ConfidenceClass: report.ConfidenceInferred,
						ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceInferred), VerificationStatus: report.VerificationUnverified,
						Summary: fmt.Sprintf("Nmap reported service tunnel metadata for %s/%d", port.Protocol, port.Port),
						Content: "tunnel=" + security.Redact(claim.Tunnel), CollectedAt: collectedAt,
					})
					serviceEvidenceIDs = append(serviceEvidenceIDs, evidenceID)
				}
				serviceClaimName := claim.Service
				if serviceClaimName == "" {
					serviceClaimName = claim.Product
				}
				if serviceClaimName != "" {
					interpretation := "Nmap identified service as " + serviceClaimName
					identity := "service-identification|" + serviceID + "|" + serviceClaimName
					if claim.UpstreamConfidence != "" {
						identity += "|upstream-confidence|" + claim.UpstreamConfidence
					}
					evidenceID := stableID("evidence", identity)
					appendEvidence(report.Evidence{
						ID: evidenceID, Kind: "nmap_service", SourceTool: "nmap", CollectorID: "nmap", SubjectID: serviceID,
						SourceType: "nmap_service_probe", ObservationType: "service_identification", ObservedValue: security.Redact(serviceClaimName),
						Interpretation: security.Redact(interpretation), ConfidenceClass: report.ConfidenceInferred,
						ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceInferred), VerificationStatus: report.VerificationUnverified,
						Summary: fmt.Sprintf("Nmap identified a service on %s/%d", port.Protocol, port.Port),
						Content: "service=" + security.Redact(serviceClaimName), CollectedAt: collectedAt,
						UpstreamConfidence: security.Redact(claim.UpstreamConfidence),
					})
					serviceEvidenceIDs = append(serviceEvidenceIDs, evidenceID)
					if identificationEvidenceID == "" {
						identificationEvidenceID = evidenceID
					}
				} else if claim.UpstreamConfidence != "" {
					interpretation := "Nmap reported a service-match confidence estimate"
					evidenceID := stableID("evidence", "service-confidence|"+serviceID+"|"+claim.UpstreamConfidence)
					appendEvidence(report.Evidence{
						ID: evidenceID, Kind: "nmap_service_confidence", SourceTool: "nmap", CollectorID: "nmap", SubjectID: serviceID,
						SourceType: "tool_output", ObservationType: "upstream_service_confidence", ObservedValue: security.Redact(claim.UpstreamConfidence),
						Interpretation: interpretation, ConfidenceClass: report.ConfidenceInferred,
						ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceInferred), VerificationStatus: report.VerificationUnverified,
						Summary: fmt.Sprintf("Nmap supplied a service-match estimate for %s/%d", port.Protocol, port.Port),
						Content: "upstream_confidence=" + security.Redact(claim.UpstreamConfidence), CollectedAt: collectedAt,
						UpstreamConfidence: security.Redact(claim.UpstreamConfidence),
					})
					serviceEvidenceIDs = append(serviceEvidenceIDs, evidenceID)
				}
				if claimedVersion := serviceClaimVersion(claim); claimedVersion != "" {
					interpretation := "service claims " + claimedVersion
					evidenceID := stableID("evidence", "service-banner|"+serviceID+"|"+claimedVersion)
					content := "version=" + claimedVersion
					if claim.Service != "" {
						content = "service=" + claim.Service + " " + content
					}
					appendEvidence(report.Evidence{
						ID: evidenceID, Kind: "nmap_service", SourceTool: "nmap", CollectorID: "nmap", SubjectID: serviceID,
						SourceType: report.EvidenceSourceSelfReported, ObservationType: "service_banner", ObservedValue: security.Redact(claimedVersion),
						Interpretation: security.Redact(interpretation), ConfidenceClass: report.ConfidenceSelfReported,
						ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceSelfReported), VerificationStatus: report.VerificationUnverified,
						Summary: fmt.Sprintf("Nmap retained a service banner for %s/%d", port.Protocol, port.Port),
						Content: security.Redact(content), CollectedAt: collectedAt,
					})
					serviceEvidenceIDs = append(serviceEvidenceIDs, evidenceID)
					if bannerEvidenceID == "" {
						bannerEvidenceID = evidenceID
					}
				}
			}
			hostAsset.EvidenceIDs = append(hostAsset.EvidenceIDs, serviceEvidenceIDs...)
			var identificationClaim, bannerClaim string
			for _, claim := range claims {
				if identificationClaim == "" && claim.Service != "" {
					identificationClaim = "Nmap identified service as " + claim.Service
				}
				if bannerClaim == "" {
					if claimedVersion := serviceClaimVersion(claim); claimedVersion != "" {
						bannerClaim = "service claims " + claimedVersion
					}
				}
			}
			identificationAssessment := report.AssessConfidence(result.Evidence, serviceID, "service_identification", identificationClaim)
			bannerAssessment := report.AssessConfidence(result.Evidence, serviceID, "service_banner", bannerClaim)
			tunnelAssessment := report.AssessConfidence(result.Evidence, serviceID, "service_tunnel", "")
			serviceAssessment := report.ConfidenceAssessment{Class: report.ConfidenceUnknown, VerificationStatus: report.VerificationUnknown, Rationale: report.ConfidenceRationale(report.ConfidenceUnknown)}
			if identificationAssessment.VerificationStatus == report.VerificationConflicted || bannerAssessment.VerificationStatus == report.VerificationConflicted || tunnelAssessment.VerificationStatus == report.VerificationConflicted {
				serviceAssessment = report.ConfidenceAssessment{Class: report.ConfidenceUnknown, VerificationStatus: report.VerificationConflicted, Rationale: "Nmap returned conflicting service identification observations."}
			} else if bannerEvidenceID != "" {
				serviceAssessment = bannerAssessment
			} else if identificationEvidenceID != "" {
				serviceAssessment = identificationAssessment
			}
			service := report.Service{
				ID: serviceID, Port: port.Port, Protocol: port.Protocol, State: port.State,
				Name: security.Redact(serviceName), Version: version, Source: "nmap",
				ConfidenceClass: serviceAssessment.Class, ConfidenceRationale: serviceAssessment.Rationale,
				VerificationStatus: serviceAssessment.VerificationStatus,
				EvidenceIDs:        []string{stateEvidenceID},
			}
			service.EvidenceIDs = append(service.EvidenceIDs, serviceEvidenceIDs...)
			for _, script := range port.Scripts {
				if scriptEvidence, ok := nmapScriptEvidence(host.Address, port.Port, script, collectedAt); ok {
					appendEvidence(scriptEvidence)
					service.EvidenceIDs = append(service.EvidenceIDs, scriptEvidence.ID)
					hostAsset.EvidenceIDs = append(hostAsset.EvidenceIDs, scriptEvidence.ID)
					addNmapScriptFindings(&result, hostID, host.Address, port.Port, script, scriptEvidence.ID)
				}
			}
			hostAsset.Services = append(hostAsset.Services, service)
			if port.State == "open" {
				exposes := graphRelation(hostID, serviceID, report.RelationExposes, stateEvidenceID)
				exposes.ConfidenceClass = stateConfidence
				exposes.ConfidenceRationale = stateRationale
				exposes.VerificationStatus = report.VerificationUnverified
				result.Relations = append(result.Relations, exposes)
				runsEvidenceID, runsAssessment := identificationEvidenceID, identificationAssessment
				if runsEvidenceID == "" {
					runsEvidenceID, runsAssessment = bannerEvidenceID, bannerAssessment
				}
				if runsEvidenceID != "" && serviceAssessment.VerificationStatus != report.VerificationConflicted && runsAssessment.VerificationStatus != report.VerificationConflicted {
					runs := graphRelation(hostID, serviceID, report.RelationRuns, runsEvidenceID)
					runs.ConfidenceClass = runsAssessment.Class
					runs.ConfidenceRationale = runsAssessment.Rationale
					runs.VerificationStatus = runsAssessment.VerificationStatus
					result.Relations = append(result.Relations, runs)
				}
			}
		}
		result.Assets = append(result.Assets, hostAsset)
		if domainAssetID != "" {
			resolutionEvidenceID := stableID("evidence", "resolution|"+task.Target.Host+"|"+host.Address)
			interpretation := fmt.Sprintf("Nmap processed the explicitly scoped address %s for domain %s", host.Address, task.Target.Host)
			resolutionConfidence := report.ClassifyConfidence([]report.Evidence{{
				CollectorID: "nmap", SourceType: "nmap_target_mapping", Interpretation: interpretation,
			}}, interpretation)
			appendEvidence(report.Evidence{
				ID: resolutionEvidenceID, Kind: "nmap_target_mapping", SourceTool: "nmap", CollectorID: "nmap",
				SourceType: "nmap_target_mapping", ObservationType: "target_mapping", ObservedValue: host.Address,
				Interpretation: security.Redact(interpretation), ConfidenceClass: resolutionConfidence,
				ConfidenceRationale: report.ConfidenceRationale(resolutionConfidence), VerificationStatus: report.VerificationUnverified,
				Summary: "Nmap processed an explicitly scoped address for " + task.Target.Host,
				Content: fmt.Sprintf("%s was mapped to the explicitly scoped address %s for this execution", task.Target.Host, host.Address), CollectedAt: collectedAt,
			})
			asset := &result.Assets[assetIndex[domainAssetID]]
			asset.EvidenceIDs = append(asset.EvidenceIDs, resolutionEvidenceID)
			resolves := graphRelation(domainAssetID, hostID, report.RelationResolvesTo, resolutionEvidenceID)
			resolves.ConfidenceClass = resolutionConfidence
			resolves.ConfidenceRationale = report.ConfidenceRationale(resolutionConfidence)
			resolves.VerificationStatus = report.VerificationUnverified
			result.Relations = append(result.Relations, resolves)
		}
	}
	return result
}

func nmapScriptEvidence(address string, port int, script ScriptResult, collectedAt time.Time) (report.Evidence, bool) {
	scriptID := strings.TrimSpace(script.ID)
	output := safeNmapScriptOutput(script.Output)
	if !knownNmapScript(scriptID) || output == "" {
		return report.Evidence{}, false
	}
	location := "host"
	if port > 0 {
		location = fmt.Sprintf("TCP port %d", port)
	}
	content := fmt.Sprintf("script=%s; output=%s", scriptID, output)
	id := stableID("evidence", fmt.Sprintf("nmap-script|%s|%d|%s|%s", address, port, scriptID, output))
	interpretation := fmt.Sprintf("Nmap script %s returned structured protocol metadata", scriptID)
	confidenceClass := report.ClassifyConfidence([]report.Evidence{{
		CollectorID: "nmap", SourceType: "tool_interpretation", Interpretation: interpretation,
	}}, interpretation)
	return report.Evidence{
		ID: id, Kind: "nmap_script", SourceTool: "nmap",
		CollectorID: "nmap", SourceType: "tool_interpretation", ObservationType: "nmap_script_result",
		ObservedValue: security.Redact(output), Interpretation: security.Redact(interpretation),
		ConfidenceClass: confidenceClass, ConfidenceRationale: report.ConfidenceRationale(confidenceClass),
		VerificationStatus: report.VerificationUnverified,
		Summary:            fmt.Sprintf("Nmap %s script returned metadata for %s on %s", scriptID, address, location),
		Content:            security.Redact(content), CollectedAt: collectedAt,
	}, true
}

func knownNmapScript(id string) bool {
	switch id {
	case "smb-protocols", "smb2-security-mode", "ssh2-enum-algos", "smb-security-mode", "rdp-enum-encryption":
		return true
	default:
		return false
	}
}

type nmapScriptObservation struct {
	rule        string
	title       string
	observed    string
	impact      string
	severity    string
	remediation string
}

func addNmapScriptFindings(result *scanner.ModuleResult, hostID, address string, port int, script ScriptResult, evidenceID string) {
	for _, observation := range nmapScriptObservations(script) {
		detail := fmt.Sprintf("Nmap script %s observed %s on %s", script.ID, observation.observed, address)
		if port > 0 {
			detail += fmt.Sprintf(" port %d", port)
		}
		confidenceEvidence := report.Evidence{CollectorID: "nmap", SourceType: "tool_interpretation", Interpretation: detail}
		confidenceClass := report.ClassifyConfidence([]report.Evidence{confidenceEvidence}, detail)
		result.Findings = append(result.Findings, report.Finding{
			ID:    stableID("nmap-script-finding", fmt.Sprintf("%s|%d|%s|%s", address, port, script.ID, observation.rule)),
			Title: observation.title, Description: detail + ". " + observation.impact,
			Rationale: detail + ". " + observation.impact, Category: "network_service_configuration",
			Severity: observation.severity, Asset: hostID, EvidenceID: evidenceID,
			EvidenceIDs: []string{evidenceID}, SourceTool: "nmap", ConfidenceClass: confidenceClass,
			ConfidenceRationale: report.ConfidenceRationale(confidenceClass), VerificationStatus: report.VerificationUnverified,
			Remediation: observation.remediation,
		})
	}
}

func nmapScriptObservations(script ScriptResult) []nmapScriptObservation {
	output := safeNmapScriptOutput(script.Output)
	lower := strings.ToLower(output)
	if output == "" {
		return nil
	}
	switch script.ID {
	case "smb-protocols":
		if strings.Contains(lower, "smbv1") || strings.Contains(lower, "nt lm 0.12") {
			return []nmapScriptObservation{{
				rule: "smbv1-enabled", title: "SMBv1 protocol is enabled", observed: "the SMBv1 dialect",
				impact: "SMBv1 is obsolete and exposes the service to well-known protocol weaknesses.", severity: "high",
				remediation: "Disable SMBv1 and verify clients use SMBv2 or SMBv3.",
			}}
		}
	case "smb2-security-mode", "smb-security-mode":
		normalized := strings.ReplaceAll(lower, "_", " ")
		if strings.Contains(normalized, "message signing disabled") || strings.Contains(normalized, "message signing enabled but not required") || strings.Contains(normalized, "message signing supported but not required") {
			return []nmapScriptObservation{{
				rule: "smb-signing-not-required", title: "SMB message signing is not required", observed: "SMB message signing disabled or not required",
				impact: "Clients may negotiate unsigned SMB messages, increasing exposure to relay and on-path tampering risks.", severity: "medium",
				remediation: "Require SMB message signing on the server and verify client compatibility.",
			}}
		}
	case "ssh2-enum-algos":
		weak := weakSSHAlgorithms(output)
		observations := make([]nmapScriptObservation, 0, len(weak))
		for _, algorithm := range weak {
			observations = append(observations, nmapScriptObservation{
				rule:     "weak-ssh-algorithm-" + strings.ToLower(algorithm),
				title:    "SSH offers a deprecated cryptographic algorithm",
				observed: "SSH algorithm " + algorithm,
				impact:   "Deprecated SSH algorithms can weaken confidentiality or integrity when negotiated by a compatible client.",
				severity: "medium", remediation: "Disable deprecated SSH key, key-exchange, cipher, and MAC algorithms; keep only currently supported strong options.",
			})
		}
		return observations
	case "rdp-enum-encryption":
		observed := ""
		for _, cipher := range []string{"40-bit rc4", "56-bit rc4"} {
			if strings.Contains(lower, cipher+": success") {
				if observed != "" {
					observed += ", "
				}
				observed += cipher
			}
		}
		if observed == "" && strings.Contains(lower, "rdp encryption level: low") {
			observed = "low RDP encryption level"
		}
		if observed != "" {
			return []nmapScriptObservation{{
				rule: "weak-rdp-encryption", title: "RDP accepts weak encryption",
				observed: observed, impact: "Weak RDP encryption may not provide adequate confidentiality for remote sessions.",
				severity: "medium", remediation: "Disable weak RDP encryption options and require a strong security layer and encryption level.",
			}}
		}
	}
	return nil
}

func weakSSHAlgorithms(output string) []string {
	known := map[string]struct{}{
		"arcfour": {}, "arcfour128": {}, "arcfour256": {}, "blowfish-cbc": {}, "cast128-cbc": {},
		"diffie-hellman-group1-sha1": {}, "3des-cbc": {}, "hmac-md5": {}, "hmac-md5-96": {}, "ssh-dss": {}, "ssh-rsa": {},
	}
	matched := make(map[string]struct{})
	for _, field := range strings.Fields(strings.ToLower(output)) {
		algorithm := strings.Trim(field, "[](){}:;,.")
		if _, ok := known[algorithm]; ok {
			matched[algorithm] = struct{}{}
		}
	}
	result := make([]string, 0, len(matched))
	for algorithm := range matched {
		result = append(result, algorithm)
	}
	sort.Strings(result)
	return result
}

func graphRelation(from, to string, relationType report.RelationType, evidenceID string) report.Relation {
	id := stableID("relation", fmt.Sprintf("%s|%s|%s", from, relationType, to))
	return report.Relation{ID: id, FromID: from, ToID: to, Type: relationType, Source: "nmap", EvidenceIDs: []string{evidenceID}}
}

func uniqueServiceClaimValue(claims []ServiceClaim, value func(ServiceClaim) string) (string, bool) {
	unique := ""
	for _, claim := range claims {
		candidate := strings.TrimSpace(value(claim))
		if candidate == "" {
			continue
		}
		if unique == "" {
			unique = candidate
			continue
		}
		if candidate != unique {
			return "", false
		}
	}
	return unique, unique != ""
}

func serviceClaimVersion(claim ServiceClaim) string {
	parts := make([]string, 0, 3)
	for _, value := range []string{claim.Product, claim.Version, claim.ExtraInfo} {
		if value = strings.TrimSpace(value); value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " ")
}

func stableID(prefix, value string) string {
	digest := sha256.Sum256([]byte(value))
	return prefix + "-" + hex.EncodeToString(digest[:10])
}
