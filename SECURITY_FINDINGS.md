# Security Findings

This file records a security issue found during implementation. It is not a full repository security review.

## SF-001 — Unbounded mail protocol response line

- **Severity:** Medium
- **Status:** Fixed
- **Affected code:** The initial Task 9 implementation of the mail TLS adapter's response-line reader.
- **Evidence:** The initial reader used `ReadString('\n')` and checked the 8 KiB limit only after the full line had been accumulated. A peer could withhold a line delimiter and send a much larger response during an authorized mail-service probe.
- **Impact:** Excessive memory use could disrupt the audit process or host.
- **Fix:** The reader now uses bounded `ReadSlice` fragments and rejects a line as soon as it exceeds 8 KiB. A regression test feeds a 1 MiB delimiter-free input and verifies rejection after a small bounded read.
- **Verification:** `./scripts/go.sh test ./internal/scanner/adapters/email -count=1` passed after the fix.
- **CVE/CVSS:** None assigned; no external advisory or score is claimed.

A full repository security assessment has not been completed. This file documents only the bounded-read issue above.
