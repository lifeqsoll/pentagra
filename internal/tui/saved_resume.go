package tui

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"penta/internal/report"
	"penta/internal/storage"
)

const savedResumeBudget = 90 * time.Minute

func savedAuditCanResume(audit storage.SavedAudit) bool {
	if strings.TrimSpace(audit.ID) == "" {
		return false
	}
	if audit.Tasks.Pending > 0 || audit.Tasks.Running > 0 || audit.Tasks.Failed > 0 || audit.Tasks.Cancelled > 0 {
		return true
	}
	switch audit.Status {
	case "pending", "running", "partial", "failed", "cancelled", "interrupted", "paused", "blocked":
		return true
	default:
		return false
	}
}

func (m HomeModel) updateSavedResume(key string) (tea.Model, tea.Cmd) {
	s := &m.saved
	switch key {
	case "esc":
		if s.resumeStep == 3 {
			s.generation++
			s.stop()
			s.resumeStep = 0
			s.resumeScope, s.resumeConsent = "", ""
			s.notice = s.text("Resume cancelled. Any completed work was saved.", "Возобновление отменено. Завершённая работа сохранена.")
			return m, nil
		}
		s.resumeStep = 0
		s.resumeScope, s.resumeConsent = "", ""
		s.notice = ""
	case "backspace", "delete":
		s.removeResumeInputRune()
	case "enter":
		if s.resumeStep == 1 {
			if strings.TrimSpace(s.resumeScope) == "" {
				s.notice = s.text("A current scope file is required.", "Укажите текущий файл scope.")
				return m, nil
			}
			s.notice = ""
			s.resumeStep = 2
			return m, nil
		}
		if s.resumeStep != 2 {
			return m, nil
		}
		if !strings.EqualFold(strings.TrimSpace(s.resumeConsent), "yes") {
			s.notice = s.text("Type YES to confirm current authorization.", "Введите YES для подтверждения текущего разрешения.")
			return m, nil
		}
		if s.resume == nil || len(s.rows) == 0 || s.index < 0 || s.index >= len(s.rows) {
			s.resumeStep = 0
			s.notice = s.text("The selected audit is no longer available.", "Выбранная проверка больше недоступна.")
			return m, nil
		}
		if s.opts.Language == "" {
			s.opts.Language = report.ReportLanguageEnglish
		}
		if s.opts.Variant == "" {
			s.opts.Variant = report.ReportVariantClient
		}
		ctx, cancel := savedResumeTimeout(context.Background())
		s.stop()
		s.cancel = cancel
		s.generation++
		s.resumeStep = 3
		id, scopePath, g, resume, opts := s.rows[s.index].ID, strings.TrimSpace(s.resumeScope), s.generation, s.resume, s.opts
		return m, func() tea.Msg {
			defer cancel()
			result, err := resume(ctx, id, scopePath, opts)
			return savedResumeFinished{generation: g, id: id, result: result, err: err}
		}
	}
	return m, nil
}

func savedResumeMessage(s *savedBrowser, result ReportPreview) string {
	if result.Latest > result.Attempt && result.Attempt > 0 {
		return fmt.Sprintf(s.text("Resumed audit · attempt %d of %d · ", "Проверка возобновлена · попытка %d из %d · "), result.Attempt, result.Latest)
	}
	if result.Attempt > 0 {
		return fmt.Sprintf(s.text("Resumed audit · attempt %d · ", "Проверка возобновлена · попытка %d · "), result.Attempt)
	}
	return s.text("Resumed audit · ", "Проверка возобновлена · ")
}

func (s *savedBrowser) appendResumeInput(text string) {
	var input *string
	if s.resumeStep == 1 {
		input = &s.resumeScope
	} else if s.resumeStep == 2 {
		input = &s.resumeConsent
	}
	if input != nil && len(*input)+len(text) <= maxInputBytes {
		*input += text
	}
}

func (s *savedBrowser) removeResumeInputRune() {
	var input *string
	if s.resumeStep == 1 {
		input = &s.resumeScope
	} else if s.resumeStep == 2 {
		input = &s.resumeConsent
	}
	if input == nil || *input == "" {
		return
	}
	_, size := utf8.DecodeLastRuneInString(*input)
	*input = (*input)[:len(*input)-size]
}

func savedResumeTimeout(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, savedResumeBudget)
}
