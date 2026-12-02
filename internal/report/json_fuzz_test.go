package report

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func FuzzReportJSONDecodeAndValidateIsBounded(f *testing.F) {
	f.Add([]byte(`{"generated_at":"2026-12-02T00:00:00Z","assets":[],"evidence":[]}`))
	f.Add([]byte(`{"generated_at":"not-a-time","relations":[{}]}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		var parsed Report
		if err := json.Unmarshal(data, &parsed); err == nil {
			_ = parsed.Validate()
		}
	})
}

func FuzzMarkdownWriterHandlesUntrustedText(f *testing.F) {
	f.Add("<script>alert(1)</script>\n```\x00 password: synthetic-secret")
	f.Add("[link](javascript:alert(1)) ### heading")
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 16<<10 {
			t.Skip()
		}
		untrusted := input
		parsed := Report{
			GeneratedAt: time.Date(2026, time.December, 2, 0, 0, 0, 0, time.UTC),
			Title:       untrusted, Summary: untrusted,
			Scope:       AuditScope{Engagement: untrusted, Targets: []string{untrusted}},
			Methodology: []string{untrusted}, Appendix: []string{untrusted},
		}
		var output bytes.Buffer
		if err := WriteMarkdown(&output, parsed); err != nil {
			return
		}
		if output.Len() > 1<<20 {
			t.Fatalf("bounded input produced excessive Markdown output: %d bytes", output.Len())
		}
	})
}
