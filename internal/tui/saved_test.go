package tui

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"penta/internal/report"
	"penta/internal/storage"
)

func TestSavedSelection(t *testing.T) {
	m := NewHomeModel()
	m.saved.load = func(context.Context, *storage.SavedAuditCursor) (storage.AuditPage, error) {
		return storage.AuditPage{Rows: []storage.SavedAudit{{ID: "first", Status: "completed"}, {ID: "second", Status: "partial", EngagementName: "Проект", LastReason: "token=secret123\x1b[31m", Coverage: "partial", Tasks: storage.SavedAuditTaskCounts{Pending: 2}}}}, nil
	}
	for range 3 {
		m, _ = press(m, "down")
	}
	m, cmd := press(m, "enter")
	if cmd == nil {
		t.Fatal("missing async list")
	}
	old := cmd()
	back, _ := m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEsc}))
	stale, _ := back.Update(old)
	if stale.(HomeModel).screen != screenHome {
		t.Fatal("stale load reopened list")
	}
	m, cmd = press(stale.(HomeModel), "enter")
	loaded, _ := m.Update(cmd())
	m, _ = press(loaded.(HomeModel), "down")
	m, _ = press(m, "enter")
	view := m.View().Content
	for _, s := range []string{"second", "Проект", "Pending: 2", "Coverage: partial"} {
		if !strings.Contains(view, s) {
			t.Fatal(view)
		}
	}
	if strings.Contains(view, "first") || strings.Contains(view, "secret123") || strings.Contains(view, "\x1b[31m") {
		t.Fatal(view)
	}
}

func TestSavedSmallScreen(t *testing.T) {
	s := savedBrowser{width: 12, height: 3, detail: true, rows: []storage.SavedAudit{{ID: "scan-123456789-abcdef"}}}
	s.offset = 1
	if !strings.Contains(s.view(), "abcdef") {
		t.Fatal(s.view())
	}
}

func TestSavedReportRejectsLateResponse(t *testing.T) {
	m := NewHomeModel()
	m.screen = screenSaved
	m.saved = savedBrowser{detail: true, rows: []storage.SavedAudit{{ID: "first"}, {ID: "second"}}, read: func(ctx context.Context, id string, opts report.MarkdownOptions) (ReportPreview, error) {
		return ReportPreview{Markdown: id + " " + string(opts.Language) + " token=hidden123\n" + "\x1b[31m"}, nil
	}}
	key := func(k string) tea.Cmd { next, cmd := m.updateSaved(k); m = next.(HomeModel); return cmd }
	old := key("enter")()
	key("esc")
	key("esc")
	key("down")
	key("enter")
	current := key("enter")()
	stale, _ := m.Update(old)
	loaded, _ := stale.Update(current)
	m = loaded.(HomeModel)
	view := m.View().Content
	if !strings.Contains(view, "second en") || strings.Contains(view, "first") || strings.Contains(view, "hidden123") || strings.Contains(view, "\x1b") {
		t.Fatal(view)
	}
	msg := key("l")()
	translated, _ := m.Update(msg)
	if !strings.Contains(translated.View().Content, "second ru") {
		t.Fatal(translated.View().Content)
	}
}

func TestSavedReportWideTable(t *testing.T) {
	s := savedBrowser{rows: []storage.SavedAudit{{ID: "fixture"}}, width: 16, height: 4, preview: true, document: []string{"1234567890123456 | итог |", "строка", "третья"}}
	s.scrollReport("right")
	if !strings.Contains(s.view(), "итог") {
		t.Fatal(s.view())
	}
	s.scrollReport("left")
	s.scrollReport("pgdown")
	if !strings.Contains(s.view(), "третья") {
		t.Fatal(s.view())
	}
}

func TestSavedArchiveNavigation(t *testing.T) {
	m := NewHomeModel()
	m.saved.load = func(ctx context.Context, cursor *storage.SavedAuditCursor) (storage.AuditPage, error) {
		if cursor == nil {
			return storage.AuditPage{Rows: []storage.SavedAudit{{ID: "latest"}, {ID: "boundary"}}, Next: &storage.SavedAuditCursor{ID: "boundary"}}, nil
		}
		if cursor.ID != "boundary" {
			t.Fatalf("unexpected cursor %v", cursor)
		}
		return storage.AuditPage{Rows: []storage.SavedAudit{{ID: "old", Status: "completed", Coverage: "partial"}}}, nil
	}
	m.saved.read = func(context.Context, string, report.MarkdownOptions) (ReportPreview, error) {
		return ReportPreview{}, sql.ErrNoRows
	}
	key := func(k string) tea.Cmd { next, cmd := m.updateSaved(k); m = next.(HomeModel); return cmd }
	load := func(cmd tea.Cmd) {
		t.Helper()
		if cmd == nil {
			t.Fatal("expected page load")
		}
		next, _ := m.Update(cmd())
		m = next.(HomeModel)
	}
	load(m.startSaved())
	key("end")
	if m.saved.index != 1 {
		t.Fatal("end did not select last item")
	}
	key("l")
	load(key("right"))
	if key("right") != nil || !strings.Contains(m.saved.view(), "Завершён") {
		t.Fatal(m.saved.view())
	}
	key("enter")
	if !strings.Contains(m.saved.view(), "Покрытие") || !strings.Contains(m.saved.view(), "old") {
		t.Fatal(m.saved.view())
	}
	load(key("enter"))
	if !strings.Contains(m.saved.view(), "Отчёт не сохранён") {
		t.Fatal(m.saved.view())
	}
	key("esc")
	key("esc")
	load(key("left"))
	if m.saved.rows[0].ID != "latest" || key("left") != nil {
		t.Fatal(m.saved.view())
	}
	late := key("right")()
	load(key("r"))
	stale, _ := m.Update(late)
	if stale.(HomeModel).saved.rows[0].ID != "latest" {
		t.Fatal("late page replaced reload")
	}
}

func TestSavedReportOlderAttempt(t *testing.T) {
	m := NewHomeModel()
	m.screen = screenSaved
	m.saved = savedBrowser{width: 22, height: 4, detail: true, rows: []storage.SavedAudit{{ID: "old"}}, opts: report.MarkdownOptions{Language: report.ReportLanguageRussian},
		read: func(context.Context, string, report.MarkdownOptions) (ReportPreview, error) {
			return ReportPreview{Markdown: "text\nmore\nlast", Attempt: 1, Latest: 2}, nil
		}}
	for _, variant := range []report.ReportVariant{report.ReportVariantClient, report.ReportVariantTechnical, report.ReportVariantBoth, report.ReportVariantClient} {
		k := "v"
		if !m.saved.preview {
			k = "enter"
		}
		next, cmd := m.updateSaved(k)
		loaded, _ := next.Update(cmd())
		scrolled, _ := loaded.(HomeModel).updateSaved("end")
		m = scrolled.(HomeModel)
		if m.saved.opts.Variant != variant || !strings.HasPrefix(m.saved.view(), "Архив 1/2") || !strings.Contains(m.saved.view(), "last") {
			t.Fatal(m.saved.view())
		}
	}
}

func TestSavedListShowsSelectedSummary(t *testing.T) {
	s := savedBrowser{width: 90, height: 8, rows: []storage.SavedAudit{
		{ID: "one", Status: "completed", Coverage: "full"},
		{ID: "two", Status: "partial", Coverage: "partial", LastUpdatedAt: time.Date(2026, 12, 27, 12, 20, 0, 0, time.UTC), Tasks: storage.SavedAuditTaskCounts{Completed: 3, Total: 5, Pending: 2}, LastReason: "token=secret123"},
	}, index: 1}
	view := s.view()
	for _, want := range []string{"Coverage: partial", "3/5", "Pending: 2", "2026-12-27", "[REDACTED]"} {
		if !strings.Contains(view, want) || strings.Contains(view, "secret123") {
			t.Fatalf("missing %s or unsafe summary: %s", want, view)
		}
	}
	for h := 1; h <= 8; h++ {
		s.height = h
		s.width = 18
		view = s.view()
		if strings.Count(view, "\n") >= h || !strings.Contains(view, "▸ 2") {
			t.Fatalf("height %d: %s", h, view)
		}
	}
}
