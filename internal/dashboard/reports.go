package dashboard

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/storage"
)

const maxDashboardReportList = 100

func (server *Server) handleReports(response http.ResponseWriter, request *http.Request) {
	limit := 20
	if value := request.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > maxDashboardReportList {
			writeError(response, http.StatusBadRequest, "Report limit must be between 1 and 100")
			return
		}
		limit = parsed
	}
	result, err := server.store.ListDashboardReports(request.Context(), limit)
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Saved reports are unavailable")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (server *Server) handleReportExport(response http.ResponseWriter, request *http.Request) {
	format := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("format")))
	if format != "json" && format != "markdown" {
		writeError(response, http.StatusBadRequest, "Report format must be json or markdown")
		return
	}
	variant := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("variant")))
	language := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("language")))
	if format == "json" && (variant != "" || language != "") {
		writeError(response, http.StatusBadRequest, "Report variant and language apply only to Markdown")
		return
	}
	if variant != "" && variant != string(report.ReportVariantClient) && variant != string(report.ReportVariantTechnical) && variant != string(report.ReportVariantBoth) {
		writeError(response, http.StatusBadRequest, "Report variant must be client, technical, or both")
		return
	}
	if language != "" && language != string(report.ReportLanguageRussian) && language != string(report.ReportLanguageEnglish) && language != string(report.ReportLanguageAll) {
		writeError(response, http.StatusBadRequest, "Report language must be ru, en, or all")
		return
	}
	saved, latestAttempt, err := server.store.SavedReportSnapshot(request.Context(), request.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Saved report was not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Saved report is unavailable")
		return
	}
	saved.Reproducibility.LatestAttemptNumber = 0
	if latestAttempt > max(1, saved.Reproducibility.AttemptNumber) {
		saved.Reproducibility.LatestAttemptNumber = latestAttempt
	}
	var output bytes.Buffer
	contentType := "application/json; charset=utf-8"
	filename := "pentagra-report.json"
	if format == "markdown" {
		contentType = "text/markdown; charset=utf-8"
		if variant != "" || language != "" {
			if variant == "" {
				variant = string(report.ReportVariantBoth)
			}
			if language == "" {
				language = string(report.ReportLanguageEnglish)
			}
			filename = fmt.Sprintf("pentagra-report-%s-%s.md", variant, language)
			if err := report.WriteMarkdownWithOptions(&output, saved, report.MarkdownOptions{Variant: report.ReportVariant(variant), Language: report.ReportLanguage(language)}); err != nil {
				writeError(response, http.StatusInternalServerError, "Saved report could not be rendered")
				return
			}
		} else {
			filename = "pentagra-report.md"
			if err := report.WriteMarkdown(&output, saved); err != nil {
				writeError(response, http.StatusInternalServerError, "Saved report could not be rendered")
				return
			}
		}
	} else if err := report.WriteJSON(&output, saved); err != nil {
		writeError(response, http.StatusInternalServerError, "Saved report could not be encoded")
		return
	}
	response.Header().Set("Content-Type", contentType)
	response.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write(output.Bytes())
}

func (server *Server) handleCompareReports(response http.ResponseWriter, request *http.Request) {
	baseID := strings.TrimSpace(request.URL.Query().Get("base"))
	currentID := strings.TrimSpace(request.URL.Query().Get("current"))
	if baseID == "" || currentID == "" || baseID == currentID {
		writeError(response, http.StatusBadRequest, "Comparison requires two different saved report IDs")
		return
	}
	format := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("format")))
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "markdown" {
		writeError(response, http.StatusBadRequest, "Comparison format must be json or markdown")
		return
	}
	baseReport, baseScan, err := server.savedReportAndScan(request, baseID)
	if err != nil {
		server.writeReportReadError(response, err)
		return
	}
	currentReport, currentScan, err := server.savedReportAndScan(request, currentID)
	if err != nil {
		server.writeReportReadError(response, err)
		return
	}
	baseContext, err := dashboardScanContext(baseScan)
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Saved base scan context is invalid")
		return
	}
	currentContext, err := dashboardScanContext(currentScan)
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Saved current scan context is invalid")
		return
	}
	comparison, err := report.CompareReportsWithContext(baseID, currentID, baseReport, currentReport, baseContext, currentContext)
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Saved reports could not be compared")
		return
	}
	if format == "json" {
		writeJSON(response, http.StatusOK, comparison)
		return
	}
	var output bytes.Buffer
	if err := report.WriteComparisonMarkdown(&output, comparison); err != nil {
		writeError(response, http.StatusInternalServerError, "Report comparison could not be rendered")
		return
	}
	response.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write(output.Bytes())
}

func (server *Server) savedReportAndScan(request *http.Request, id string) (report.Report, storage.ScanRecord, error) {
	saved, err := server.store.GetScanReport(request.Context(), id)
	if err != nil {
		return report.Report{}, storage.ScanRecord{}, err
	}
	scan, err := server.store.GetScan(request.Context(), id)
	if err != nil {
		return report.Report{}, storage.ScanRecord{}, err
	}
	return saved, scan, nil
}

func (server *Server) writeReportReadError(response http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Saved report was not found")
		return
	}
	writeError(response, http.StatusInternalServerError, "Saved report is unavailable")
}

func dashboardScanContext(scan storage.ScanRecord) (report.ScanContext, error) {
	var plan scanner.Plan
	if len(scan.PlanJSON) > 0 {
		if err := json.Unmarshal(scan.PlanJSON, &plan); err != nil {
			return report.ScanContext{}, fmt.Errorf("decode saved plan")
		}
	}
	return plan.ReportCompareContext(scan.ProfileID, scan.Preset, scan.Modules), nil
}
