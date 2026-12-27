package tui

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"penta/internal/report"
)

type ReportPreview struct {
	Markdown        string
	Attempt, Latest int
}

type ReadReport func(context.Context, string, report.MarkdownOptions) (ReportPreview, error)

type reportLoaded struct {
	generation uint64
	id         string
	lines      []string
	notice     string
}

func (s *savedBrowser) startReport() tea.Cmd {
	if s.opts.Language == "" {
		s.opts.Language = report.ReportLanguageEnglish
	}
	if s.opts.Variant == "" {
		s.opts.Variant = report.ReportVariantClient
	}
	s.preview = true
	s.column = 0
	s.offset = 0
	s.document = nil
	s.generation++
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	s.cancel = cancel
	id, g, read, opts := s.rows[s.index].ID, s.generation, s.read, s.opts
	missing := s.text("No report saved for this audit.", "Отчёт не сохранён.")
	failed := s.text("Could not read the selected report.", "Не удалось прочитать отчёт.")
	timeout := s.text("Report loading cancelled or timed out.", "Загрузка отменена или истекло время ожидания.")
	return func() tea.Msg {
		defer cancel()
		result, err := read(ctx, id, opts)
		doc := result.Markdown
		notice := ""
		switch {
		case errors.Is(err, sql.ErrNoRows):
			doc = missing
		case err != nil:
			doc = failed
		case result.Latest > result.Attempt && result.Attempt > 0:
			label := "Archive"
			if opts.Language == report.ReportLanguageRussian {
				label = "Архив"
			}
			notice = fmt.Sprintf("%s %d/%d · ", label, result.Attempt, result.Latest)
		}
		lines := strings.Split(strings.TrimRight(doc, "\n"), "\n")
		for i, line := range lines {
			if ctx.Err() != nil {
				return reportLoaded{g, id, []string{timeout}, ""}
			}
			lines[i] = displayTerminalText(line)
		}
		return reportLoaded{g, id, lines, notice}
	}
}

func (s *savedBrowser) changeReportOption(key string) {
	if key == "v" {
		switch s.opts.Variant {
		case report.ReportVariantClient:
			s.opts.Variant = report.ReportVariantTechnical
		case report.ReportVariantTechnical:
			s.opts.Variant = report.ReportVariantBoth
		default:
			s.opts.Variant = report.ReportVariantClient
		}
		return
	}
	switch s.opts.Language {
	case "", report.ReportLanguageEnglish:
		s.opts.Language = report.ReportLanguageRussian
	case report.ReportLanguageRussian:
		s.opts.Language = report.ReportLanguageAll
	default:
		s.opts.Language = report.ReportLanguageEnglish
	}
}

func (s *savedBrowser) scrollReport(key string) {
	if len(s.document) == 0 {
		return
	}
	page := max(1, s.height-2)
	if s.height == 0 {
		page = 22
	}
	switch key {
	case "left", "right":
		width := s.width
		if width <= 0 {
			width = 90
		}
		step := max(1, width/2)
		if key == "left" {
			s.column = max(0, s.column-step)
			return
		}
		longest := 0
		for _, line := range s.document[s.offset:min(len(s.document), s.offset+page)] {
			longest = max(longest, ansi.StringWidth(line))
		}
		s.column = min(s.column+step, max(0, longest-width))
		return
	case "down":
		s.offset++
	case "up":
		s.offset--
	case "pgdown":
		s.offset += page
	case "pgup":
		s.offset -= page
	case "home":
		s.offset = 0
	case "end":
		s.offset = len(s.document) - 1
	}
	s.column = 0
	s.offset = min(max(0, s.offset), len(s.document)-1)
}

func (s savedBrowser) reportView(w, h int) string {
	variant := string(s.opts.Variant)
	switch s.opts.Variant {
	case report.ReportVariantClient:
		variant = s.text("Client", "Для заказчика")
	case report.ReportVariantTechnical:
		variant = s.text("Technical", "Технический")
	case report.ReportVariantBoth:
		variant = s.text("Both", "Оба отчёта")
	}
	header := s.notice + fmt.Sprintf("%s · %s · %d/%d · %s", variant, s.opts.Language, s.offset+1, len(s.document), displayTerminalText(s.rows[s.index].ID))
	lines := []string{}
	if h >= 3 {
		lines = append(lines, ansi.Truncate(header, w, "…"))
	}
	for _, line := range s.document[s.offset:] {
		if len(lines) >= max(1, h-1) {
			break
		}
		lines = append(lines, ansi.Cut(line, s.column, s.column+w))
	}
	if h > 1 {
		lines = append(lines, ansi.Truncate(s.text("v Variant · l Language · ←/→ Pan · PgUp/PgDn Scroll · Esc Back", "v Вид · l Язык · ←/→ По горизонтали · PgUp/PgDn Прокрутка · Esc Назад"), w, "…"))
	}
	return strings.Join(lines, "\n")
}
