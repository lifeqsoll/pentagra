package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestHomeModelRendersMenu(t *testing.T) {
	view := NewHomeModel().View().Content
	for _, item := range []string{
		"PENTA SECURITY FRAMEWORK",
		"Auto-Detect",
		"Select Profile Manually",
		"Full Infrastructure Audit",
		"Resume Previous Audit",
		"Open Local Dashboard",
		"Manage Tools",
		"Settings",
	} {
		if !strings.Contains(view, item) {
			t.Errorf("home view does not contain %q: %s", item, view)
		}
	}
}

func TestUnavailableMenuActionExplainsPhase(t *testing.T) {
	model := NewHomeModel()
	updated, _ := model.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	view := updated.(HomeModel).View().Content
	if !strings.Contains(view, "Phase 2") || !strings.Contains(view, "not available yet") {
		t.Fatalf("selecting Auto-Detect should name its phase and availability, got %q", view)
	}
}
