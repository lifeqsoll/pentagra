package report

import (
	"fmt"
	"io"
	"strings"

	"penta/internal/security"
)

// WriteComparisonMarkdown renders a comparison without embedding raw report
// bodies. Entity labels and warnings are redacted and Markdown-escaped.
func WriteComparisonMarkdown(w io.Writer, comparison ScanComparison) error {
	if w == nil {
		return fmt.Errorf("comparison Markdown writer must not be nil")
	}
	if comparison.SchemaVersion != 2 || strings.TrimSpace(comparison.BaseScanID) == "" || strings.TrimSpace(comparison.CurrentScanID) == "" || comparison.BaseScanID == comparison.CurrentScanID {
		return fmt.Errorf("comparison Markdown requires schema version 2 and two distinct scan IDs")
	}
	if _, err := fmt.Fprintf(w, "# Scan comparison\n\nBase scan: `%s`\n\nCurrent scan: `%s`\n\nSchema version: %d\n\n",
		escapeMarkdown(security.Redact(comparison.BaseScanID)), escapeMarkdown(security.Redact(comparison.CurrentScanID)), comparison.SchemaVersion); err != nil {
		return fmt.Errorf("write comparison heading: %w", err)
	}
	if _, err := fmt.Fprintf(w, "## Summary\n\n- Added: %d\n- Removed: %d\n- Changed: %d\n- Unchanged: %d\n- Not observed: %d\n- Indeterminate: %d\n\n",
		len(comparison.Added), len(comparison.Removed), len(comparison.Changed), len(comparison.Unchanged), len(comparison.NotObserved), len(comparison.Indeterminate)); err != nil {
		return fmt.Errorf("write comparison summary: %w", err)
	}
	if len(comparison.Warnings) == 0 {
		if _, err := io.WriteString(w, "## Comparability warnings\n\nNone.\n\n"); err != nil {
			return fmt.Errorf("write comparison warnings: %w", err)
		}
	} else {
		if _, err := io.WriteString(w, "## Comparability warnings\n\n"); err != nil {
			return fmt.Errorf("write comparison warnings: %w", err)
		}
		for _, warning := range comparison.Warnings {
			if _, err := fmt.Fprintf(w, "- %s\n", escapeMarkdown(security.Redact(warning))); err != nil {
				return fmt.Errorf("write comparison warning: %w", err)
			}
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return fmt.Errorf("finish comparison warnings: %w", err)
		}
	}
	groups := []struct {
		name  string
		items []ComparisonChange
	}{
		{"Added", comparison.Added}, {"Removed", comparison.Removed}, {"Changed", comparison.Changed},
		{"Unchanged", comparison.Unchanged}, {"Not observed", comparison.NotObserved}, {"Indeterminate", comparison.Indeterminate},
	}
	for _, group := range groups {
		if _, err := fmt.Fprintf(w, "## %s\n\n", group.name); err != nil {
			return fmt.Errorf("write %s heading: %w", strings.ToLower(group.name), err)
		}
		if len(group.items) == 0 {
			if _, err := io.WriteString(w, "No entities in this state.\n\n"); err != nil {
				return fmt.Errorf("write empty %s state: %w", strings.ToLower(group.name), err)
			}
			continue
		}
		for _, item := range group.items {
			if _, err := fmt.Fprintf(w, "- **%s** `%s`: %s\n", escapeMarkdown(security.Redact(item.EntityType)), escapeMarkdown(security.Redact(item.ID)), escapeMarkdown(security.Redact(item.Name))); err != nil {
				return fmt.Errorf("write %s entity: %w", strings.ToLower(group.name), err)
			}
			if len(item.EvidenceAdded) > 0 {
				if _, err := fmt.Fprintf(w, "  - Evidence added: %s\n", escapeMarkdown(security.Redact(strings.Join(item.EvidenceAdded, ", ")))); err != nil {
					return fmt.Errorf("write evidence additions: %w", err)
				}
			}
			if len(item.EvidenceRemoved) > 0 {
				if _, err := fmt.Fprintf(w, "  - Evidence removed: %s\n", escapeMarkdown(security.Redact(strings.Join(item.EvidenceRemoved, ", ")))); err != nil {
					return fmt.Errorf("write evidence removals: %w", err)
				}
			}
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return fmt.Errorf("finish %s entities: %w", strings.ToLower(group.name), err)
		}
	}
	return nil
}
