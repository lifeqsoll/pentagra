package tui

import (
	"fmt"
	"io"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// MenuItem describes a home-screen action and the phase that implements it.
type MenuItem struct {
	Label     string
	Phase     int
	Available bool
	Hint      string
}

// HomeModel is the interactive, phase-aware PENTA home screen.
type HomeModel struct {
	items    []MenuItem
	selected int
	status   string
}

func NewHomeModel() HomeModel {
	return HomeModel{
		items: []MenuItem{
			{Label: "Auto-Detect", Phase: 2},
			{Label: "Select Profile Manually", Phase: 4},
			{Label: "Full Infrastructure Audit", Phase: 6},
			{Label: "Resume Previous Audit", Phase: 6},
			{Label: "Open Local Dashboard", Phase: 7},
			{Label: "Manage Tools", Phase: 3},
			{Label: "Settings", Phase: 1, Available: true, Hint: "Use `penta config show` to inspect safe defaults."},
		},
		status: "Use ↑/↓ to select, Enter to open, q to quit.",
	}
}

func (m HomeModel) Init() tea.Cmd { return nil }

func (m HomeModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	if key, ok := message.(tea.KeyPressMsg); ok {
		switch key.String() {
		case "ctrl+c", "esc":
			return m, tea.Quit
		case "q", "Q":
			return m, tea.Quit
		case "up":
			if m.selected > 0 {
				m.selected--
			}
		case "down":
			if m.selected+1 < len(m.items) {
				m.selected++
			}
		case "enter":
			if m.selected >= 0 && m.selected < len(m.items) {
				item := m.items[m.selected]
				if item.Available {
					m.status = item.Hint
				} else {
					m.status = fmt.Sprintf("%s is not available yet (Phase %d).", item.Label, item.Phase)
				}
			}
		}
	}
	return m, nil
}

func (m HomeModel) View() tea.View {
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39")).Render("PENTA SECURITY FRAMEWORK")
	lines := []string{title, "Authorized infrastructure security and intelligence", ""}
	for index, item := range m.items {
		prefix := "  "
		label := item.Label
		if index == m.selected {
			prefix = "▸ "
			label = lipgloss.NewStyle().Bold(true).Render(label)
		}
		if !item.Available {
			label += fmt.Sprintf("  [Phase %d]", item.Phase)
		}
		lines = append(lines, prefix+label)
	}
	lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color("241")).Render(m.status))
	return tea.NewView(lipgloss.JoinVertical(lipgloss.Left, lines...))
}

// Run starts the Bubble Tea home screen on the provided streams.
func Run(input io.Reader, output io.Writer) error {
	program := tea.NewProgram(NewHomeModel(), tea.WithInput(input), tea.WithOutput(output))
	_, err := program.Run()
	return err
}
