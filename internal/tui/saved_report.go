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

type ReadReport func(context.Context, string, report.MarkdownOptions) (string, error)

type reportLoaded struct {
	generation uint64
	id         string
	lines      []string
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
	return func() tea.Msg {
		defer cancel()
		doc, err := read(ctx, id, opts)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			doc = "No report saved for this audit."
		case err != nil:
			doc = "Could not read the selected report."
		}
		lines := strings.Split(strings.TrimRight(doc, "\n"), "\n")
		for i, line := range lines {
			if ctx.Err() != nil {
				return reportLoaded{g, id, []string{"Report loading cancelled or timed out."}}
			}
			lines[i] = displayTerminalText(line)
		}
		return reportLoaded{g, id, lines}
	}
}

func (s *savedBrowser) changeReportOption(key string) {
	if key == "v" {
		if s.opts.Variant == report.ReportVariantClient {
			s.opts.Variant = report.ReportVariantTechnical
		} else {
			s.opts.Variant = report.ReportVariantClient
		}
		return
	}
	switch s.opts.Language {
	case report.ReportLanguageEnglish:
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
	header := fmt.Sprintf("%s · %s · %d/%d · %s", s.opts.Variant, s.opts.Language, s.offset+1, len(s.document), displayTerminalText(s.rows[s.index].ID))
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
		lines = append(lines, ansi.Truncate("v Variant · l Language · ←/→ Pan · PgUp/PgDn Scroll · Esc Back", w, "…"))
	}
	return strings.Join(lines, "\n")
}
