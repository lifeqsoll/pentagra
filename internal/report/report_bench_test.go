package report

import (
	"io"
	"strconv"
	"testing"
	"time"
)

func syntheticBenchmarkReport(size int) Report {
	reportValue := Report{
		ID: "synthetic-benchmark-report", Title: "Synthetic report benchmark",
		GeneratedAt: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		Scope:       AuditScope{Engagement: "synthetic-lab", Targets: []string{"127.0.0.1"}},
		Assets:      make([]Asset, 0, size), Findings: make([]Finding, 0, size), Evidence: make([]Evidence, 0, size),
	}
	for index := 0; index < size; index++ {
		suffix := strconv.Itoa(index)
		assetID, evidenceID := "asset-"+suffix, "evidence-"+suffix
		reportValue.Assets = append(reportValue.Assets, Asset{ID: assetID, Type: "host", Name: "fixture-" + suffix + ".invalid", Address: "127.0.0.1"})
		reportValue.Evidence = append(reportValue.Evidence, Evidence{ID: evidenceID, Kind: "fixture", Summary: "synthetic benchmark evidence"})
		reportValue.Findings = append(reportValue.Findings, Finding{
			ID: "finding-" + suffix, Title: "Synthetic configuration observation " + suffix,
			Description: "Generated locally for a bounded report benchmark.", Category: "configuration", Severity: "low",
			Asset: assetID, EvidenceID: evidenceID,
		})
	}
	return reportValue
}

func BenchmarkWriteJSONSyntheticReport(b *testing.B) {
	for _, size := range []int{100, 1000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			input := syntheticBenchmarkReport(size)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := WriteJSON(io.Discard, input); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkWriteMarkdownSyntheticReport(b *testing.B) {
	for _, size := range []int{100, 1000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			input := syntheticBenchmarkReport(size)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := WriteMarkdown(io.Discard, input); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCompareSyntheticReports(b *testing.B) {
	for _, size := range []int{100, 1000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			base := syntheticBenchmarkReport(size)
			current := syntheticBenchmarkReport(size)
			current.ID = "synthetic-current-report"
			base.ID = "synthetic-base-report"
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := CompareReports("synthetic-base-report", "synthetic-current-report", base, current); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
