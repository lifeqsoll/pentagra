package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"penta/internal/report"
	"penta/internal/storage"
)

type ListAudits func(context.Context) ([]storage.SavedAudit, error)
type savedLoaded struct {
	generation uint64
	rows       []storage.SavedAudit
	err        error
}
type savedBrowser struct {
	column   int
	read     ReadReport
	preview  bool
	document []string
	opts     report.MarkdownOptions

	load                         ListAudits
	cancel                       context.CancelFunc
	generation                   uint64
	rows                         []storage.SavedAudit
	index, width, height, offset int
	detail, failed               bool
}

func (s *savedBrowser) stop() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}
func (m *HomeModel) startSaved() tea.Cmd {
	m.screen = screenSaved
	s := &m.saved
	s.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	s.cancel = cancel
	s.generation++
	s.index, s.offset, s.detail, s.failed, s.rows = 0, 0, false, false, nil
	load, g := s.load, s.generation
	return func() tea.Msg {
		defer cancel()
		rows, err := load(ctx)
		return savedLoaded{g, rows, err}
	}
}
func (m HomeModel) updateSaved(key string) (tea.Model, tea.Cmd) {
	s := &m.saved
	if s.preview {
		var cmd tea.Cmd
		switch key {
		case "esc", "q":
			s.stop()
			s.preview = false
			s.document = nil
			s.offset = 0
		case "left", "right", "down", "pgdown", "up", "pgup", "home", "end":
			s.scrollReport(key)
		case "l", "v":
			if s.cancel == nil {
				s.changeReportOption(key)
				cmd = s.startReport()
			}
		}
		return m, cmd
	}
	switch key {
	case "esc", "q":
		if s.detail {
			s.detail = false
			s.offset = 0
		} else {
			s.stop()
			s.rows = nil
			m.screen = screenHome
		}
	case "r":
		if !s.detail {
			cmd := m.startSaved()
			return m, cmd
		}
	case "enter":
		if s.detail && s.read != nil {
			cmd := s.startReport()
			return m, cmd
		}
		s.detail = len(s.rows) > 0 && !s.failed
	case "down":
		if s.detail {
			s.offset = min(s.offset+1, len(s.details())-1)
		} else if s.index+1 < len(s.rows) {
			s.index++
		}
	case "up":
		if s.detail {
			s.offset = max(0, s.offset-1)
		} else {
			s.index = max(0, s.index-1)
		}
	}
	return m, nil
}
func (s savedBrowser) details() []string {
	a := s.rows[s.index]
	updated := "—"
	if !a.LastUpdatedAt.IsZero() {
		updated = a.LastUpdatedAt.UTC().Format(time.RFC3339)
	}
	lines := []string{a.ID, a.EngagementName, a.ProfileID + " · " + a.Status, "Updated: " + updated, fmt.Sprintf("Attempt %d · %s", a.LatestAttemptNumber, a.LatestAttemptStatus), "Coverage: " + a.Coverage, fmt.Sprintf("Completed: %d/%d recorded tasks", a.Tasks.Completed, a.Tasks.Total), fmt.Sprintf("Pending: %d · Running: %d", a.Tasks.Pending, a.Tasks.Running), fmt.Sprintf("Failed: %d · Cancelled: %d · Skipped: %d", a.Tasks.Failed, a.Tasks.Cancelled, a.Tasks.Skipped)}
	if a.LastReason != "" {
		lines = append(lines, "Reason: "+a.LastReason)
	}
	lines = append(lines, fmt.Sprintf("Targets (%d of %d)", len(a.Targets), a.TargetCount))
	var wrapped []string
	width := s.width
	if width <= 0 {
		width = 90
	}
	for _, line := range append(lines, a.Targets...) {
		wrapped = append(wrapped, strings.Split(ansi.Hardwrap(displayTerminalText(line), width, true), "\n")...)
	}
	return wrapped
}
func (s savedBrowser) view() string {
	w, h := s.width, s.height
	if w <= 0 {
		w = 90
	}
	if h <= 0 {
		h = 24
	}
	lines := []string{"Saved audits · read only · latest 100"}
	footer := "↑/↓ Select · Enter Details · r Reload · Esc Back"
	switch {
	case s.cancel != nil:
		lines = append(lines, "Loading…")
	case s.preview:
		return s.reportView(w, h)
	case s.failed:
		lines = append(lines, "Could not read saved audits.")
	case len(s.rows) == 0:
		lines = append(lines, "No saved audits.")
	case s.detail:
		details := s.details()
		lines = append(lines, details[min(s.offset, len(details)-1):]...)
		footer = "↑/↓ Scroll · Esc Back"
		if s.read != nil {
			footer = "Enter Report · " + footer
		}
	default:
		size := max(1, h-2)
		start := s.index / size * size
		for i, a := range s.rows[start:min(start+size, len(s.rows))] {
			prefix := "  "
			if start+i == s.index {
				prefix = "▸ "
			}
			lines = append(lines, fmt.Sprintf("%s%d %s · %s · %s · %s · %s", prefix, start+i+1, a.Status, a.EngagementName, a.ID, a.ProfileID, strings.Join(a.Targets, ", ")))
		}
	}
	if h < 3 {
		lines = lines[1:]

	} else {
		lines = append(lines[:min(h-1, len(lines))], footer)
	}
	lines = lines[:min(h, len(lines))]
	for i, line := range lines {
		lines[i] = ansi.Truncate(displayTerminalText(line), w, "…")
	}
	return strings.Join(lines, "\n")
}
