package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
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
