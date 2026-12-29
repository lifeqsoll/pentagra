package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"penta/internal/report"
)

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
	var hasArchive bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='scan_attempt_reports')`).Scan(&hasArchive); err != nil {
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
