package tui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"penta/internal/security"
	"penta/internal/wizard"
)

type DetectFunc func(context.Context, string, string) (DetectionSession, error)

type DetectionSession struct {
	Summary       string
	Questionnaire wizard.Questionnaire
	SaveAnswers   func(wizard.Answers) error
}

type screen int

const (
	screenHome screen = iota
	screenTarget
	screenScope
	screenConsent
	screenQuestionnaire
	screenResult
	screenSaved
)

const maxInputBytes = 4096

// MenuItem describes a home-screen action and the phase that implements it.
type MenuItem struct {
	Label     string
	Phase     int
	Available bool
	Hint      string
}

type detectionComplete struct {
	session DetectionSession
	err     error
}

// HomeModel is the interactive, phase-aware PENTAGRA home screen.
type HomeModel struct {
	saved         savedBrowser
	items         []MenuItem
	selected      int
	status        string
	screen        screen
	targetInput   string
	scopeInput    string
	consent       string
	answerInput   string
	result        string
	detector      DetectFunc
	questionnaire wizard.Questionnaire
	saveAnswers   func(wizard.Answers) error
	cancelDetect  context.CancelFunc
}

func NewHomeModel() HomeModel { return NewHomeModelWithDetector(nil) }

func NewHomeModelWithDetector(detector DetectFunc) HomeModel {
	return HomeModel{
		items: []MenuItem{
			{Label: "Auto-Detect", Phase: 2, Available: true},
			{Label: "Select Profile Manually", Phase: 4},
			{Label: "Full Infrastructure Audit", Phase: 6},
			{Label: savedLabel, Phase: 6},
			{Label: "Open Local Dashboard", Phase: 7},
			{Label: "Manage Tools", Phase: 3},
			{Label: "Settings", Phase: 1, Available: true, Hint: "Use `penta config show` to inspect safe defaults."},
		},
		status:   "Use ↑/↓ to select, Enter to open, q to quit.",
		detector: detector,
	}
}

func (m HomeModel) Init() tea.Cmd { return nil }

func (m HomeModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	if completed, ok := message.(detectionComplete); ok {
		if m.cancelDetect != nil {
			m.cancelDetect()
			m.cancelDetect = nil
		}
		if completed.err != nil {
			m.screen = screenResult
			m.status = "Auto-Detect failed: " + completed.err.Error()
			m.result = ""
		} else {
			m.result = completed.session.Summary
			m.questionnaire = completed.session.Questionnaire
			m.saveAnswers = completed.session.SaveAnswers
			if _, ok := m.questionnaire.CurrentQuestion(); ok {
				m.screen = screenQuestionnaire
				m.status = "Answer each remaining question, or use skip, back, or ?."
			} else {
				m.finishQuestionnaire()
			}
		}
		return m, nil
	}
	switch msg := message.(type) {
	case tea.WindowSizeMsg:
		m.saved.width, m.saved.height = msg.Width, msg.Height
		m.saved.offset, m.saved.column = 0, 0
		return m, nil
	case reportLoaded:
		s := &m.saved
		if m.screen == screenSaved && s.preview && s.cancel != nil && msg.generation == s.generation && msg.id == s.rows[s.index].ID {
			s.stop()
			s.document, s.notice = msg.lines, msg.notice
		}
		return m, nil
	case savedLoaded:
		if m.screen == screenSaved && !m.saved.preview && m.saved.generation == msg.generation && m.saved.cancel != nil {
			m.saved.stop()
			m.saved.rows, m.saved.next, m.saved.failed = msg.page.Rows, msg.page.Next, msg.err != nil
		}
		return m, nil
	case savedResumeFinished:
		s := &m.saved
		if m.screen == screenSaved && s.resumeStep == 3 && s.generation == msg.generation && len(s.rows) > 0 && s.index >= 0 && s.index < len(s.rows) && s.rows[s.index].ID == msg.id {
			s.stop()
			s.resumeStep = 0
			s.resumeScope, s.resumeConsent = "", ""
			if msg.err != nil {
				s.notice = s.text("Could not resume selected audit: ", "Не удалось возобновить проверку: ") + displayTerminalText(msg.err.Error())
				return m, nil
			}
			s.preview = true
			s.column, s.offset = 0, 0
			s.notice = savedResumeMessage(s, msg.result)
			lines := strings.Split(strings.TrimRight(msg.result.Markdown, "\n"), "\n")
			for index := range lines {
				lines[index] = displayTerminalText(lines[index])
			}
			if msg.result.Markdown == "" {
				lines = []string{s.text("Resume completed, but no report could be loaded.", "Возобновление завершилось, но отчёт не удалось загрузить.")}
			}
			s.document = lines
		}
		return m, nil
	}
	key, ok := message.(tea.KeyPressMsg)
	if !ok {
		return m, nil
	}
	keyName := key.String()
	if keyName == "ctrl+c" {
		m.saved.stop()
		if m.cancelDetect != nil {
			m.cancelDetect()
		}
		return m, tea.Quit
	}
	if m.screen == screenSaved {
		if m.saved.resumeStep > 0 && key.Text != "" && keyName != "enter" && keyName != "backspace" && keyName != "delete" && keyName != "esc" {
			m.saved.appendResumeInput(key.Text)
			return m, nil
		}
		return m.updateSaved(keyName)
	}
	if m.screen == screenHome {
		switch keyName {
		case "esc", "q", "Q":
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
			if m.items[m.selected].Label == savedLabel && m.saved.load != nil {
				cmd := m.startSaved()
				return m, cmd
			}
			m.openSelected()
		}
		return m, nil
	}

	if keyName == "esc" {
		if m.screen == screenQuestionnaire {
			m.finishQuestionnaire()
			return m, nil
		}
		m.goBack()
		return m, nil
	}
	if keyName == "backspace" || keyName == "delete" {
		m.removeLastInputRune()
		return m, nil
	}
	if keyName == "enter" {
		return m, m.submitCurrentScreen()
	}
	if key.Text != "" {
		m.appendInput(key.Text)
	}
	return m, nil
}

func (m *HomeModel) openSelected() {
	if m.selected < 0 || m.selected >= len(m.items) {
		return
	}
	item := m.items[m.selected]
	if item.Label == "Auto-Detect" {
		m.screen = screenTarget
		m.status = "Enter the target or target list. No checks run until scope and confirmation are provided."
		return
	}
	if item.Available {
		m.status = item.Hint
		return
	}
	m.status = fmt.Sprintf("%s is not available yet (Phase %d).", item.Label, item.Phase)
}

func (m *HomeModel) submitCurrentScreen() tea.Cmd {
	switch m.screen {
	case screenTarget:
		if strings.TrimSpace(m.targetInput) == "" {
			m.status = "Enter at least one target."
			return nil
		}
		m.screen = screenScope
		m.status = "Enter the path to the explicit YAML scope file."
	case screenScope:
		if strings.TrimSpace(m.scopeInput) == "" {
			m.status = "A scope file is required."
			return nil
		}
		m.screen = screenConsent
		m.status = "Type YES to confirm that you are authorized to assess these targets."
	case screenConsent:
		if !strings.EqualFold(strings.TrimSpace(m.consent), "yes") {
			m.status = "Type YES to confirm authorization. No network action has started."
			return nil
		}
		if m.detector == nil {
			m.screen = screenResult
			m.status = "Auto-Detect runner is unavailable."
			return nil
		}
		detector := m.detector
		targetInput := m.targetInput
		scopeInput := m.scopeInput
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		m.cancelDetect = cancel
		m.screen = screenResult
		m.status = "Running scope-checked Auto-Detect..."
		return func() tea.Msg {
			defer cancel()
			session, err := detector(ctx, targetInput, scopeInput)
			return detectionComplete{session: session, err: err}
		}
	case screenQuestionnaire:
		action, err := m.questionnaire.Apply(m.answerInput)
		m.answerInput = ""
		if err != nil {
			m.status = err.Error()
			return nil
		}
		if _, ok := m.questionnaire.CurrentQuestion(); !ok {
			m.finishQuestionnaire()
		} else if action == wizard.ActionBack {
			m.status = "Previous question. Update the answer or continue."
		} else {
			m.status = "Answer the next question, or use skip, back, or ?."
		}
	}
	return nil
}

func (m *HomeModel) finishQuestionnaire() {
	m.status = "Auto-Detect completed. Press Esc to return to the menu."
	if m.saveAnswers != nil {
		if answers := m.questionnaire.PersistentAnswers(); len(answers) > 0 {
			if err := m.saveAnswers(answers); err != nil {
				m.status = "Could not save questionnaire answers: " + err.Error()
			}
		}
	}
	var summary strings.Builder
	summary.WriteString(m.result)
	summary.WriteString("\nQuestionnaire:\n")
	answers := m.questionnaire.Answers()
	for _, field := range []string{"operating_system", "vpn", "access", "configuration_access"} {
		answer, ok := answers[field]
		if !ok {
			continue
		}
		value := strings.Join(answer.Values, ", ")
		if answer.Skipped {
			value = "skipped"
		}
		fmt.Fprintf(&summary, "  %s: %s\n", field, value)
	}
	m.result = summary.String()
	m.screen = screenResult
}

func (m *HomeModel) goBack() {
	switch m.screen {
	case screenTarget:
		m.screen = screenHome
	case screenScope:
		m.screen = screenTarget
	case screenConsent:
		m.screen = screenScope
	case screenResult:
		if m.status == "Running scope-checked Auto-Detect..." && m.cancelDetect != nil {
			m.cancelDetect()
			m.cancelDetect = nil
		}
		m.screen = screenHome
	case screenQuestionnaire:
		m.screen = screenResult
	}
}

func (m *HomeModel) appendInput(value string) {
	var target *string
	switch m.screen {
	case screenTarget:
		target = &m.targetInput
	case screenScope:
		target = &m.scopeInput
	case screenConsent:
		target = &m.consent
	case screenQuestionnaire:
		target = &m.answerInput
	default:
		return
	}
	if len(*target)+len(value) <= maxInputBytes {
		*target += value
	}
}

func (m *HomeModel) removeLastInputRune() {
	var target *string
	switch m.screen {
	case screenTarget:
		target = &m.targetInput
	case screenScope:
		target = &m.scopeInput
	case screenConsent:
		target = &m.consent
	case screenQuestionnaire:
		target = &m.answerInput
	default:
		return
	}
	if *target == "" {
		return
	}
	_, size := utf8.DecodeLastRuneInString(*target)
	*target = (*target)[:len(*target)-size]
}

func (m HomeModel) View() tea.View {
	if m.screen == screenSaved {
		return tea.NewView(m.saved.view())
	}
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39")).Render("PENTAGRA — PENTEST AUDIT & GRAPH")
	status := displayTerminalText(m.status)
	targetInput := displayTerminalText(m.targetInput)
	scopeInput := displayTerminalText(m.scopeInput)
	consent := displayTerminalText(m.consent)
	answerInput := displayTerminalText(m.answerInput)
	result := displayTerminalText(m.result)
	lines := []string{title, "Authorized infrastructure security and intelligence", ""}
	switch m.screen {
	case screenHome:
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
		lines = append(lines, "", lipgloss.NewStyle().Foreground(lipgloss.Color("241")).Render(status))
	case screenTarget:
		lines = append(lines, "AUTO-DETECT — TARGET", "Enter a domain, URL, IP, CIDR, or comma-separated target list.", "Target: "+targetInput+"▏", "", status, "Enter: continue · Esc: back")
	case screenScope:
		lines = append(lines, "AUTO-DETECT — SCOPE", "Scope file: "+scopeInput+"▏", "", status, "Enter: continue · Esc: back")
	case screenConsent:
		lines = append(lines, "AUTO-DETECT — AUTHORIZATION", "Target: "+targetInput, "Scope: "+scopeInput, "", "Type YES to confirm authorization: "+consent+"▏", "No network action starts before this confirmation.", status, "Enter: confirm · Esc: back")
	case screenResult:
		lines = append(lines, "AUTO-DETECT RESULT", status, "", result)
	case screenQuestionnaire:
		question, ok := m.questionnaire.CurrentQuestion()
		if ok {
			position, total := m.questionnaire.Position()
			lines = append(lines, "DETECTION SUMMARY", result, "", "AUTO-DETECT QUESTIONNAIRE", displayTerminalText(wizard.RenderQuestion(question, position, total)), "Answer: "+answerInput+"▏", "", status, "Enter: submit · Esc: finish")
		} else {
			lines = append(lines, "AUTO-DETECT QUESTIONNAIRE", status)
		}
	}
	return tea.NewView(lipgloss.JoinVertical(lipgloss.Left, lines...))
}

func displayTerminalText(value string) string {
	return security.EscapeTerminalControls(security.Redact(value))
}

// Run starts the Bubble Tea home screen on the provided streams.
func Run(input io.Reader, output io.Writer) error {
	return RunWithDetector(input, output, nil)
}

func RunWithDetector(input io.Reader, output io.Writer, detector DetectFunc) error {
	return RunWithHistory(input, output, detector, nil, nil)
}

const savedLabel = "Saved Audits"

func RunWithHistory(input io.Reader, output io.Writer, detector DetectFunc, load ListAudits, read ReadReport, resume ...ResumeAudit) error {
	model := NewHomeModelWithDetector(detector)
	model.saved.load = load
	model.saved.read = read
	if len(resume) > 0 {
		model.saved.resume = resume[0]
	}
	for i, item := range model.items {
		if item.Label == savedLabel && load != nil {
			model.items[i].Available = true
		}
	}
	program := tea.NewProgram(model, tea.WithInput(input), tea.WithOutput(output))
	_, err := program.Run()
	return err
}
