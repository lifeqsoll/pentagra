package app

import (
	"io"
	"strings"
	"time"

	"penta/internal/scanner"
	"penta/internal/scope"
)

type scopePreviewGrants struct {
	DeclaredAuthorized bool     `json:"declared_authorized"`
	ExactDomains       []string `json:"exact_domains,omitempty"`
	WildcardDomains    []string `json:"wildcard_domains,omitempty"`
	IPs                []string `json:"ips,omitempty"`
	CIDRs              []string `json:"cidrs,omitempty"`
	ExpiresAt          string   `json:"expires_at,omitempty"`
}

func writeScanScopePreview(out io.Writer, plan scanner.Plan, current scope.Scope, safeScope string, runBudget time.Duration) error {
	grants := scopePreviewGrants{
		DeclaredAuthorized: current.Engagement.Authorized, IPs: current.Targets.IPs,
		CIDRs: current.Targets.CIDRs, ExpiresAt: current.Engagement.ExpiresAt,
	}
	for _, domain := range current.Targets.Domains {
		if strings.HasPrefix(domain, "*.") {
			grants.WildcardDomains = append(grants.WildcardDomains, domain)
		} else {
			grants.ExactDomains = append(grants.ExactDomains, domain)
		}
	}
	plan.ScopeReference = scopeReference(safeScope)
	if plan.ScopeRestrictions != nil {
		plan.ScopeRestrictions = cloneScopeRestrictions(plan.ScopeRestrictions)
		plan.ScopeRestrictions.PostConsent = plan.PostConsentGranted
	}
	return writeJSON(out, struct {
		scanner.Plan
		ScopePreview          scopePreviewGrants `json:"scope_preview"`
		RunBudget             time.Duration      `json:"run_budget_ns,omitempty"`
		AdaptiveWorkUnplanned bool               `json:"adaptive_work_unplanned,omitempty"`
	}{
		Plan: plan, ScopePreview: grants, RunBudget: runBudget,
		AdaptiveWorkUnplanned: plan.ProfileID == "blackbox-full",
	})
}
