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

type ListAudits func(context.Context, *storage.SavedAuditCursor) (storage.AuditPage, error)
type ResumeAudit func(context.Context, string, string, report.MarkdownOptions) (ReportPreview, error)
type savedLoaded struct {
	generation uint64
	page       storage.AuditPage
	err        error
}
type savedResumeFinished struct {
	generation uint64
	id         string
	result     ReportPreview
	err        error
}
type savedBrowser struct {
	notice   string
	pages    []*storage.SavedAuditCursor
	next     *storage.SavedAuditCursor
	column   int
	read     ReadReport
	resume   ResumeAudit
	preview  bool
	document []string
	opts     report.MarkdownOptions

	load                         ListAudits
	cancel                       context.CancelFunc
	generation                   uint64
	rows                         []storage.SavedAudit
	index, width, height, offset int
	detail, failed               bool
	resumeStep                   int
	resumeScope, resumeConsent   string
}

func (s *savedBrowser) stop() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}
func (m *HomeModel) startSaved() tea.Cmd {
	m.screen = screenSaved
	m.saved.pages = nil
	return m.loadSavedPage()
}
func (m *HomeModel) loadSavedPage() tea.Cmd {
	s := &m.saved
	s.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	s.cancel = cancel
	s.generation++
	s.index, s.offset, s.detail, s.failed, s.rows = 0, 0, false, false, nil
	s.notice, s.resumeStep, s.resumeScope, s.resumeConsent = "", 0, "", ""
	s.next = nil
	var cursor *storage.SavedAuditCursor
	if len(s.pages) > 0 {
		cursor = s.pages[len(s.pages)-1]
	}
	load, g := s.load, s.generation
	return func() tea.Msg {
		defer cancel()
		rows, err := load(ctx, cursor)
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
	if s.resumeStep != 0 {
		return m.updateSavedResume(key)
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
	case "l":
		s.changeReportOption("l")
		s.offset = 0
	case "left", "right":
		if s.detail || s.cancel != nil {
			break
		}
		if key == "right" && s.next != nil {
			s.pages = append(s.pages, s.next)
		} else if key == "left" && len(s.pages) > 0 {
			s.pages = s.pages[:len(s.pages)-1]
		} else {
			break
		}
		cmd := m.loadSavedPage()
		return m, cmd
	case "home", "end", "pgup", "pgdown":
		if len(s.rows) == 0 || s.failed {
			break
		}
		pos, last := &s.index, len(s.rows)-1
		step := max(1, s.height-2)
		if s.height == 0 {
			step = 22
		}
		if s.detail {
			pos, last = &s.offset, max(0, len(s.details())-step)
		} else {
			step = s.listSize()
		}
		switch key {
		case "home":
			*pos = 0
		case "end":
			*pos = last
		case "pgup":
			*pos = max(0, *pos-step)
		case "pgdown":
			*pos = min(last, *pos+step)
		}
	case "enter":
		if s.detail && s.read != nil {
			cmd := s.startReport()
			return m, cmd
		}
		s.detail = len(s.rows) > 0 && !s.failed
	case "r":
		if !s.detail {
			cmd := m.startSaved()
			return m, cmd
		}
		if len(s.rows) > 0 {
			if s.resume == nil {
				s.notice = s.text("Resume is unavailable in this TUI session.", "Возобновление недоступно в этом сеансе TUI.")
			} else if !savedAuditCanResume(s.rows[s.index]) {
				s.notice = s.text("This audit has no pending work to resume.", "В этой проверке нет незавершённых задач для возобновления.")
			} else {
				s.notice = ""
				s.resumeScope, s.resumeConsent, s.resumeStep = "", "", 1
			}
		}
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
func (s savedBrowser) text(en, ru string) string {
	if s.opts.Language == report.ReportLanguageRussian {
		return ru
	}
	return en
}

func (s savedBrowser) status(value string) string {
	if value == "" {
		return s.text("unknown", "неизвестно")
	}
	if s.opts.Language != report.ReportLanguageRussian {
		return value
	}
	switch value {
	case "completed":
		return "Завершён"
	case "completed_with_findings":
		return "Завершён с замечаниями"
	case "completed_clean":
		return "Завершён без замечаний"
	case "running":
		return "В процессе"
	case "partial":
		return "Частично"
	case "full":
		return "Полное"
	case "none":
		return "Нет"
	case "unknown":
		return "Неизвестно"
	case "cancelled":
		return "Отменён"
	case "failed":
		return "Ошибка"
	case "pending":
		return "В очереди"
	case "paused":
		return "Приостановлен"
	case "interrupted":
		return "Прерван"
	case "blocked":
		return "Заблокирован"
	default:
		return value
	}
}

func (s savedBrowser) details() []string {
	a := s.rows[s.index]
	updated := "—"
	if !a.LastUpdatedAt.IsZero() {
		updated = a.LastUpdatedAt.UTC().Format(time.RFC3339)
	}
	lines := []string{a.ID, a.EngagementName, a.ProfileID + " · " + s.status(a.Status),
		s.text("Updated: ", "Обновлено: ") + updated,
		fmt.Sprintf(s.text("Attempt %d · %s", "Попытка %d · %s"), a.LatestAttemptNumber, s.status(a.LatestAttemptStatus)),
		s.text("Coverage: ", "Покрытие: ") + s.status(a.Coverage),
		fmt.Sprintf(s.text("Completed: %d/%d recorded tasks", "Выполнено задач: %d из %d"), a.Tasks.Completed, a.Tasks.Total),
		fmt.Sprintf(s.text("Pending: %d · Running: %d", "В очереди: %d · В работе: %d"), a.Tasks.Pending, a.Tasks.Running),
		fmt.Sprintf(s.text("Failed: %d · Cancelled: %d · Skipped: %d", "Ошибок: %d · Отменено: %d · Пропущено: %d"), a.Tasks.Failed, a.Tasks.Cancelled, a.Tasks.Skipped)}
	if a.LastReason != "" {
		lines = append(lines, s.text("Reason: ", "Причина: ")+a.LastReason)
	}
	lines = append(lines, fmt.Sprintf(s.text("Targets (%d of %d)", "Цели (%d из %d)"), len(a.Targets), a.TargetCount))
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
func (s savedBrowser) listSize() int {
	h := s.height
	if h <= 0 {
		h = 24
	}
	if h >= 7 {
		return h - 4
	}
	return max(1, h-2)
}

func (s savedBrowser) selectedSummary() []string {
	a := s.rows[s.index]
	counts := fmt.Sprintf(s.text("Coverage: %s · Completed: %d/%d · Pending: %d", "Покрытие: %s · Выполнено: %d/%d · В очереди: %d"), s.status(a.Coverage), a.Tasks.Completed, a.Tasks.Total, a.Tasks.Pending)
	updated := "—"
	if !a.LastUpdatedAt.IsZero() {
		updated = a.LastUpdatedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	line := s.text("Updated: ", "Обновлено: ") + updated
	if a.LastReason != "" {
		line += s.text(" · Reason: ", " · Причина: ") + a.LastReason
	}
	return []string{counts, line}
}

func (s savedBrowser) view() string {
	w, h := s.width, s.height
	if w <= 0 {
		w = 90
	}
	if h <= 0 {
		h = 24
	}
	language := s.opts.Language
	if language == "" {
		language = report.ReportLanguageEnglish
	}
	title := fmt.Sprintf(s.text("Saved audits · page %d · %s", "Архив проверок · стр. %d · %s"), len(s.pages)+1, language)
	lines := []string{title}
	footer := s.text("↑/↓ Select · Enter Details · l Language · r Reload · Esc Back", "↑/↓ Выбор · Enter Подробнее · l Язык · r Обновить · Esc Назад")
	if len(s.pages) > 0 || s.next != nil {
		footer = s.text("←/→ Pages · ", "←/→ Страницы · ") + footer
	}
	switch {
	case s.cancel != nil:
		if s.resumeStep == 3 {
			lines = append(lines, s.text("Resuming selected audit…", "Возобновление выбранной проверки…"))
		} else {
			lines = append(lines, s.text("Loading…", "Загрузка…"))
		}
	case s.preview:
		return s.reportView(w, h)
	case s.resumeStep == 1:
		lines = append(lines,
			s.text("RESUME SELECTED AUDIT", "ВОЗОБНОВИТЬ ВЫБРАННУЮ ПРОВЕРКУ"),
			s.text("Scan: ", "Проверка: ")+displayTerminalText(s.rows[s.index].ID),
			s.text("Current scope file: ", "Текущий файл scope: ")+displayTerminalText(s.resumeScope)+"▏",
			s.text("No work starts before the next authorization step.", "Работа не начнётся до следующего шага подтверждения."),
			s.text("Enter: continue · Esc: cancel", "Enter: продолжить · Esc: отмена"))
		if s.notice != "" {
			lines = append(lines, s.notice)
		}
		footer = s.text("Enter Continue · Esc Cancel", "Enter Продолжить · Esc Отмена")
	case s.resumeStep == 2:
		lines = append(lines,
			s.text("CONFIRM AUDIT RESUME", "ПОДТВЕРДИТЕ ВОЗОБНОВЛЕНИЕ ПРОВЕРКИ"),
			s.text("Scan: ", "Проверка: ")+displayTerminalText(s.rows[s.index].ID),
			s.text("Current scope file: ", "Текущий файл scope: ")+displayTerminalText(s.resumeScope),
			s.text("POST checks remain disabled for this resume.", "POST-проверки при этом возобновлении останутся выключены."),
			s.text("Type YES to confirm current authorization: ", "Введите YES для подтверждения текущего разрешения: ")+displayTerminalText(s.resumeConsent)+"▏",
			s.text("Enter: confirm · Esc: cancel", "Enter: подтвердить · Esc: отмена"))
		if s.notice != "" {
			lines = append(lines, s.notice)
		}
		footer = s.text("Enter Confirm · Esc Cancel", "Enter Подтвердить · Esc Отмена")
	case s.failed:
		lines = append(lines, s.text("Could not read saved audits.", "Не удалось открыть архив."))
	case len(s.rows) == 0:
		lines = append(lines, s.text("No saved audits.", "В архиве нет проверок."))
	case s.detail:
		details := s.details()
		lines = append(lines, details[min(s.offset, len(details)-1):]...)
		if s.notice != "" {
			lines = append(lines, s.notice)
		}
		footer = s.text("↑/↓ Scroll · l Language · Esc Back", "↑/↓ Прокрутка · l Язык · Esc Назад")
		if s.resume != nil {
			footer = s.text("↑/↓ Scroll · r Resume · l Language · Esc Back", "↑/↓ Прокрутка · r Возобновить · l Язык · Esc Назад")
		}
		if s.read != nil {
			footer = s.text("Enter Report · ", "Enter Отчёт · ") + footer
		}
	default:
		size := s.listSize()
		start := s.index / size * size
		for i, a := range s.rows[start:min(start+size, len(s.rows))] {
			prefix := "  "
			if start+i == s.index {
				prefix = "▸ "
			}
			lines = append(lines, fmt.Sprintf("%s%d %s · %s · %s · %s · %s", prefix, start+i+1, s.status(a.Status), a.EngagementName, a.ID, a.ProfileID, strings.Join(a.Targets, ", ")))
		}
		if h >= 7 {
			lines = append(lines, s.selectedSummary()...)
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
