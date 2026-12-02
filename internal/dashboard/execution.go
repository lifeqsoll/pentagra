package dashboard

import (
	"database/sql"
	"errors"
	"net/http"

	"penta/internal/report"
	"penta/internal/storage"
)

type scanExecutionResponse struct {
	ExecutionStatus  report.ExecutionStatus   `json:"execution_status,omitempty"`
	Coverage         *report.CoverageSummary  `json:"coverage,omitempty"`
	Warnings         []string                 `json:"warnings,omitempty"`
	ModuleExecutions []report.ModuleExecution `json:"module_executions"`
	Attempts         []storage.ScanAttempt    `json:"attempts"`
}

func (server *Server) handleScanExecution(response http.ResponseWriter, request *http.Request) {
	saved, err := server.store.GetScanReport(request.Context(), request.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Scan report was not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Scan execution details are unavailable")
		return
	}
	attempts, err := server.store.ListScanAttempts(request.Context(), request.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(response, http.StatusNotFound, "Scan execution details were not found")
		return
	}
	if err != nil {
		writeError(response, http.StatusInternalServerError, "Scan execution details are unavailable")
		return
	}
	writeJSON(response, http.StatusOK, scanExecutionResponse{
		ExecutionStatus:  saved.ExecutionStatus,
		Coverage:         saved.Coverage,
		Warnings:         saved.Warnings,
		ModuleExecutions: saved.ModuleExecutions,
		Attempts:         attempts,
	})
}
