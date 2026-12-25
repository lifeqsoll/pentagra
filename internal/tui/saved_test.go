package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"penta/internal/report"
	"penta/internal/storage"
)

func TestSavedSelection(t *testing.T) {
	m := NewHomeModel()
	m.saved.load = func(context.Context) ([]storage.SavedAudit, error) {
		return []storage.SavedAudit{{ID: "first", Status: "completed"}, {ID: "second", Status: "partial", EngagementName: "Проект", LastReason: "token=secret123\x1b[31m", Coverage: "partial", Tasks: storage.SavedAuditTaskCounts{Pending: 2}}}, nil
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
	m.saved = savedBrowser{detail: true, rows: []storage.SavedAudit{{ID: "first"}, {ID: "second"}}, read: func(ctx context.Context, id string, opts report.MarkdownOptions) (string, error) {
		return id + " " + string(opts.Language) + " token=hidden123\n" + "\x1b[31m", nil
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
