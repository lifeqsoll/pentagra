package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"penta/internal/wizard"
)

func TestHomeModelRendersMenu(t *testing.T) {
	view := NewHomeModel().View().Content
	for _, item := range []string{
		"PENTAGRA — PENTEST AUDIT & GRAPH",
		"Auto-Detect",
		"Select Profile Manually",
		"Full Infrastructure Audit",
		"Saved Audits",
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
	model, _ = press(model, "down")
	updated, _ := model.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	view := updated.(HomeModel).View().Content
	if !strings.Contains(view, "Phase 4") || !strings.Contains(view, "not available yet") {
		t.Fatalf("selecting manual profiles should name its phase and availability, got %q", view)
	}
}

func TestHomeModelEscapesAndRedactsDynamicTerminalText(t *testing.T) {
	model := NewHomeModel()
	model.screen = screenConsent
	model.targetInput = "fixture.example\x1b[2J"
	model.scopeInput = "/tmp/scope-token=fixture-tui-secret.yaml"
	model.status = "request failed: \x1b]0;fixture-title\x07 password=fixture-tui-secret"
	view := model.View().Content
	for _, control := range []string{"\x1b[2J", "\x1b]0;fixture-title", "\x07"} {
		if strings.Contains(view, control) {
			t.Fatalf("TUI rendered injected terminal control %q: %q", control, view)
		}
	}
	if strings.Contains(view, "fixture-tui-secret") {
		t.Fatalf("TUI rendered a secret from dynamic text: %q", view)
	}
	if !strings.Contains(view, `\u001B[2J`) || !strings.Contains(view, `\u001B]0;fixture-title\u0007`) || !strings.Contains(view, "[REDACTED]") {
		t.Fatalf("TUI did not visibly escape controls and redact secrets: %q", view)
	}
}

func TestDetectTUIRequiresAuthorizationConfirmation(t *testing.T) {
	calls := 0
	saves := 0
	detector := func(context.Context, string, string) (DetectionSession, error) {
		calls++
		questionnaire, err := wizard.New(nil, nil, false)
		return DetectionSession{
			Summary:       "loopback result",
			Questionnaire: questionnaire,
			SaveAnswers: func(answers wizard.Answers) error {
				saves++
				if len(answers) != 4 {
					t.Errorf("saved answers = %#v, want four questionnaire answers", answers)
				}
				return nil
			},
		}, err
	}
	model := NewHomeModelWithDetector(detector)
	model, _ = press(model, "enter")
	model = typeText(model, "127.0.0.1")
	model, _ = press(model, "enter")
	model = typeText(model, "/tmp/scope.yaml")
	model, _ = press(model, "enter")
	if calls != 0 || !strings.Contains(model.View().Content, "Type YES") {
		t.Fatalf("TUI should wait for an explicit authorization confirmation: calls=%d view=%q", calls, model.View().Content)
	}
	model = typeText(model, "yes")
	var command tea.Cmd
	model, command = press(model, "enter")
	if calls != 0 || command == nil {
		t.Fatalf("confirmation should schedule the detector once, calls=%d cmd=%v", calls, command != nil)
	}
	message := command()
	if calls != 1 {
		t.Fatalf("detector call count after confirmation = %d, want 1", calls)
	}
	updated, _ := model.Update(message)
	model = updated.(HomeModel)
	if !strings.Contains(model.View().Content, "AUTO-DETECT QUESTIONNAIRE") {
		t.Fatalf("TUI did not start the adaptive questionnaire: %q", model.View().Content)
	}
	for index := 0; index < 4; index++ {
		model, _ = press(model, "enter")
	}
	if !strings.Contains(model.View().Content, "loopback result") || saves != 1 {
		t.Fatalf("TUI did not finish the questionnaire and show detection: saves=%d view=%q", saves, model.View().Content)
	}
}

func press(model HomeModel, key string) (HomeModel, tea.Cmd) {
	message := tea.KeyPressMsg(tea.Key{Code: map[string]rune{"enter": tea.KeyEnter, "down": tea.KeyDown, "up": tea.KeyUp, "esc": tea.KeyEsc}[key]})
	updated, command := model.Update(message)
	return updated.(HomeModel), command
}

func typeText(model HomeModel, value string) HomeModel {
	for _, character := range value {
		updated, _ := model.Update(tea.KeyPressMsg(tea.Key{Text: string(character), Code: character}))
		model = updated.(HomeModel)
	}
	return model
}
