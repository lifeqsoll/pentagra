package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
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
	if !validDashboardAttachmentFilename(filename) {
		return DashboardAttachmentInfo{}, errors.New("attachment filename is invalid")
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
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin note attachment list snapshot: %w", err)
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM note_attachments WHERE note_id=? LIMIT ?)`, noteID, maxNoteExportFiles+1).Scan(&count); err != nil {
		return nil, fmt.Errorf("count note attachments: %w", err)
	}
	if count > maxNoteExportFiles {
		return nil, fmt.Errorf("stored note attachment count exceeds %d", maxNoteExportFiles)
	}
	rows, err := tx.QueryContext(ctx, `SELECT
		CASE WHEN length(CAST(id AS BLOB)) <= 128 THEN id ELSE NULL END,
		CASE WHEN length(CAST(filename AS BLOB)) <= 255 THEN filename ELSE NULL END,
		CASE WHEN length(CAST(content_type AS BLOB)) <= 128 THEN content_type ELSE NULL END,
		size, CASE WHEN length(CAST(sha256 AS BLOB)) <= 64 THEN sha256 ELSE NULL END,
		CASE WHEN length(CAST(created_at AS BLOB)) <= 64 THEN created_at ELSE NULL END,
		length(CAST(content AS BLOB)), length(CAST(id AS BLOB)), length(CAST(filename AS BLOB)), length(CAST(content_type AS BLOB)), length(CAST(sha256 AS BLOB)), length(CAST(created_at AS BLOB))
		FROM note_attachments WHERE note_id=? ORDER BY CASE WHEN length(CAST(created_at AS BLOB)) <= 64 THEN created_at ELSE '' END,
		CASE WHEN length(CAST(filename AS BLOB)) <= 255 THEN lower(filename) ELSE '' END,
		CASE WHEN length(CAST(filename AS BLOB)) <= 255 THEN filename ELSE '' END LIMIT ?`, noteID, maxNoteExportFiles+1)
	if err != nil {
		return nil, fmt.Errorf("query note attachments: %w", err)
	}
	defer rows.Close()
	result := make([]DashboardAttachmentInfo, 0)
	for rows.Next() {
		var item DashboardAttachmentInfo
		var id, filename, contentType, sha256Value, created sql.NullString
		var contentLength, idLength, filenameLength, contentTypeLength, hashLength, createdLength int
		if err := rows.Scan(&id, &filename, &contentType, &item.Size, &sha256Value, &created, &contentLength, &idLength, &filenameLength, &contentTypeLength, &hashLength, &createdLength); err != nil {
			return nil, fmt.Errorf("read note attachment: %w", err)
		}
		if len(result) >= maxNoteExportFiles || !id.Valid || !stableIDPattern.MatchString(id.String) || idLength > 128 || !filename.Valid || !contentType.Valid || !sha256Value.Valid || !created.Valid || !validDashboardAttachmentFilename(filename.String) || filenameLength > 255 || contentTypeLength < 1 || contentTypeLength > 128 || !validStoredAttachmentSHA256(sha256Value.String) || createdLength < 1 || createdLength > 64 || item.Size < 1 || item.Size > MaxDashboardAttachmentBytes || contentLength != item.Size || contentLength > MaxDashboardAttachmentBytes {
			return nil, errors.New("stored note attachment metadata or count is invalid")
		}
		item.ID = id.String
		// List results do not read the attachment bytes, so a stored digest could be
		// an arbitrary 64-character credential. Get/export recompute it from content.
		item.SHA256 = ""
		item.Filename = filename.String
		item.ContentType, err = normalizeStoredAttachmentContentType(item.Filename, contentType.String)
		if err != nil {
			return nil, err
		}
		item.CreatedAt, err = parseTime(created.String)
		if err != nil {
			return nil, fmt.Errorf("parse note attachment timestamp: %w", err)
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate note attachments: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close note attachment rows: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("finish note attachment list snapshot: %w", err)
	}
	return result, nil
}

func (store *Store) GetDashboardAttachment(ctx context.Context, noteID, attachmentID string) (DashboardAttachment, error) {
	if !stableIDPattern.MatchString(noteID) || !stableIDPattern.MatchString(attachmentID) {
		return DashboardAttachment{}, errors.New("attachment identifier is invalid")
	}
	var result DashboardAttachment
	var created string
	var contentLength, filenameLength, contentTypeLength, hashLength, createdLength int
	var filename, contentType, hashValue, createdAt sql.NullString
	err := store.db.QueryRowContext(ctx, `SELECT id,
		CASE WHEN length(CAST(filename AS BLOB)) <= 255 THEN filename ELSE NULL END,
		CASE WHEN length(CAST(content_type AS BLOB)) <= 128 THEN content_type ELSE NULL END,
		size, CASE WHEN length(CAST(sha256 AS BLOB)) <= 64 THEN sha256 ELSE NULL END,
		CASE WHEN length(CAST(created_at AS BLOB)) <= 64 THEN created_at ELSE NULL END, length(CAST(content AS BLOB)),
		CASE WHEN length(CAST(content AS BLOB)) <= ? THEN content ELSE NULL END,
		length(CAST(filename AS BLOB)), length(CAST(content_type AS BLOB)), length(CAST(sha256 AS BLOB)), length(CAST(created_at AS BLOB))
		FROM note_attachments WHERE note_id=? AND id=?`, MaxDashboardAttachmentBytes, noteID, attachmentID).
		Scan(&result.ID, &filename, &contentType, &result.Size, &hashValue, &createdAt, &contentLength, &result.Content, &filenameLength, &contentTypeLength, &hashLength, &createdLength)
	if err != nil {
		return DashboardAttachment{}, err
	}
	if !filename.Valid || !contentType.Valid || !hashValue.Valid || !createdAt.Valid || !validDashboardAttachmentFilename(filename.String) || filenameLength > 255 || contentTypeLength < 1 || contentTypeLength > 128 || !validStoredAttachmentSHA256(hashValue.String) || hashLength != 64 || createdLength < 1 || createdLength > 64 {
		return DashboardAttachment{}, errors.New("stored note attachment metadata is invalid")
	}
	result.Filename = filename.String
	result.SHA256 = hashValue.String
	created = createdAt.String
	result.ContentType, err = normalizeStoredAttachmentContentType(result.Filename, contentType.String)
	if err != nil {
		return DashboardAttachment{}, err
	}
	if result.Size < 1 || result.Size > MaxDashboardAttachmentBytes || contentLength < 1 || contentLength > MaxDashboardAttachmentBytes || contentLength != result.Size {
		return DashboardAttachment{}, errors.New("stored note attachment size is invalid")
	}
	if len(result.Content) != contentLength {
		return DashboardAttachment{}, errors.New("stored note attachment content changed while reading")
	}
	result.Content = redactStoredAttachmentContent(result.Filename, result.ContentType, result.Content)
	if len(result.Content) > MaxDashboardAttachmentBytes {
		return DashboardAttachment{}, fmt.Errorf("redacted attachment exceeds the %d byte limit", MaxDashboardAttachmentBytes)
	}
	result.Size = len(result.Content)
	hash := sha256.Sum256(result.Content)
	result.SHA256 = hex.EncodeToString(hash[:])
	result.CreatedAt, err = parseTime(created)
	if err != nil {
		return DashboardAttachment{}, fmt.Errorf("parse note attachment timestamp: %w", err)
	}
	return result, nil
}

func validDashboardAttachmentFilename(filename string) bool {
	if len(filename) == 0 || len(filename) > 255 || !utf8.ValidString(filename) || filepath.Base(filename) != filename || strings.ContainsAny(filename, "/\\") || filename == "." || filename == ".." {
		return false
	}
	for _, char := range filename {
		if unicode.IsControl(char) {
			return false
		}
	}
	return true
}

func normalizeStoredAttachmentContentType(filename, contentType string) (string, error) {
	if strings.ContainsFunc(contentType, unicode.IsControl) {
		return "", errors.New("stored note attachment content type is invalid")
	}
	mediaType, parameters, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType == "" {
		return "", errors.New("stored note attachment content type is invalid")
	}
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".txt", ".md", ".csv", ".json", ".yaml", ".yml", ".log":
		if mediaType == "application/octet-stream" && len(parameters) == 0 {
			return "text/plain; charset=utf-8", nil
		}
		if mediaType != "text/plain" || (len(parameters) != 0 && (len(parameters) != 1 || !strings.EqualFold(parameters["charset"], "utf-8"))) {
			return "", errors.New("stored note attachment content type is invalid")
		}
		return "text/plain; charset=utf-8", nil
	case ".png":
		if mediaType != "image/png" || len(parameters) != 0 {
			return "", errors.New("stored note attachment content type is invalid")
		}
		return mediaType, nil
	case ".jpg", ".jpeg":
		if mediaType != "image/jpeg" || len(parameters) != 0 {
			return "", errors.New("stored note attachment content type is invalid")
		}
		return mediaType, nil
	case ".gif":
		if mediaType != "image/gif" || len(parameters) != 0 {
			return "", errors.New("stored note attachment content type is invalid")
		}
		return mediaType, nil
	case ".webp":
		if mediaType != "image/webp" || len(parameters) != 0 {
			return "", errors.New("stored note attachment content type is invalid")
		}
		return mediaType, nil
	case ".pdf":
		if mediaType != "application/pdf" || len(parameters) != 0 {
			return "", errors.New("stored note attachment content type is invalid")
		}
		return mediaType, nil
	default:
		return "", errors.New("stored note attachment content type is invalid")
	}
}

func validStoredAttachmentSHA256(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func redactStoredAttachmentContent(filename, contentType string, content []byte) []byte {
	declaredType, _, _ := mime.ParseMediaType(contentType)
	detectedType, _, _ := mime.ParseMediaType(http.DetectContentType(content))
	extension := strings.ToLower(filepath.Ext(filename))
	textExtension := extension == ".txt" || extension == ".md" || extension == ".csv" || extension == ".json" || extension == ".yaml" || extension == ".yml" || extension == ".log"
	if textExtension || strings.HasPrefix(strings.ToLower(declaredType), "text/") || strings.HasPrefix(strings.ToLower(detectedType), "text/") {
		return []byte(security.Redact(string(content)))
	}
	return content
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
	contentType, err := normalizeStoredAttachmentContentType(item.Filename, item.ContentType)
	if err != nil {
		return DashboardAttachmentInfo{}, err
	}
	item.ContentType = contentType
	parsed, err := parseTime(created)
	if err != nil {
		return DashboardAttachmentInfo{}, fmt.Errorf("parse note attachment timestamp: %w", err)
	}
	item.CreatedAt = parsed
	return item, nil
}
