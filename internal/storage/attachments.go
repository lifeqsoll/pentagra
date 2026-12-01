package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"penta/internal/security"
)

const MaxDashboardAttachmentBytes = 5 << 20

type DashboardAttachmentInfo struct {
	ID          string    `json:"id"`
	Filename    string    `json:"filename"`
	ContentType string    `json:"content_type"`
	Size        int       `json:"size"`
	SHA256      string    `json:"sha256"`
	CreatedAt   time.Time `json:"created_at"`
	Content     []byte    `json:"-"`
}

type DashboardAttachment struct {
	DashboardAttachmentInfo
	Content []byte `json:"-"`
}

func (store *Store) SaveDashboardAttachment(ctx context.Context, noteID, filename string, content []byte) (DashboardAttachmentInfo, error) {
	if !stableIDPattern.MatchString(noteID) {
		return DashboardAttachmentInfo{}, errors.New("note ID is invalid")
	}
	filename = strings.TrimSpace(filename)
	if len(filename) == 0 || len(filename) > 255 || !utf8.ValidString(filename) || filepath.Base(filename) != filename || strings.ContainsAny(filename, "/\\\x00\r\n") || filename == "." || filename == ".." {
		return DashboardAttachmentInfo{}, errors.New("attachment filename is invalid")
	}
	for _, char := range filename {
		if unicode.IsControl(char) {
			return DashboardAttachmentInfo{}, errors.New("attachment filename is invalid")
		}
	}
	if len(content) == 0 || len(content) > MaxDashboardAttachmentBytes {
		return DashboardAttachmentInfo{}, fmt.Errorf("attachment size must be between 1 byte and %d bytes", MaxDashboardAttachmentBytes)
	}
	extension := strings.ToLower(filepath.Ext(filename))
	contentType := http.DetectContentType(content)
	switch extension {
	case ".txt", ".md", ".csv", ".json", ".yaml", ".yml", ".log":
		if !utf8.Valid(content) {
			return DashboardAttachmentInfo{}, errors.New("text attachment must be valid UTF-8")
		}
		content = []byte(security.Redact(string(content)))
		contentType = "text/plain; charset=utf-8"
	case ".png":
		if !strings.HasPrefix(contentType, "image/png") {
			return DashboardAttachmentInfo{}, errors.New("attachment content does not match its PNG filename")
		}
	case ".jpg", ".jpeg":
		if !strings.HasPrefix(contentType, "image/jpeg") {
			return DashboardAttachmentInfo{}, errors.New("attachment content does not match its JPEG filename")
		}
	case ".gif":
		if !strings.HasPrefix(contentType, "image/gif") {
			return DashboardAttachmentInfo{}, errors.New("attachment content does not match its GIF filename")
		}
	case ".webp":
		if !strings.HasPrefix(contentType, "image/webp") {
			return DashboardAttachmentInfo{}, errors.New("attachment content does not match its WebP filename")
		}
	case ".pdf":
		if !strings.HasPrefix(contentType, "application/pdf") {
			return DashboardAttachmentInfo{}, errors.New("attachment content does not match its PDF filename")
		}
	default:
		return DashboardAttachmentInfo{}, errors.New("attachment file type is not supported")
	}
	if len(content) > MaxDashboardAttachmentBytes {
		return DashboardAttachmentInfo{}, fmt.Errorf("redacted attachment exceeds the %d byte limit", MaxDashboardAttachmentBytes)
	}
	var exists int
	if err := store.db.QueryRowContext(ctx, `SELECT 1 FROM notes WHERE id=?`, noteID).Scan(&exists); err != nil {
		return DashboardAttachmentInfo{}, err
	}
	id, err := newID()
	if err != nil {
		return DashboardAttachmentInfo{}, fmt.Errorf("generate attachment ID: %w", err)
	}
	hash := sha256.Sum256(content)
	now := time.Now().UTC()
	if _, err := store.db.ExecContext(ctx, `INSERT INTO note_attachments(id, note_id, filename, content_type, size, sha256, content, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(note_id, filename) DO UPDATE SET content_type=excluded.content_type, size=excluded.size, sha256=excluded.sha256, content=excluded.content, created_at=excluded.created_at`, id, noteID, filename, contentType, len(content), hex.EncodeToString(hash[:]), content, formatTime(now)); err != nil {
		return DashboardAttachmentInfo{}, fmt.Errorf("save note attachment: %w", err)
	}
	result, err := scanDashboardAttachmentInfo(store.db.QueryRowContext(ctx, `SELECT id, filename, content_type, size, sha256, created_at FROM note_attachments WHERE note_id=? AND filename=?`, noteID, filename))
	if err != nil {
		return DashboardAttachmentInfo{}, fmt.Errorf("read saved note attachment: %w", err)
	}
	return result, nil
}

func (store *Store) ListDashboardAttachments(ctx context.Context, noteID string) ([]DashboardAttachmentInfo, error) {
	if !stableIDPattern.MatchString(noteID) {
		return nil, errors.New("note ID is invalid")
	}
	rows, err := store.db.QueryContext(ctx, `SELECT id, filename, content_type, size, sha256, created_at FROM note_attachments WHERE note_id=? ORDER BY created_at, filename`, noteID)
	if err != nil {
		return nil, fmt.Errorf("query note attachments: %w", err)
	}
	defer rows.Close()
	result := make([]DashboardAttachmentInfo, 0)
	for rows.Next() {
		var item DashboardAttachmentInfo
		var created string
		if err := rows.Scan(&item.ID, &item.Filename, &item.ContentType, &item.Size, &item.SHA256, &created); err != nil {
			return nil, fmt.Errorf("read note attachment: %w", err)
		}
		item.CreatedAt, err = parseTime(created)
		if err != nil {
			return nil, fmt.Errorf("parse note attachment timestamp: %w", err)
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate note attachments: %w", err)
	}
	return result, nil
}

func (store *Store) GetDashboardAttachment(ctx context.Context, noteID, attachmentID string) (DashboardAttachment, error) {
	if !stableIDPattern.MatchString(noteID) || !stableIDPattern.MatchString(attachmentID) {
		return DashboardAttachment{}, errors.New("attachment identifier is invalid")
	}
	var result DashboardAttachment
	var created string
	err := store.db.QueryRowContext(ctx, `SELECT id, filename, content_type, size, sha256, created_at, content FROM note_attachments WHERE note_id=? AND id=?`, noteID, attachmentID).
		Scan(&result.ID, &result.Filename, &result.ContentType, &result.Size, &result.SHA256, &created, &result.Content)
	if err != nil {
		return DashboardAttachment{}, err
	}
	result.CreatedAt, err = parseTime(created)
	if err != nil {
		return DashboardAttachment{}, fmt.Errorf("parse note attachment timestamp: %w", err)
	}
	return result, nil
}

func (store *Store) DeleteDashboardAttachment(ctx context.Context, noteID, attachmentID string) error {
	if !stableIDPattern.MatchString(noteID) || !stableIDPattern.MatchString(attachmentID) {
		return errors.New("attachment identifier is invalid")
	}
	result, err := store.db.ExecContext(ctx, `DELETE FROM note_attachments WHERE note_id=? AND id=?`, noteID, attachmentID)
	if err != nil {
		return fmt.Errorf("delete note attachment: %w", err)
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return sql.ErrNoRows
	}
	return nil
}

type dashboardAttachmentScanner interface {
	Scan(dest ...any) error
}

func scanDashboardAttachmentInfo(row dashboardAttachmentScanner) (DashboardAttachmentInfo, error) {
	var item DashboardAttachmentInfo
	var created string
	if err := row.Scan(&item.ID, &item.Filename, &item.ContentType, &item.Size, &item.SHA256, &created); err != nil {
		return DashboardAttachmentInfo{}, err
	}
	parsed, err := parseTime(created)
	if err != nil {
		return DashboardAttachmentInfo{}, fmt.Errorf("parse note attachment timestamp: %w", err)
	}
	item.CreatedAt = parsed
	return item, nil
}
