package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"penta/internal/report"
	"penta/internal/storage"
)

func TestSavedResumeRequiresCurrentScopeAndSeparateAuthorization(t *testing.T) {
	calls := 0
	var gotID, gotScope string
	var gotOptions report.MarkdownOptions
	model := NewHomeModel()
	model.screen = screenSaved
	model.saved = savedBrowser{
		detail: true,
		rows:   []storage.SavedAudit{{ID: "scan-selected", Status: "partial", Tasks: storage.SavedAuditTaskCounts{Pending: 2}}},
		resume: func(_ context.Context, id, scope string, opts report.MarkdownOptions) (ReportPreview, error) {
			calls++
			gotID, gotScope = id, scope
			gotOptions = opts
			return ReportPreview{Markdown: "resumed report", Attempt: 2, Latest: 2}, nil
		},
	}

	model = typeText(model, "r")
	if !strings.Contains(model.View().Content, "scope file") || calls != 0 {
		t.Fatalf("resume should first request a current scope without starting work: calls=%d view=%q", calls, model.View().Content)
	}
	model, _ = press(model, "enter")
	if calls != 0 || !strings.Contains(model.View().Content, "required") {
		t.Fatalf("empty scope should be rejected: calls=%d view=%q", calls, model.View().Content)
	}
	model = typeText(model, "/tmp/current-scope.yaml")
	model, _ = press(model, "enter")
	if calls != 0 || !strings.Contains(model.View().Content, "scan-selected") || !strings.Contains(model.View().Content, "POST") {
		t.Fatalf("resume confirmation should identify the scan and excluded POST checks: calls=%d view=%q", calls, model.View().Content)
	}
	model = typeText(model, "no")
	model, _ = press(model, "enter")
	if calls != 0 || !strings.Contains(model.View().Content, "Type YES") {
		t.Fatalf("non-YES input should not start resume: calls=%d view=%q", calls, model.View().Content)
	}
	model.saved.resumeConsent = ""
	model = typeText(model, "YES")
	var command tea.Cmd
	model, command = press(model, "enter")
	if command == nil || calls != 0 {
		t.Fatalf("YES should schedule the resume callback asynchronously: calls=%d cmd=%v", calls, command != nil)
	}
	message := command()
	if calls != 1 || gotID != "scan-selected" || gotScope != "/tmp/current-scope.yaml" || gotOptions.Language != report.ReportLanguageEnglish || gotOptions.Variant != report.ReportVariantClient {
		t.Fatalf("resume callback received wrong selection, scope, or report defaults: calls=%d id=%q scope=%q options=%#v", calls, gotID, gotScope, gotOptions)
	}
	updated, _ := model.Update(message)
	model = updated.(HomeModel)
	if !model.saved.preview || !strings.Contains(model.View().Content, "resumed report") {
		t.Fatalf("successful resume should open the selected report: %q", model.View().Content)
	}
}

func TestSavedResumeCancellationIgnoresLateResult(t *testing.T) {
	started := make(chan struct{})
	finished := make(chan tea.Msg, 1)
	model := NewHomeModel()
	model.screen = screenSaved
	model.saved = savedBrowser{detail: true, rows: []storage.SavedAudit{{ID: "scan-a", Status: "partial", Tasks: storage.SavedAuditTaskCounts{Pending: 1}}}, resume: func(ctx context.Context, _, _ string, _ report.MarkdownOptions) (ReportPreview, error) {
		close(started)
		<-ctx.Done()
		return ReportPreview{}, ctx.Err()
	}}
	model = typeText(model, "r")
	model = typeText(model, "/tmp/scope.yaml")
	model, _ = press(model, "enter")
	model = typeText(model, "YES")
	var command tea.Cmd
	model, command = press(model, "enter")
	if command == nil {
		t.Fatal("missing resume command")
	}
	go func() { finished <- command() }()
	<-started
	model, _ = press(model, "esc")
	updated, _ := model.Update(<-finished)
	model = updated.(HomeModel)
	if model.saved.preview || !model.saved.detail || model.saved.resumeStep != 0 {
		t.Fatalf("late result reopened a cancelled resume: %#v", model.saved)
	}
}

func TestSavedResumeRejectsCompletedAudit(t *testing.T) {
	model := NewHomeModel()
	model.screen = screenSaved
	model.saved = savedBrowser{detail: true, rows: []storage.SavedAudit{{ID: "finished", Status: "completed"}}, resume: func(context.Context, string, string, report.MarkdownOptions) (ReportPreview, error) {
		t.Fatal("completed audit invoked resume")
		return ReportPreview{}, nil
	}}
	model = typeText(model, "r")
	if model.saved.resumeStep != 0 || !strings.Contains(model.View().Content, "no pending work") {
		t.Fatalf("completed audit should not start resume: view=%q", model.View().Content)
	}
}

func TestSavedResumeCanBeCancelledBeforeAuthorization(t *testing.T) {
	calls := 0
	model := NewHomeModel()
	model.screen = screenSaved
	model.saved = savedBrowser{detail: true, rows: []storage.SavedAudit{{ID: "scan-a", Status: "partial", Tasks: storage.SavedAuditTaskCounts{Pending: 1}}}, resume: func(context.Context, string, string, report.MarkdownOptions) (ReportPreview, error) {
		calls++
		return ReportPreview{}, nil
	}}
	model = typeText(model, "r")
	model = typeText(model, "/tmp/scope.yaml")
	model, _ = press(model, "enter")
	model, _ = press(model, "esc")
	if calls != 0 || model.saved.resumeStep != 0 || !model.saved.detail {
		t.Fatalf("cancel should return to the selected audit without work: calls=%d model=%#v", calls, model.saved)
	}
}
