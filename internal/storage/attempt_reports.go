package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"penta/internal/report"
)

type AttemptReportEntry struct {
	AttemptNumber int        `json:"attempt_number"`
	Status        string     `json:"status"`
	Report        string     `json:"report"`
	StartedAt     time.Time  `json:"started_at"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
}

// ListAttemptReports reads the attempt states and snapshot locations together.
func (store *Store) ListAttemptReports(ctx context.Context, scanID string) ([]AttemptReportEntry, error) {
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	attempts, err := listScanAttempts(ctx, tx, scanID)
	if err != nil {
		return nil, err
	}
	var current int
	doc, _, err := savedReportSnapshot(ctx, tx, scanID)
	if err == nil {
		current = doc.Reproducibility.AttemptNumber
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	hasArchive, err := hasAttemptReportArchive(ctx, tx)
	if err != nil {
		return nil, err
	}
	archived := make(map[int]bool)
	if hasArchive {
		rows, err := tx.QueryContext(ctx, `SELECT attempt_number FROM scan_attempt_reports WHERE scan_id=?`, scanID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var attempt int
			if err := rows.Scan(&attempt); err != nil {
				return nil, err
			}
			archived[attempt] = true
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	entries := make([]AttemptReportEntry, 0, len(attempts))
	for _, attempt := range attempts {
		location, status := "missing", attempt.Status
		if archived[attempt.AttemptNumber] {
			location = "archived"
		} else if current == attempt.AttemptNumber {
			location = "current"
		}
		if !validScanStatus(status) {
			status = "unknown"
		}
		entries = append(entries, AttemptReportEntry{
			AttemptNumber: attempt.AttemptNumber, Status: status, Report: location,
			StartedAt: attempt.StartedAt, CompletedAt: attempt.CompletedAt,
		})
	}
	return entries, nil
}

func hasAttemptReportArchive(ctx context.Context, queryer scanQueryer) (bool, error) {
	var exists bool
	err := queryer.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='scan_attempt_reports')`).Scan(&exists)
	return exists, err
}

func archiveCurrentAttemptReport(ctx context.Context, tx *sql.Tx, scanID string, previousAttempt int) error {
	var content string
	if err := tx.QueryRowContext(ctx, `SELECT report_json FROM scan_reports WHERE scan_id=?`, scanID).Scan(&content); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	doc, err := decodeSavedReport(content, scanID)
	if err != nil {
		return err
	}
	attempt := doc.Reproducibility.AttemptNumber
	if attempt == 0 {
		return nil
	}
	if attempt > previousAttempt {
		return fmt.Errorf("saved report refers to a future attempt")
	}
	var archived bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM scan_attempt_reports WHERE scan_id=? AND attempt_number=?)`, scanID, attempt).Scan(&archived); err != nil || archived {
		return err
	}
	doc.Reproducibility.LatestAttemptNumber = 0
	var encoded bytes.Buffer
	if err := report.WriteJSON(&encoded, doc); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO scan_attempt_reports(scan_id, attempt_number, report_json) VALUES (?, ?, ?)`, scanID, attempt, encoded.String())
	return err
}

// GetScanAttemptReport reads the requested snapshot from the archive or the
// current report when it still belongs to that attempt.
func (store *Store) GetScanAttemptReport(ctx context.Context, scanID string, attempt int) (report.Report, error) {
	if attempt <= 0 || !stableIDPattern.MatchString(scanID) {
		return report.Report{}, sql.ErrNoRows
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return report.Report{}, err
	}
	defer tx.Rollback()
	hasArchive, err := hasAttemptReportArchive(ctx, tx)
	if err != nil {
		return report.Report{}, err
	}
	var content string
	if hasArchive {
		err = tx.QueryRowContext(ctx, `SELECT report_json FROM scan_attempt_reports WHERE scan_id=? AND attempt_number=?`, scanID, attempt).Scan(&content)
		if err == nil {
			doc, decodeErr := decodeSavedReport(content, scanID)
			if decodeErr != nil {
				return report.Report{}, decodeErr
			}
			if doc.Reproducibility.AttemptNumber != attempt {
				return report.Report{}, fmt.Errorf("archived report attempt does not match its record")
			}
			return doc, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return report.Report{}, err
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT report_json FROM scan_reports WHERE scan_id=?`, scanID).Scan(&content); err != nil {
		return report.Report{}, err
	}
	doc, err := decodeSavedReport(content, scanID)
	if err != nil {
		return report.Report{}, err
	}
	if doc.Reproducibility.AttemptNumber != attempt {
		return report.Report{}, sql.ErrNoRows
	}
	return doc, nil
}
