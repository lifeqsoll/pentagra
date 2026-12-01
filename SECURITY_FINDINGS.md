# Security Findings

This file records issues identified in the static, offline source review of commit `8ad3c5c`. That review did not contact targets or run dynamic penetration tests. Findings below are fixed in the current worktree; verification status is recorded per item.

## SF-001 — Unbounded mail protocol response line

- **Severity:** Medium
- **Status:** Fixed before the repository review
- **Affected code:** The initial Task 9 implementation of the mail TLS adapter's response-line reader.
- **Evidence:** The initial reader used `ReadString('\n')` and checked the 8 KiB limit only after the full line had been accumulated. A peer could withhold a line delimiter and send a much larger response during an authorized mail-service probe.
- **Impact:** Excessive memory use could disrupt the audit process or host.
- **Fix:** The reader now uses bounded `ReadSlice` fragments and rejects a line as soon as it exceeds 8 KiB. A regression test feeds a 1 MiB delimiter-free input and verifies rejection after a small bounded read.
- **Verification:** `./scripts/go.sh test ./internal/scanner/adapters/email -count=1` passed when the fix was implemented.
- **CVE/CVSS:** None assigned; no external advisory or score is claimed.

## SF-002 — Nmap host discovery exceeded the authorized port set

- **Severity:** Low
- **Status:** Fixed and verified
- **Affected code:** `internal/scanner/adapters/nmap/adapter.go`
- **Evidence:** The adapter authorized the task's selected port and supplied it to Nmap with `-p`, but omitted the host-discovery override. Nmap's default host discovery sends separate probes, including TCP probes to ports 80 and 443 and ICMP probes. On local Ethernet, Nmap may also perform implicit ARP/ND discovery unless disabled.
- **Impact:** A scan limited to a specific authorized port could still touch services on other ports on the same target.
- **Fix:** Nmap arguments now include `-Pn --disable-arp-ping`, while retaining the existing explicit target list and selected-port scan.
- **Regression test:** `TestBuildArgsUsesScopedConnectAndStructuredOutput` verifies both discovery controls are present in standard and deep presets and the chosen port is retained.
- **Verification:** `./scripts/go.sh test -p 1 ./... -count=1` passed.
- **CVE/CVSS:** None assigned; this is a scope-enforcement issue in PENTAGRA, not a claimed third-party vulnerability.

## SF-003 — Running tasks outlived the authorized time window

- **Severity:** Low
- **Status:** Fixed and verified
- **Affected code:** `internal/scanner/scheduler.go` and `internal/scope/authorize.go`
- **Evidence:** Scope authorization checked expiry and the active time window at request time. The scheduler then bounded a running task only by parent cancellation and the configured task timeout, so a task started near the window end could continue beyond it.
- **Impact:** Probes could continue against the same authorized target after the explicit engagement time boundary.
- **Fix:** `Scope.ExecutionDeadline` derives the end of the active continuous time-window interval and combines it with engagement expiry. The scheduler uses the earlier scope deadline or task timeout and reports scope expiry explicitly.
- **Regression tests:** `TestExecutionDeadlineUsesActiveWindowAndEngagementExpiry`, `TestExecutionDeadlineUnavailableOutsideWindowOrWithoutTimeLimits`, and `TestSchedulerCancelsTaskAtScopeTimeWindowEnd` cover deadline selection and task cancellation.
- **Verification:** `./scripts/go.sh test -p 1 ./... -count=1` passed.
- **CVE/CVSS:** None assigned; no external advisory or score is claimed.
